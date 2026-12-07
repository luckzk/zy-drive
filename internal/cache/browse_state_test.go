// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
)

// TestBrowseStateRoundTrip (v0.43.0, migration v56): set / get /
// re-set (upsert refreshes in place, never duplicates) / per-mount
// isolation / delete, plus DeleteMount cleaning the row.
func TestBrowseStateRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(); err != nil || v != 61 {
		t.Fatalf("schema version = %d, err = %v, want 61", v, err)
	}

	// No row yet: open at the root.
	if _, found, err := db.GetBrowseState("m1"); err != nil || found {
		t.Fatalf("GetBrowseState empty: found=%v err=%v, want false", found, err)
	}
	if err := db.SetBrowseState("m1", "/Photos/2026", "/Photos/2026"); err != nil {
		t.Fatalf("SetBrowseState: %v", err)
	}
	st, found, err := db.GetBrowseState("m1")
	if err != nil || !found {
		t.Fatalf("GetBrowseState: found=%v err=%v, want true", found, err)
	}
	if st.Ref != "/Photos/2026" || st.Path != "/Photos/2026" {
		t.Fatalf("GetBrowseState: got %+v, want ref/path /Photos/2026", st)
	}
	// Re-navigation upserts in place.
	if err := db.SetBrowseState("m1", "/Docs", "/Docs"); err != nil {
		t.Fatalf("SetBrowseState again: %v", err)
	}
	st, _, _ = db.GetBrowseState("m1")
	if st.Ref != "/Docs" {
		t.Fatalf("GetBrowseState after re-set: got %q, want /Docs", st.Ref)
	}
	// Same ref on another mount is a separate row.
	if err := db.SetBrowseState("m2", "/Docs", "/Docs"); err != nil {
		t.Fatalf("SetBrowseState m2: %v", err)
	}
	if st, _, _ := db.GetBrowseState("m1"); st.Ref != "/Docs" {
		t.Fatalf("m1 row disturbed by m2: got %q", st.Ref)
	}
	// Delete is a no-op on a missing row, and clears a live one.
	if err := db.DeleteBrowseState("nope"); err != nil {
		t.Fatalf("DeleteBrowseState missing: %v", err)
	}
	if err := db.DeleteBrowseState("m1"); err != nil {
		t.Fatalf("DeleteBrowseState: %v", err)
	}
	if _, found, _ := db.GetBrowseState("m1"); found {
		t.Fatalf("GetBrowseState after delete: found, want false")
	}
}

// TestBrowseStateDeleteMount: removing a mount forgets its
// remembered directory along with the rest of its local rows.
func TestBrowseStateDeleteMount(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if err := db.SetBrowseState("m1", "/Photos", "/Photos"); err != nil {
		t.Fatalf("SetBrowseState: %v", err)
	}
	if err := db.DeleteMount("m1"); err != nil {
		t.Fatalf("DeleteMount: %v", err)
	}
	if _, found, _ := db.GetBrowseState("m1"); found {
		t.Fatalf("GetBrowseState after DeleteMount: found, want false")
	}
}
