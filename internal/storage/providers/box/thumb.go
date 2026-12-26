// SPDX-License-Identifier: MPL-2.0
package box

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// thumb.go — Box official thumbnail endpoint (verified against
// developer.box.com/reference/get-files-id-thumbnail-id,
// 2026-12-26): GET /files/{id}/thumbnail.jpg with
// min/max width+height (32–320) returns the image BYTES, not a
// fetchable URL, so Box implements storage.ThumbnailByter and
// the gallery service caches the bytes. Two traps, both handled
// here:
//   - 202 = still generating, Location points at a placeholder
//     and Retry-After says when to ask again. We retry a
//     bounded number of times, then report ErrNoThumbnail —
//     the placeholder is NEVER returned as the thumbnail.
//   - 302 = this file type cannot be thumbnailed, Location is
//     again a placeholder. Redirects are therefore NOT
//     followed (following would also carry the Bearer header
//     to the placeholder host via authTransport).
// 404 preview_cannot_be_generated is likewise ErrNoThumbnail.
// Images and videos are the supported types; anything else
// lands in the 302/404 path.

var _ storage.ThumbnailByter = (*Provider)(nil)

// ThumbnailBytes implements storage.ThumbnailByter.
func (p *Provider) ThumbnailBytes(ctx context.Context, ref string, width int) (io.ReadCloser, string, error) {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	if isDir {
		return nil, "", p.wrap("Thumbnail", fmt.Errorf("box: %q is a folder", ref))
	}
	if width <= 0 {
		width = 320
	}
	// Ask for a range, not a pinned size: Box serves discrete
	// tiers (jpg 32/160/320) and a pinned min=max can 400 on
	// small originals. min 160 / max 320 for the gallery's
	// 320 tier; smaller asks cap at the ask.
	minW := width / 2
	if minW < 32 {
		minW = 32
	}
	maxW := width
	if maxW > 320 {
		maxW = 320
	}
	if minW > maxW {
		minW = maxW
	}
	u := fmt.Sprintf("%s/files/%s/thumbnail.jpg?min_width=%d&max_width=%d&min_height=%d&max_height=%d",
		p.apiBase, url.PathEscape(id), minW, maxW, minW, maxW)

	// Clone the shared client with redirects stopped: the
	// retry/refresh discipline stays, the placeholder redirect
	// never gets followed (see file header).
	client := *p.client
	httpClient := *p.client.HTTP
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	client.HTTP = &httpClient

	for attempt := 0; ; attempt++ {
		req, err := p.newRequest(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, "", p.wrap("Thumbnail", err)
		}
		resp, err := client.Do(ctx, req)
		if err != nil {
			return nil, "", p.wrap("Thumbnail", err)
		}
		switch resp.StatusCode {
		case http.StatusOK:
			ct := resp.Header.Get("Content-Type")
			if ct == "" {
				ct = "image/jpeg"
			}
			return resp.Body, ct, nil
		case http.StatusAccepted:
			// Still generating: wait Retry-After (capped) and
			// ask again, at most twice.
			wait := 2 * time.Second
			if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
				wait = time.Duration(secs) * time.Second
			}
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if attempt >= 2 {
				return nil, "", p.wrap("Thumbnail", storage.ErrNoThumbnail)
			}
			select {
			case <-ctx.Done():
				return nil, "", p.wrap("Thumbnail", ctx.Err())
			case <-time.After(wait):
			}
		case http.StatusFound, http.StatusNotFound:
			// Placeholder redirect / preview cannot be
			// generated: no thumbnail for this file.
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return nil, "", p.wrap("Thumbnail", storage.ErrNoThumbnail)
		default:
			defer resp.Body.Close()
			return nil, "", p.wrap("Thumbnail", p.readError(resp))
		}
	}
}
