// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
)

// TestRecentsRoundTrip (v0.32.0, migration v55): recording,
// re-recording (upsert moves the row to the top with the new
// kind), the 50-row page size, and deletion.
func TestRecentsRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(); err != nil || v != 62 {
		t.Fatalf("schema version = %d, err = %v, want 62", v, err)
	}

	if err := db.RecordRecent("m1", "/a.txt", "a.txt", RecentOpen, 10, false); err != nil {
		t.Fatalf("RecordRecent a: %v", err)
	}
	if err := db.RecordRecent("m1", "/b.txt", "b.txt", RecentPreview, 20, false); err != nil {
		t.Fatalf("RecordRecent b: %v", err)
	}
	got, err := db.ListRecents(50)
	if err != nil {
		t.Fatalf("ListRecents: %v", err)
	}
	if len(got) != 2 || got[0].Ref != "/b.txt" || got[1].Ref != "/a.txt" {
		t.Fatalf("ListRecents order: got %+v, want b then a", got)
	}
	if got[1].Kind != RecentOpen || got[1].Size != 10 {
		t.Fatalf("a.txt recent: got %+v, want kind open size 10", got[1])
	}
	// Touching a.txt again (rename) moves it to the top with
	// the new kind — one row, not two.
	if err := db.RecordRecent("m1", "/a.txt", "a2.txt", RecentRename, 10, false); err != nil {
		t.Fatalf("RecordRecent a again: %v", err)
	}
	got, err = db.ListRecents(50)
	if err != nil {
		t.Fatalf("ListRecents again: %v", err)
	}
	if len(got) != 2 || got[0].Ref != "/a.txt" || got[0].Kind != RecentRename || got[0].Name != "a2.txt" {
		t.Fatalf("ListRecents after re-record: got %+v, want a.txt (rename) first", got)
	}
	// Limit is honoured.
	got, err = db.ListRecents(1)
	if err != nil {
		t.Fatalf("ListRecents(1): %v", err)
	}
	if len(got) != 1 || got[0].Ref != "/a.txt" {
		t.Fatalf("ListRecents(1): got %+v, want only a.txt", got)
	}
	// DeleteRecents removes exactly the rows handed in.
	n, err := db.DeleteRecents([]Recent{{MountID: "m1", Ref: "/b.txt"}})
	if err != nil || n != 1 {
		t.Fatalf("DeleteRecents: n=%d err=%v, want 1", n, err)
	}
	got, err = db.ListRecents(50)
	if err != nil {
		t.Fatalf("ListRecents after delete: %v", err)
	}
	if len(got) != 1 || got[0].Ref != "/a.txt" {
		t.Fatalf("ListRecents after delete: got %+v, want only a.txt", got)
	}
}
