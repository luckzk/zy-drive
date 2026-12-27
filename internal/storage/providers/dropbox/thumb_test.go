// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// TestDropboxThumbnailBytes pins the official
// files/get_thumbnail_v2 byte endpoint: resource path form,
// size tier by width, and ErrNoThumbnail for videos /
// unsupported types / 409 (over 20MB) — never a
// get_temporary_link to the original file.
func TestDropboxThumbnailBytes(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()

	body, ct, err := p.ThumbnailBytes(ctx, "photos/a.jpg", 320)
	if err != nil {
		t.Fatalf("ThumbnailBytes: %v", err)
	}
	data, _ := io.ReadAll(body)
	body.Close()
	if ct != "image/jpeg" || !strings.Contains(string(data), "thumb-bytes") {
		t.Fatalf("thumb = %q %q", ct, data)
	}

	// Size tiers by gallery width (bestfit boxes, one step
	// up so portraits land near the requested width).
	fs := newMockFS()
	srv2 := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv2.Close()
	p2, err := newWithBases(storage.Config{Token: "test-token"}, srv2.URL, srv2.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	for _, tc := range []struct {
		width int
		want  string
	}{
		{320, `"size":"w640h480"`},
		{640, `"size":"w1024h768"`},
		{960, `"size":"w2048h1536"`},
	} {
		body, _, err := p2.ThumbnailBytes(ctx, "photos/a.jpg", tc.width)
		if err != nil {
			t.Fatalf("ThumbnailBytes(%d): %v", tc.width, err)
		}
		body.Close()
		if !strings.Contains(fs.thumbArg, tc.want) {
			t.Fatalf("ThumbnailBytes(%d) arg = %s, want %s", tc.width, fs.thumbArg, tc.want)
		}
	}

	// Videos have no official Dropbox poster.
	if _, _, err := p.ThumbnailBytes(ctx, "clip.mp4", 320); !errors.Is(err, storage.ErrNoThumbnail) {
		t.Fatalf("video thumb err = %v, want ErrNoThumbnail", err)
	}
	if _, _, err := p.ThumbnailBytes(ctx, "x.heic", 320); !errors.Is(err, storage.ErrNoThumbnail) {
		t.Fatalf("heic thumb err = %v, want ErrNoThumbnail", err)
	}
}
