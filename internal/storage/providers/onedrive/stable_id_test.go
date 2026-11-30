// SPDX-License-Identifier: MPL-2.0
package onedrive

import "testing"

// TestNodeStableID (v0.25.0 #7): OneDrive Ref stays the display
// path, but the Graph item ID is exposed as StableID so a rename
// on another computer does not break the Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	it := driveItem{ID: "01ABCDEF", Name: "a.txt", Size: 5,
		File: &struct {
			MimeType string `json:"mimeType"`
			Hashes   struct {
				SHA1Hash     string `json:"sha1Hash"`
				QuickXorHash string `json:"quickXorHash"`
			} `json:"hashes"`
		}{MimeType: "text/plain"}}
	n := it.node("/a.txt")
	if n.Ref != "a.txt" || n.StableID != "01ABCDEF" {
		t.Fatalf("Ref/StableID = %q/%q, want a.txt/01ABCDEF", n.Ref, n.StableID)
	}
}
