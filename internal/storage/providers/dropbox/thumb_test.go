// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"errors"
	"io"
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

	// Videos have no official Dropbox poster.
	if _, _, err := p.ThumbnailBytes(ctx, "clip.mp4", 320); !errors.Is(err, storage.ErrNoThumbnail) {
		t.Fatalf("video thumb err = %v, want ErrNoThumbnail", err)
	}
	if _, _, err := p.ThumbnailBytes(ctx, "x.heic", 320); !errors.Is(err, storage.ErrNoThumbnail) {
		t.Fatalf("heic thumb err = %v, want ErrNoThumbnail", err)
	}
}
