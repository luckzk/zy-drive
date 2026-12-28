// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"errors"
	"path/filepath"
	"testing"
)

// AddGallerySources is one transaction: a batch whose later
// pick overlaps a stored source rolls back the earlier picks
// too, and the refusal names both sides.
func TestAddGallerySourcesBatchRollsBack(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, _, err := db.AddGallerySource(GallerySource{
		ID: "gal-seed", MountID: "m1", Ref: "ref-photos", Path: "/照片", Enabled: true,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, _, err = db.AddGallerySources([]GallerySource{
		{ID: "gal-videos", MountID: "m1", Ref: "ref-videos", Path: "/视频", Enabled: true},
		{ID: "gal-2026", MountID: "m1", Ref: "ref-2026", Path: "/照片/2026", Enabled: true},
	})
	var oe *GalleryOverlapError
	if !errors.As(err, &oe) {
		t.Fatalf("batch err = %v, want GalleryOverlapError", err)
	}
	if oe.Candidate.Path != "/照片/2026" || oe.Existing.Path != "/照片" {
		t.Fatalf("overlap sides = %q vs %q", oe.Candidate.Path, oe.Existing.Path)
	}
	rows, err := db.ListGallerySources()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "gal-seed" {
		t.Fatalf("rows after refused batch = %+v, want only the seed (batch rolled back)", rows)
	}
	// A clean batch lands whole; re-adding one dedupes.
	got, added, err := db.AddGallerySources([]GallerySource{
		{ID: "gal-videos", MountID: "m1", Ref: "ref-videos", Path: "/视频", Enabled: true},
		{ID: "gal-music", MountID: "m1", Ref: "ref-music", Path: "/音乐", Enabled: true},
	})
	if err != nil || len(got) != 2 || !added[0] || !added[1] {
		t.Fatalf("clean batch = %+v added=%v err=%v", got, added, err)
	}
	got, added, err = db.AddGallerySources([]GallerySource{
		{ID: "gal-videos-2", MountID: "m1", Ref: "ref-videos", Path: "/视频", Enabled: true},
	})
	if err != nil || added[0] || got[0].ID != "gal-videos" {
		t.Fatalf("re-add = %+v added=%v err=%v, want dedupe to the stored row", got, added, err)
	}
}
