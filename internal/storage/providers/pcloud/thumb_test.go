// SPDX-License-Identifier: MPL-2.0
package pcloud

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// TestPcloudThumbnail pins getthumblink: hosts+path becomes a
// fetchable link (token never in the URL), size obeys the
// divisible-by-4/5 rule, and 1014/3001 map to ErrNoThumbnail.
func TestPcloudThumbnail(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	if _, err := p.Upload(ctx, "photo.jpg", bytes.NewReader([]byte("jpegdata")), 8); err != nil {
		t.Fatalf("Upload: %v", err)
	}

	u, err := p.Thumbnail(ctx, "photo.jpg")
	if err != nil {
		t.Fatalf("Thumbnail: %v", err)
	}
	if !strings.HasPrefix(u, srv.URL+"/thumb/") || strings.Contains(u, "test-token") {
		t.Fatalf("Thumbnail URL = %q", u)
	}
	if mock.thumbSize != "320x320" {
		t.Fatalf("size param = %q", mock.thumbSize)
	}
	// The gallery's Retina tiers ride the same official
	// size parameter.
	for _, width := range []int{640, 960} {
		if _, err := p.ThumbnailSized(ctx, "photo.jpg", width); err != nil {
			t.Fatalf("ThumbnailSized(%d): %v", width, err)
		}
		want := "640x640"
		if width == 960 {
			want = "960x960"
		}
		if mock.thumbSize != want {
			t.Fatalf("ThumbnailSized(%d) size param = %q, want %q", width, mock.thumbSize, want)
		}
	}

	for _, result := range []int{1014, 3001} {
		mock.thumbResult = result
		if _, err := p.Thumbnail(ctx, "photo.jpg"); !errors.Is(err, storage.ErrNoThumbnail) {
			t.Fatalf("Thumbnail result %d err = %v, want ErrNoThumbnail", result, err)
		}
	}
	if !p.Caps().SupportsThumbnail {
		t.Fatal("Caps.SupportsThumbnail = false, want true")
	}
}
