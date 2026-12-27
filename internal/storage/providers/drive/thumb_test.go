// SPDX-License-Identifier: MPL-2.0
package drive

import "testing"

// TestDriveThumbSizedURL pins the =sNNN rewrite: longest
// side, portrait scaled by aspect, flags preserved, unknown
// shapes untouched.
func TestDriveThumbSizedURL(t *testing.T) {
	for _, tc := range []struct {
		link        string
		width, w, h int
		want        string
	}{
		// Landscape: side is the tier width.
		{"https://lh3.googleusercontent.com/abc=s220", 640, 4000, 3000,
			"https://lh3.googleusercontent.com/abc=s640"},
		{"https://lh3.googleusercontent.com/abc=s220", 960, 4000, 3000,
			"https://lh3.googleusercontent.com/abc=s960"},
		// Portrait 3:4: side grows so the width reaches 640.
		{"https://lh3.googleusercontent.com/abc=s220", 640, 3000, 4000,
			"https://lh3.googleusercontent.com/abc=s854"},
		// Very tall portrait caps at 2048.
		{"https://lh3.googleusercontent.com/abc=s220", 960, 1000, 4000,
			"https://lh3.googleusercontent.com/abc=s2048"},
		// Flags preserved.
		{"https://lh3.googleusercontent.com/abc=s220-c", 640, 0, 0,
			"https://lh3.googleusercontent.com/abc=s640-c"},
		// No metadata: side is the tier width.
		{"https://lh3.googleusercontent.com/abc=s220", 320, 0, 0,
			"https://lh3.googleusercontent.com/abc=s320"},
		// sz=w form.
		{"https://drive.google.com/thumbnail?id=x&sz=w220", 640, 0, 0,
			"https://drive.google.com/thumbnail?id=x&sz=w640"},
		// Unknown shape: unchanged, never a guessed suffix.
		{"https://drive.google.com/thumbnail?id=x", 640, 0, 0,
			"https://drive.google.com/thumbnail?id=x"},
		// "=s" inside a query value is not a size suffix.
		{"https://example.com/?q=a=s220&x=1", 640, 0, 0,
			"https://example.com/?q=a=s220&x=1"},
	} {
		if got := driveThumbSizedURL(tc.link, tc.width, tc.w, tc.h); got != tc.want {
			t.Fatalf("driveThumbSizedURL(%q,%d,%d,%d) = %q, want %q",
				tc.link, tc.width, tc.w, tc.h, got, tc.want)
		}
	}
}
