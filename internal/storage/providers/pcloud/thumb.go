// SPDX-License-Identifier: MPL-2.0
package pcloud

import (
	"context"
	"fmt"
	"strings"

	"github.com/luckzk/zy-drive/internal/storage"
)

// thumb.go — pCloud official thumbnail link (verified against
// docs.pcloud.com/methods/thumbnails/getthumblink, 2026-12-26):
// GET /getthumblink?fileid=…&size=320x320 returns hosts+path
// like getfilelink, a temporary fetchable link — exactly the
// storage.Thumber URL shape. Auth is the existing Bearer
// header; the token never goes in the URL. Only files whose
// metadata thumb=true can be thumbnailed (images/videos);
// result 1014 (type cannot) and 3001 (generation failed) map
// to storage.ErrNoThumbnail so the gallery falls back instead
// of erroring the card. NOTE: the single-file response shape
// is inferred from the documented batch form (getthumbslinks,
// same hosts/path/expires fields); it still needs a real
// account or contract-test confirmation — the mock test pins
// the shape we parse.

var (
	_ storage.Thumber        = (*Provider)(nil)
	_ storage.ThumbnailSized = (*Provider)(nil)
)

// Thumbnail implements storage.Thumber at the 320 tier.
func (p *Provider) Thumbnail(ctx context.Context, ref string) (string, error) {
	return p.ThumbnailSized(ctx, ref, 320)
}

// ThumbnailSized implements storage.ThumbnailSized: the
// official size=WxH parameter carries the gallery's tier
// (320/640/960, all divisible by 4 as required).
func (p *Provider) ThumbnailSized(ctx context.Context, ref string, width int) (string, error) {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	if isDir {
		return "", p.wrap("Thumbnail", fmt.Errorf("pcloud: %q is a folder", ref))
	}
	var out struct {
		pcloudError
		Hosts []string `json:"hosts"`
		Path  string   `json:"path"`
	}
	// size must be WIDTHxHEIGHT with both sides divisible by 4
	// or 5 (official constraint); a square box keeps the
	// aspect ratio (no crop) for the masonry layout, and the
	// gallery tiers 320/640/960 are all divisible by 4.
	if width <= 0 {
		width = 320
	}
	u := fmt.Sprintf("/getthumblink?fileid=%d&size=%dx%d", id, width, width)
	if err := p.doJSON(ctx, "Thumbnail", u, nil, &out); err != nil {
		return "", err
	}
	if out.Result == 1014 || out.Result == 3001 {
		return "", p.wrap("Thumbnail", storage.ErrNoThumbnail)
	}
	if err := out.err("Thumbnail"); err != nil {
		return "", p.wrap("Thumbnail", err)
	}
	if len(out.Hosts) == 0 || out.Path == "" {
		return "", p.wrap("Thumbnail", storage.ErrNoThumbnail)
	}
	host := out.Hosts[0]
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return host + out.Path, nil
	}
	return "https://" + host + out.Path, nil
}
