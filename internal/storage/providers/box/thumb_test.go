// SPDX-License-Identifier: MPL-2.0
package box

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// TestBoxThumbnailBytes pins the official thumbnail endpoint
// behaviour: 200 bytes pass through, 202 retries then gives
// up as ErrNoThumbnail (placeholder never returned), 302/404
// are ErrNoThumbnail without following the placeholder.
func TestBoxThumbnailBytes(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	if _, err := p.Upload(ctx, "photo.jpg", bytes.NewReader([]byte("jpegdata")), 8); err != nil {
		t.Fatalf("Upload: %v", err)
	}

	body, ct, err := p.ThumbnailBytes(ctx, "photo.jpg", 320)
	if err != nil {
		t.Fatalf("ThumbnailBytes 200: %v", err)
	}
	data, _ := io.ReadAll(body)
	body.Close()
	if ct != "image/jpeg" || len(data) != 4 {
		t.Fatalf("ThumbnailBytes = %q %d bytes", ct, len(data))
	}

	mock.thumbMode = "202then200"
	mock.thumb202Left = 1
	body, _, err = p.ThumbnailBytes(ctx, "photo.jpg", 320)
	if err != nil {
		t.Fatalf("ThumbnailBytes 202->200: %v", err)
	}
	body.Close()

	mock.thumbMode = "202"
	if _, _, err := p.ThumbnailBytes(ctx, "photo.jpg", 320); !errors.Is(err, storage.ErrNoThumbnail) {
		t.Fatalf("ThumbnailBytes 202 forever err = %v, want ErrNoThumbnail", err)
	}

	for _, mode := range []string{"302", "404"} {
		mock.thumbMode = mode
		if _, _, err := p.ThumbnailBytes(ctx, "photo.jpg", 320); !errors.Is(err, storage.ErrNoThumbnail) {
			t.Fatalf("ThumbnailBytes %s err = %v, want ErrNoThumbnail", mode, err)
		}
	}
	// Box's official cap is 320px: a 960-tier ask clamps to
	// max 320 rather than erroring or inventing a size.
	mock.thumbMode = ""
	body, _, err = p.ThumbnailBytes(ctx, "photo.jpg", 960)
	if err != nil {
		t.Fatalf("ThumbnailBytes 960: %v", err)
	}
	body.Close()
	if !strings.Contains(mock.thumbQuery, "max_width=320") ||
		!strings.Contains(mock.thumbQuery, "max_height=320") {
		t.Fatalf("960 ask query = %q, want max 320 clamp", mock.thumbQuery)
	}
	if !p.Caps().SupportsThumbnail {
		t.Fatal("Caps.SupportsThumbnail = false, want true")
	}
}
