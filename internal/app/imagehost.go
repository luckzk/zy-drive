// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// imagehost.go — 图床页面上传 (v0.72.20, 目标文件夹可指定
// v0.72.21, 按日期分子文件夹 v0.72.28): the page drops /
// pastes images, they land in a YYYY-MM-DD subfolder of the
// folder the user picked on a mount whose driver implements
// storage.ImageHoster (OneDrive pilot), and each one immediately
// gets its direct link minted. Bytes arrive base64 from the
// frontend (paste blob / picked file read in the webview); the
// upload itself goes through the provider's normal Upload, same
// pipeline as any other write.

// imageHostMaxBytes caps one image: base64 through the bind
// layer is held in memory, so this is a sanity bound, not a
// provider limit. Every entry point pre-checks against the
// same 50 MB before reading/encoding (图床 page file size,
// shell clipboard/picked-file size), and the core RPC body
// limit (coreserver) is sized to carry a 50 MB image's
// base64 (~66.7 MB) — the three numbers must move together,
// or a 48–50 MB image dies at the transport and reads as
// 没连上核心 instead of 太大了.
const imageHostMaxBytes = 50 << 20

// imageHostMaxBase64Len is the longest base64 string a
// max-size image can produce; longer input is rejected
// before decoding so an oversize payload is never
// materialised a second time just to be refused.
const imageHostMaxBase64Len = (imageHostMaxBytes + 2) / 3 * 4

var imageHostExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".bmp": true, ".svg": true, ".avif": true,
	".heic": true, ".heif": true, ".ico": true, ".tif": true,
	".tiff": true,
}

// ImageHostUploadResult is one uploaded image plus its direct link.
type ImageHostUploadResult struct {
	URL       string `json:"url"`
	ShareURL  string `json:"shareUrl,omitempty"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Ref       string `json:"ref"`
	CanRevoke bool   `json:"canRevoke"`
	// ExpireDays / ExpiresAt (v0.72.26): lifetime chosen at
	// upload; 0 / "" = never expires.
	ExpireDays int    `json:"expireDays,omitempty"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
}

// ImageHostUpload uploads one image (base64) into folderRef on
// the mount ("" = mount root; the folder is created if missing)
// and mints its direct link.
func (a *App) ImageHostUpload(ctx context.Context, mountID, folderRef, name, dataBase64 string, expireDays int) (ImageHostUploadResult, error) {
	// Preflight the target drive before any bytes move:
	// an expired token must read as 「盘名」的授权已过期,
	// not as whatever provider error the upload happens
	// to surface. The menu path resolves this earlier
	// (resolveMenuBarImageHost "expired"); the page path
	// lands here.
	if m, err := a.MountByID(mountID); err == nil && m != nil &&
		m.Status == domain.MountAuthExpired {
		return ImageHostUploadResult{}, fmt.Errorf(
			"app: 「%s」的授权已过期，图片没上传。重新授权后再试，或在图床页换一个网盘", m.DisplayName)
	}
	if len(dataBase64) > imageHostMaxBase64Len {
		return ImageHostUploadResult{}, fmt.Errorf(
			"app: 图片超过 50 MB，图床暂不支持这么大的图，请压缩或换一张小一点的")
	}
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("imagehost: upload mount=%s: %v", mountID, err)
		return ImageHostUploadResult{}, fmt.Errorf("app: %s", humanCloudError("上传图片", providerKindOf(a, mountID), err))
	}
	data, err := base64.StdEncoding.DecodeString(dataBase64)
	if err != nil {
		return ImageHostUploadResult{}, fmt.Errorf("app: 图片数据读不出来，请重新选择或粘贴")
	}
	res, err := uploadImageHost(ctx, mountID, p, folderRef, name, data, expireDays, time.Now())
	if err == nil {
		a.recordImageHostLink(mountID, res.Ref, res.Name, res.Size, res.URL, res.ShareURL, res.ExpireDays, res.ExpiresAt)
	}
	if err != nil {
		log.Printf("imagehost: upload mount=%s name=%s: %v", mountID, name, err)
		// uploadImageHost already returns plain-language errors
		// for the cases it can name; anything else is a cloud
		// failure and goes through humanCloudError.
		if strings.HasPrefix(err.Error(), "app: ") {
			// Quota preflight refusal: name the drive.
			if strings.Contains(err.Error(), "这个网盘空间已满") {
				if m, merr := a.MountByID(mountID); merr == nil && m != nil && m.DisplayName != "" {
					return ImageHostUploadResult{}, fmt.Errorf("app: %s",
						strings.Replace(err.Error()[len("app: "):], "这个网盘", "「"+m.DisplayName+"」", 1))
				}
			}
			return ImageHostUploadResult{}, err
		}
		if isQuotaError(err) {
			// 507/quotaLimitReached（2026-12-29 真机）：说清
			// 哪个盘满了、图片没传、出路在哪，照授权过期
			// 那条的口径，不让用户反复重试。
			mountName := "这个网盘"
			if m, merr := a.MountByID(mountID); merr == nil && m != nil && m.DisplayName != "" {
				mountName = "「" + m.DisplayName + "」"
			}
			return ImageHostUploadResult{}, fmt.Errorf(
				"app: %s空间已满，图片没上传。清理该盘（含回收站，回收站也占空间）或在图床页换一个网盘", mountName)
		}
		return ImageHostUploadResult{}, fmt.Errorf("app: %s", humanCloudError("上传图片", providerKindOf(a, mountID), err))
	}
	return res, nil
}

func uploadImageHost(ctx context.Context, mountID string, p storage.Provider, folderRef, name string, data []byte, expireDays int, now time.Time) (ImageHostUploadResult, error) {
	hoster, ok := p.(storage.ImageHoster)
	if !ok {
		return ImageHostUploadResult{}, fmt.Errorf("app: 这个网盘还不支持图床")
	}
	// Preflight before any bytes move: an S3/R2 mount without
	// a public domain cannot mint a link at all.
	if pre, ok := p.(storage.ImageHostPreflight); ok {
		if err := pre.ImageHostReady(); err != nil {
			if errors.Is(err, storage.ErrImageHostNeedsPublicDomain) {
				return ImageHostUploadResult{}, fmt.Errorf("app: 这个 S3/R2 网盘还没填公开访问域名：编辑这个网盘，填上绑定的自定义域名或 pub-xxx.r2.dev 地址（桶需开启公开访问，建议单独建一个桶放图床）")
			}
			return ImageHostUploadResult{}, err
		}
	}
	switch expireDays {
	case 0, 1, 7, 30:
	default:
		return ImageHostUploadResult{}, fmt.Errorf("app: 有效期只能选不过期、1 天、7 天或 30 天")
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
		return ImageHostUploadResult{}, fmt.Errorf(
			"app: 图片超过 50 MB（这张约 %.1f MB），图床暂不支持这么大的图，请压缩或换一张小一点的",
			float64(len(data))/(1<<20))
	}
	if err := imageHostQuotaPreflight(ctx, p, int64(len(data))); err != nil {
		return ImageHostUploadResult{}, err
	}
	folder, err := cleanImageHostFolder(folderRef)
	if err != nil {
		return ImageHostUploadResult{}, err
	}
	// Date subfolder (v0.72.28): uploads land under
	// <picked folder>/YYYY-MM-DD/ (local date) so a busy
	// 图床 folder stays browsable by day. Root picks land in
	// a bare date folder at the mount root.
	folder = joinRef(folder, now.Format("2006-01-02"))
	if err := ensureImageHostFolder(ctx, p, folder); err != nil {
		return ImageHostUploadResult{}, err
	}
	// Expiry (v0.72.26): expiring uploads land in an
	// expire-<n>d subfolder under the date folder and the
	// lifecycle rule (prefix = that full path) is merged
	// BEFORE the upload, so a permission failure leaves no
	// orphan image behind.
	if expireDays > 0 {
		expirer, ok := p.(storage.ImageHostExpirer)
		if !ok {
			return ImageHostUploadResult{}, fmt.Errorf("app: 这个网盘不支持图床有效期（目前只有 S3/R2 可以），请选不过期")
		}
		folder = joinRef(folder, fmt.Sprintf("expire-%dd", expireDays))
		if err := ensureImageHostFolder(ctx, p, folder); err != nil {
			return ImageHostUploadResult{}, err
		}
		if err := expirer.EnsureImageHostExpiry(ctx, folder, expireDays); err != nil {
			if errors.Is(err, storage.ErrImageHostExpiryPermission) {
				return ImageHostUploadResult{}, fmt.Errorf("app: 设置有效期失败：这个密钥没有改桶生命周期规则的权限。R2 需要 Admin 权限的 API 令牌（对象读写令牌不够），换一个 Admin 令牌重新填写凭证后再试，或选不过期")
			}
			return ImageHostUploadResult{}, fmt.Errorf("app: 设置有效期失败，图片没有上传，请稍后再试")
		}
	}
	// Never overwrite an earlier hosted image: a same-name file
	// (pasted images are all "pasted-image.png", clipboard
	// uploads are named to the second) gets a timestamp
	// suffix, then a counter if that also exists. The chosen
	// ref is reserved in-process until the upload lands:
	// Stat-then-Upload alone races when two same-name
	// uploads run concurrently (⌃⌥U pressed twice in the
	// same second, page + menu together) — both Stat-miss,
	// both upload to one ref, and the second silently
	// overwrites the first (or fails on providers that
	// refuse same-name creates). A reserved ref counts as
	// taken, so the second upload stamps instead.
	ref, release, err := claimImageHostRef(ctx, mountID, p, folder, name, now)
	if err != nil {
		return ImageHostUploadResult{}, err
	}
	defer release()
	name = path.Base(ref)
	node, err := p.Upload(ctx, ref, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ImageHostUploadResult{}, err
	}
	links, err := hoster.ImageDirectLink(ctx, ref)
	if err != nil {
		if errors.Is(err, storage.ErrImageHostNeedsPublicDomain) {
			return ImageHostUploadResult{}, fmt.Errorf("app: 图片已上传，但这个 S3/R2 网盘还没填公开访问域名，生成不了直链：编辑网盘填上自定义域名或 pub-xxx.r2.dev 后，在文件列表里右键重试")
		}
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "anonymous") || strings.Contains(low, "sharingdisabled") ||
			strings.Contains(low, "not allowed") || strings.Contains(low, "accessdenied") ||
			strings.Contains(low, "external sharing") {
			return ImageHostUploadResult{}, fmt.Errorf("app: 图片已上传，但生成直链失败：大概率是组织或站点策略不允许「任何人」匿名链接（图床直链需要任何人可查看的链接）。请联系管理员开启外部分享，或在图床页换一个网盘")
		}
		return ImageHostUploadResult{}, fmt.Errorf("app: 图片已上传到 %s，但生成直链失败，请稍后在文件列表里右键重试", ref)
	}
	res := ImageHostUploadResult{URL: links.DirectURL, ShareURL: links.ShareURL, Name: name, Size: int64(len(data)), Ref: ref, ExpireDays: expireDays}
	if expireDays > 0 {
		res.ExpiresAt = now.AddDate(0, 0, expireDays).UTC().Format(time.RFC3339)
	}
	if node.Size > 0 {
		res.Size = node.Size
	}
	if _, ok := p.(storage.ShareRevoker); ok {
		res.CanRevoke = true
	}
	return res, nil
}

// isQuotaError reports whether err is a storage-quota refusal:
// Graph 507 / quotaLimitReached (OneDrive, 2026-12-29 图床真机)
// and the quota wordings humanCloudError already maps. 507 only
// counts as a standalone token, never inside a filename.
func isQuotaError(err error) bool {
	msg := err.Error()
	return containsHTTPCode(msg, "507") ||
		strings.Contains(msg, "quotaLimitReached") ||
		strings.Contains(msg, "insufficient_storage") ||
		strings.Contains(msg, "insufficient_space") ||
		strings.Contains(msg, "storage quota") ||
		strings.Contains(msg, "Insufficient Storage")
}

// imageHostQuotaPreflight refuses the upload up front when the
// target drive provably has no room, instead of walking into a
// 507 at Mkdir/Upload time. RemainingQuotaSource (OneDrive
// remaining+state) wins; QuotaSource total-used is the fallback.
// A probe failure never blocks the upload — the write itself
// will surface the real error. The mount name is added by the
// caller for write-path quota errors; the preflight refusal is
// already plain language, so it names the way out generically.
func imageHostQuotaPreflight(ctx context.Context, p storage.Provider, size int64) error {
	full := fmt.Errorf("app: 这个网盘空间已满，图片没上传。清理该盘（含回收站，回收站也占空间）或在图床页换一个网盘")
	if rq, ok := p.(storage.RemainingQuotaSource); ok {
		remaining, state, err := rq.QuotaRemaining(ctx)
		if err == nil {
			if state == "exceeded" || (remaining >= 0 && remaining < size) {
				return full
			}
			return nil
		}
		log.Printf("imagehost: quota preflight probe failed (upload continues): %v", err)
		return nil
	}
	if qs, ok := p.(storage.QuotaSource); ok {
		used, total, err := qs.Quota(ctx)
		if err == nil && total > 0 && total-used < size {
			return full
		}
		if err != nil {
			log.Printf("imagehost: quota preflight probe failed (upload continues): %v", err)
		}
	}
	return nil
}

// imageHostRefClaims holds the refs uploadImageHost has
// claimed but not yet landed (see the claim site). Keyed
// by mount ID + ref — a stable identity, unlike the
// provider pointer, which a mount rebuild replaces while
// an upload is still in flight (the rebuilt provider's
// claim then missed the held ref and raced it). Two
// mounts may share a folder path without blocking each
// other.
var imageHostRefClaims = struct {
	sync.Mutex
	held map[string]bool
}{held: map[string]bool{}}

// claimImageHostRef picks the first free ref for name in
// folder — the name itself, then name-<timestamp>, then
// name-<timestamp>-<n> — where "free" means provably not
// on the cloud (Stat says not-found) nor claimed by a
// concurrent upload, and reserves it until the returned
// release runs. Any other Stat failure (network, auth,
// rate limit) aborts the claim: the name may well be
// taken, and uploading onto it would overwrite the
// earlier hosted image — the exact thing the claim
// exists to prevent.
func claimImageHostRef(ctx context.Context, mountID string, p storage.Provider, folder, name string, now time.Time) (string, func(), error) {
	stem := strings.TrimSuffix(name, path.Ext(name))
	ext := path.Ext(name)
	candidate := func(i int) string {
		switch i {
		case 0:
			return joinRef(folder, name)
		case 1:
			return joinRef(folder, fmt.Sprintf("%s-%s%s", stem, now.Format("20060102-150405"), ext))
		default:
			return joinRef(folder, fmt.Sprintf("%s-%s-%d%s", stem, now.Format("20060102-150405"), i, ext))
		}
	}
	for i := 0; ; i++ {
		ref := candidate(i)
		key := mountID + "\x00" + ref
		imageHostRefClaims.Lock()
		held := imageHostRefClaims.held[key]
		if !held {
			// Reserve before Stat: checking the cloud
			// outside the lock is fine (a landed file
			// stays landed), but two claimants must not
			// both pass the held check for one ref.
			imageHostRefClaims.held[key] = true
		}
		imageHostRefClaims.Unlock()
		if held {
			continue
		}
		release := func() {
			imageHostRefClaims.Lock()
			delete(imageHostRefClaims.held, key)
			imageHostRefClaims.Unlock()
		}
		if _, err := p.Stat(ctx, ref); err == nil {
			release() // already on the cloud; try the next name
			continue
		} else if !storage.IsNotFound(err) {
			release()
			log.Printf("imagehost: claim stat mount=%s ref=%s: %v", mountID, ref, err)
			return "", func() {}, fmt.Errorf(
				"app: 检查图床目标位置时网盘没响应，图片没有上传（怕覆盖已有的图），请稍后再试")
		}
		return ref, release, nil
	}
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
		if !storage.IsNotFound(err) {
			// Only a provable not-found earns a Mkdir. Any other
			// Stat failure (auth, network, quota) is the real
			// error — a Mkdir on top would mask it with its own.
			return err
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

// --- 图床链接记录 (v0.72.24) -----------------------------------
//
// Every minted direct link — 图床 page upload or file-list
// right-click — lands in the local image_host_links table so
// the 图床 page can list the whole history for re-copying or
// revoking. Recording is best-effort: the link is already live
// on the cloud, so a local write failure is logged, never
// turned into an upload failure.

// recordImageHostLink stores one minted link (upsert per
// mount+ref in the cache layer).
func (a *App) recordImageHostLink(mountID, ref, name string, size int64, directURL, shareURL string, expireDays int, expiresAt string) {
	if a.DB == nil || directURL == "" {
		return
	}
	mountName := ""
	if m, err := a.MountByID(mountID); err == nil && m != nil {
		mountName = m.DisplayName
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		log.Printf("imagehost: record link mount=%s ref=%s: %v", mountID, ref, err)
		return
	}
	var expires time.Time
	if expiresAt != "" {
		expires, _ = time.Parse(time.RFC3339, expiresAt)
	}
	err := a.DB.RecordImageHostLink(cache.ImageHostLink{
		ID:         "img-" + hex.EncodeToString(b[:]),
		MountID:    mountID,
		MountName:  mountName,
		Ref:        ref,
		Name:       name,
		Size:       size,
		DirectURL:  directURL,
		ShareURL:   shareURL,
		CreatedAt:  time.Now(),
		ExpireDays: expireDays,
		ExpiresAt:  expires,
	})
	if err != nil {
		log.Printf("imagehost: record link mount=%s ref=%s: %v", mountID, ref, err)
	}
}

// ImageHostRecord is one history row for the 图床 page.
// CreatedAt is RFC3339; Revoked rows stay listed, marked 已失效.
type ImageHostRecord struct {
	ID        string `json:"id"`
	MountID   string `json:"mountId"`
	MountName string `json:"mountName"`
	Ref       string `json:"ref"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	URL       string `json:"url"`
	ShareURL  string `json:"shareUrl,omitempty"`
	Revoked   bool   `json:"revoked"`
	CreatedAt string `json:"createdAt"`
	// ExpireDays / ExpiresAt (v0.72.26); CanRevoke is false
	// for S3/R2 public-domain links (no share to delete —
	// the link dies with the object or public access off).
	ExpireDays int    `json:"expireDays,omitempty"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
	CanRevoke  bool   `json:"canRevoke"`
}

// ListImageHostRecords returns the whole 图床 history, newest
// first. MountName prefers the mount's current display name
// and falls back to the snapshot taken at mint time (mount
// renamed or removed since).
func (a *App) ListImageHostRecords() ([]ImageHostRecord, error) {
	if a.DB == nil {
		return []ImageHostRecord{}, nil
	}
	rows, err := a.DB.ListImageHostLinks()
	if err != nil {
		log.Printf("imagehost: list records: %v", err)
		return nil, fmt.Errorf("app: 读取图床记录失败，请重试")
	}
	out := make([]ImageHostRecord, 0, len(rows))
	for _, r := range rows {
		rec := ImageHostRecord{
			ID: r.ID, MountID: r.MountID, MountName: r.MountName,
			Ref: r.Ref, Name: r.Name, Size: r.Size, URL: r.DirectURL,
			ShareURL: r.ShareURL, Revoked: r.Revoked,
			CreatedAt:  r.CreatedAt.Format(time.RFC3339),
			ExpireDays: r.ExpireDays,
		}
		if !r.ExpiresAt.IsZero() {
			rec.ExpiresAt = r.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if m, err := a.MountByID(r.MountID); err == nil && m != nil {
			if m.DisplayName != "" {
				rec.MountName = m.DisplayName
			}
			rec.CanRevoke = m.Caps.SupportsRevokeShare
		}
		out = append(out, rec)
	}
	return out, nil
}

// DeleteImageHostRecord removes one history row. The share
// itself stays live — deleting the record never revokes.
func (a *App) DeleteImageHostRecord(id string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 图床记录不可用")
	}
	if err := a.DB.DeleteImageHostLink(id); err != nil {
		log.Printf("imagehost: delete record %s: %v", id, err)
		return fmt.Errorf("app: 删除图床记录失败，请重试")
	}
	return nil
}

// RevokeImageHostRecord revokes the share behind one history
// row (the same RevokeShare as the file detail) and marks the
// row 已失效. The row stays as history.
func (a *App) RevokeImageHostRecord(ctx context.Context, id string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 图床记录不可用")
	}
	row, ok, err := a.DB.GetImageHostLink(id)
	if err != nil {
		log.Printf("imagehost: get record %s: %v", id, err)
		return fmt.Errorf("app: 读取图床记录失败，请重试")
	}
	if !ok {
		return fmt.Errorf("app: 这条图床记录已经不在了")
	}
	if row.Revoked {
		return nil
	}
	// RevokeShare marks the history rows revoked on success.
	return a.RevokeShare(ctx, row.MountID, row.Ref)
}
