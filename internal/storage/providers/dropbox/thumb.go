// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/luckzk/zy-drive/internal/storage"
)

// thumb.go — Dropbox official thumbnail endpoint
// (files/get_thumbnail_v2 on the content host, verified
// against the official SDK docs 2026-12-26): returns image
// BYTES for jpg/jpeg/png/tiff/tif/gif/webp/ppm/bmp under
// 20MB. Videos are NOT supported — there is no official
// Dropbox video poster, so a video gets ErrNoThumbnail and
// the gallery draws its labelled placeholder.
//
// This replaces the old Thumbnail() that returned a
// get_temporary_link URL: that link is the ORIGINAL file, so
// every gallery card downloaded the whole photo (and video
// cards tried to render the original video as an image).
// Dropbox therefore implements storage.ThumbnailByter (like
// Box) and no longer storage.Thumber; DirectURL keeps
// get_temporary_link for preview/playback, where the
// original is exactly what is wanted.

var _ storage.ThumbnailByter = (*Provider)(nil)

// dropboxThumbExts is the official supported set for
// get_thumbnail_v2. Anything else is ErrNoThumbnail without
// a network call.
var dropboxThumbExts = map[string]bool{
	"jpg": true, "jpeg": true, "png": true, "tiff": true,
	"tif": true, "gif": true, "webp": true, "ppm": true,
	"bmp": true,
}

// ThumbnailBytes implements storage.ThumbnailByter.
func (p *Provider) ThumbnailBytes(ctx context.Context, ref string, width int) (io.ReadCloser, string, error) {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(ref), "."))
	if !dropboxThumbExts[ext] {
		return nil, "", p.wrap("Thumbnail", storage.ErrNoThumbnail)
	}
	// Official size tiers; bestfit keeps the aspect ratio
	// inside the box. 480x320 covers the gallery's 320 tier,
	// 960x640 its 640 tier.
	size := "w480h320"
	if width > 400 {
		size = "w960h640"
	}
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/get_thumbnail_v2",
		map[string]any{
			"resource": map[string]any{".tag": "path", "path": normRef(ref)},
			"format":   "jpeg",
			"size":     size,
			"mode":     "bestfit",
		}, nil)
	if err != nil {
		return nil, "", p.wrap("Thumbnail", err)
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, "", p.wrap("Thumbnail", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		apiErr := p.readError(resp)
		// 409 = the file cannot be thumbnailed (over 20MB,
		// unsupported content); 415 likewise. Both are
		// definitive "no thumbnail", not transient failures.
		var ae *apiError
		if errors.As(apiErr, &ae) &&
			(ae.status == http.StatusConflict || ae.status == http.StatusUnsupportedMediaType) {
			return nil, "", p.wrap("Thumbnail", storage.ErrNoThumbnail)
		}
		return nil, "", p.wrap("Thumbnail", apiErr)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/jpeg"
	}
	if !strings.HasPrefix(ct, "image/") {
		// Never hand non-image bytes to an <img>.
		defer resp.Body.Close()
		return nil, "", p.wrap("Thumbnail",
			fmt.Errorf("dropbox: thumbnail content-type %q", ct))
	}
	return resp.Body, ct, nil
}
