// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// imagehost.go — 图床页面上传 (v0.72.20, 目标文件夹可指定
// v0.72.21): the page drops / pastes images, they land in the
// folder the user picked on a mount whose driver implements
// storage.ImageHoster (OneDrive pilot), and each one immediately
// gets its direct link minted. Bytes arrive base64 from the
// frontend (paste blob / picked file read in the webview); the
// upload itself goes through the provider's normal Upload, same
// pipeline as any other write.

// imageHostMaxBytes caps one image: base64 through the bind
// layer is held in memory, so this is a sanity bound, not a
// provider limit.
const imageHostMaxBytes = 50 << 20

var imageHostExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".bmp": true, ".svg": true, ".avif": true,
	".heic": true, ".heif": true, ".ico": true, ".tif": true,
	".tiff": true,
}

// ImageHostUploadResult is one uploaded image plus its direct link.
type ImageHostUploadResult struct {
	URL       string `json:"url"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Ref       string `json:"ref"`
	CanRevoke bool   `json:"canRevoke"`
}

// ImageHostUpload uploads one image (base64) into folderRef on
// the mount ("" = mount root; the folder is created if missing)
// and mints its direct link.
func (a *App) ImageHostUpload(ctx context.Context, mountID, folderRef, name, dataBase64 string) (ImageHostUploadResult, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("imagehost: upload mount=%s: %v", mountID, err)
		return ImageHostUploadResult{}, fmt.Errorf("app: %s", humanCloudError("上传图片", providerKindOf(a, mountID), err))
	}
	data, err := base64.StdEncoding.DecodeString(dataBase64)
	if err != nil {
		return ImageHostUploadResult{}, fmt.Errorf("app: 图片数据读不出来，请重新选择或粘贴")
	}
	res, err := uploadImageHost(ctx, p, folderRef, name, data, time.Now())
	if err != nil {
		log.Printf("imagehost: upload mount=%s name=%s: %v", mountID, name, err)
		// uploadImageHost already returns plain-language errors
		// for the cases it can name; anything else is a cloud
		// failure and goes through humanCloudError.
		if strings.HasPrefix(err.Error(), "app: ") {
			return ImageHostUploadResult{}, err
		}
		return ImageHostUploadResult{}, fmt.Errorf("app: %s", humanCloudError("上传图片", providerKindOf(a, mountID), err))
	}
	return res, nil
}

func uploadImageHost(ctx context.Context, p storage.Provider, folderRef, name string, data []byte, now time.Time) (ImageHostUploadResult, error) {
	hoster, ok := p.(storage.ImageHoster)
	if !ok {
		return ImageHostUploadResult{}, fmt.Errorf("app: 这个网盘还不支持图床")
	}
	name = path.Base(strings.TrimSpace(name))
	ext := strings.ToLower(path.Ext(name))
	if name == "" || name == "." || !imageHostExts[ext] {
		return ImageHostUploadResult{}, fmt.Errorf("app: 只支持图片文件（PNG、JPG、GIF、WebP 等）")
	}
	if len(data) == 0 {
		return ImageHostUploadResult{}, fmt.Errorf("app: 图片是空的，请重新选择或粘贴")
	}
	if len(data) > imageHostMaxBytes {
		return ImageHostUploadResult{}, fmt.Errorf("app: 图片超过 50 MB，图床暂不支持这么大的图")
	}
	folder, err := cleanImageHostFolder(folderRef)
	if err != nil {
		return ImageHostUploadResult{}, err
	}
	if err := ensureImageHostFolder(ctx, p, folder); err != nil {
		return ImageHostUploadResult{}, err
	}
	// Never overwrite an earlier hosted image: a same-name file
	// (pasted images are all "pasted-image.png") gets a
	// timestamp suffix, then a counter if that also exists.
	ref := joinRef(folder, name)
	if _, err := p.Stat(ctx, ref); err == nil {
		stem := strings.TrimSuffix(name, path.Ext(name))
		stamped := fmt.Sprintf("%s-%s%s", stem, now.Format("20060102-150405"), path.Ext(name))
		ref = joinRef(folder, stamped)
		for i := 2; ; i++ {
			if _, err := p.Stat(ctx, ref); err != nil {
				break
			}
			ref = joinRef(folder, fmt.Sprintf("%s-%s-%d%s", stem, now.Format("20060102-150405"), i, path.Ext(name)))
		}
		name = path.Base(ref)
	}
	node, err := p.Upload(ctx, ref, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ImageHostUploadResult{}, err
	}
	u, err := hoster.ImageDirectLink(ctx, ref)
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "anonymous") || strings.Contains(low, "sharingdisabled") ||
			strings.Contains(low, "not allowed") || strings.Contains(low, "accessdenied") {
			return ImageHostUploadResult{}, fmt.Errorf("app: 图片已上传，但生成直链失败：这个账号不允许匿名分享（工作/学校账号常被管理员禁用）")
		}
		return ImageHostUploadResult{}, fmt.Errorf("app: 图片已上传到 %s，但生成直链失败，请稍后在文件列表里右键重试", ref)
	}
	res := ImageHostUploadResult{URL: u, Name: name, Size: int64(len(data)), Ref: ref}
	if node.Size > 0 {
		res.Size = node.Size
	}
	if _, ok := p.(storage.ShareRevoker); ok {
		res.CanRevoke = true
	}
	return res, nil
}

// cleanImageHostFolder normalizes the user-picked target folder:
// "" (or "/") is the mount root, surrounding slashes are dropped,
// and ".." segments are refused rather than silently resolved —
// the picker only ever hands over real folder paths, so a ".."
// means something is off and uploading elsewhere would surprise.
func cleanImageHostFolder(folderRef string) (string, error) {
	folder := strings.Trim(strings.TrimSpace(folderRef), "/")
	if folder == "" || folder == "." {
		return "", nil
	}
	for _, seg := range strings.Split(folder, "/") {
		if seg == ".." {
			return "", fmt.Errorf("app: 目标文件夹路径不对，请重新选择文件夹")
		}
	}
	return path.Clean(folder), nil
}

// ensureImageHostFolder creates the target folder (and any
// missing parents, e.g. a remembered folder that was deleted)
// and refuses a path that turns out to be a file.
func ensureImageHostFolder(ctx context.Context, p storage.Provider, folder string) error {
	if folder == "" {
		return nil
	}
	parts := strings.Split(folder, "/")
	for i := range parts {
		ref := strings.Join(parts[:i+1], "/")
		node, err := p.Stat(ctx, ref)
		if err == nil {
			if !node.IsDir {
				return fmt.Errorf("app: 目标位置「%s」不是文件夹，请重新选择文件夹", folder)
			}
			continue
		}
		if err := p.Mkdir(ctx, ref); err != nil {
			// A racing create (batch upload) can lose here;
			// only fail if the folder still is not there.
			node, serr := p.Stat(ctx, ref)
			if serr != nil {
				return err
			}
			if !node.IsDir {
				return fmt.Errorf("app: 目标位置「%s」不是文件夹，请重新选择文件夹", folder)
			}
		}
	}
	return nil
}
