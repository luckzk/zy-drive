// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
)

// TestFavoritesRoundTrip (v0.32.0, migration v54): starring,
// re-starring (upsert refreshes the display values without
// duplicating the row), per-mount isolation of the same ref,
// and removal.
func TestFavoritesRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(); err != nil || v != 55 {
		t.Fatalf("schema version = %d, err = %v, want 55", v, err)
	}

	if err := db.AddFavorite("m1", "/a.txt", "/a.txt", "a.txt", false); err != nil {
		t.Fatalf("AddFavorite: %v", err)
	}
	if ok, err := db.IsFavorite("m1", "/a.txt"); err != nil || !ok {
		t.Fatalf("IsFavorite: ok=%v err=%v, want true", ok, err)
	}
	if ok, err := db.IsFavorite("m1", "/other.txt"); err != nil || ok {
		t.Fatalf("IsFavorite other: ok=%v err=%v, want false", ok, err)
	}
	// Re-starring the same file renames it in place, no dup.
	if err := db.AddFavorite("m1", "/a.txt", "/renamed.txt", "renamed.txt", false); err != nil {
		t.Fatalf("AddFavorite again: %v", err)
	}
	// Same ref on another mount is a separate star.
	if err := db.AddFavorite("m2", "/a.txt", "/a.txt", "a.txt", false); err != nil {
		t.Fatalf("AddFavorite m2: %v", err)
	}
	got, err := db.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListFavorites: got %d, want 2", len(got))
	}
	var m1 *Favorite
	for i := range got {
		if got[i].MountID == "m1" {
			m1 = &got[i]
		}
	}
	if m1 == nil || m1.Name != "renamed.txt" || m1.Path != "/renamed.txt" {
		t.Fatalf("m1 favorite: got %+v, want renamed.txt", m1)
	}
	if m1.AddedAt.IsZero() {
		t.Fatalf("m1 favorite: AddedAt must be set")
	}

	if err := db.RemoveFavorite("m1", "/a.txt"); err != nil {
		t.Fatalf("RemoveFavorite: %v", err)
	}
	if ok, _ := db.IsFavorite("m1", "/a.txt"); ok {
		t.Fatalf("IsFavorite after remove: want false")
	}
	// Removing a row that is not there is a no-op.
	if err := db.RemoveFavorite("m1", "/a.txt"); err != nil {
		t.Fatalf("RemoveFavorite missing: %v", err)
	}
	// DeleteFavorites removes exactly the rows handed in.
	n, err := db.DeleteFavorites([]Favorite{{MountID: "m2", Ref: "/a.txt"}})
	if err != nil || n != 1 {
		t.Fatalf("DeleteFavorites: n=%d err=%v, want 1", n, err)
	}
	got, err = db.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites after delete: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListFavorites after delete: got %d, want 0", len(got))
	}
}
