// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"context"
	"strings"
	"testing"
)

// TestOneDriveThumbnailSizedTiers: Graph tiers are fixed
// (small 96 / medium 176 / large 800); gallery tiers all
// land on large, small asks take the covering tier.
func TestOneDriveThumbnailSizedTiers(t *testing.T) {
	p, m := newTestProvider(t, func(m *mockGraph) {
		m.addItem("photo.jpg", "root", false, []byte("jpeg"))
	})
	ctx := context.Background()
	for _, tc := range []struct {
		width int
		want  string
	}{
		{96, "/thumb/small-"},
		{176, "/thumb/med-"},
		{320, "/thumb/large-"},
		{640, "/thumb/large-"},
		{960, "/thumb/large-"},
	} {
		u, err := p.ThumbnailSized(ctx, "photo.jpg", tc.width)
		if err != nil {
			t.Fatalf("ThumbnailSized(%d): %v", tc.width, err)
		}
		if !strings.Contains(u, tc.want) {
			t.Fatalf("ThumbnailSized(%d) = %q, want tier %s", tc.width, u, tc.want)
		}
	}
	// Plain Thumber stays large-first.
	u, err := p.Thumbnail(ctx, "photo.jpg")
	if err != nil || !strings.Contains(u, "/thumb/large-") {
		t.Fatalf("Thumbnail = %q err=%v, want large", u, err)
	}
	_ = m
}
