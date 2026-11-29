// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestNodesRoundTripNewFields covers the v0.22.0 detail fields
// (storageClass / createdAt / shared, migration v30): a node written
// through UpsertNodes must come back with all three fields from both
// ListCached and SearchLocal, and a re-upsert must overwrite them
// (the ON CONFLICT path), not leave stale values behind.
func TestNodesRoundTripNewFields(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(); err != nil || v != 46 {
		t.Fatalf("schema version = %d, err = %v, want 46", v, err)
	}

	modTime := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	want := []domain.Node{
		{Path: "/report.pdf", Ref: "id-1", Size: 1024, ModTime: modTime,
			Mime: "application/pdf", StorageClass: "STANDARD_IA",
			CreatedAt: "2026-11-20T08:30:00Z", Shared: true},
		{Path: "/notes.txt", Ref: "id-2", Size: 42, ModTime: modTime,
			Mime: "text/plain"},
	}
	if err := db.UpsertNodes("m1", "", want); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	cached, err := db.ListCached("m1", "")
	if err != nil {
		t.Fatalf("ListCached: %v", err)
	}
	check := func(got []domain.Node, where string) {
		if len(got) != 2 {
			t.Fatalf("%s: got %d nodes, want 2", where, len(got))
		}
		byPath := map[string]domain.Node{}
		for _, n := range got {
			byPath[n.Path] = n
		}
		rep := byPath["/report.pdf"]
		if rep.StorageClass != "STANDARD_IA" || rep.CreatedAt != "2026-11-20T08:30:00Z" || !rep.Shared {
			t.Fatalf("%s: report.pdf = storageClass %q createdAt %q shared %v, want STANDARD_IA / 2026-11-20T08:30:00Z / true",
				where, rep.StorageClass, rep.CreatedAt, rep.Shared)
		}
		notes := byPath["/notes.txt"]
		if notes.StorageClass != "" || notes.CreatedAt != "" || notes.Shared {
			t.Fatalf("%s: notes.txt = storageClass %q createdAt %q shared %v, want empty / empty / false",
				where, notes.StorageClass, notes.CreatedAt, notes.Shared)
		}
	}
	check(cached, "ListCached")

	found, err := db.SearchLocal("m1", "report", 50)
	if err != nil {
		t.Fatalf("SearchLocal: %v", err)
	}
	if len(found) != 1 {
		t.Fatalf("SearchLocal: got %d nodes, want 1", len(found))
	}
	if found[0].StorageClass != "STANDARD_IA" || found[0].CreatedAt != "2026-11-20T08:30:00Z" || !found[0].Shared {
		t.Fatalf("SearchLocal: report.pdf = storageClass %q createdAt %q shared %v, want STANDARD_IA / 2026-11-20T08:30:00Z / true",
			found[0].StorageClass, found[0].CreatedAt, found[0].Shared)
	}

	// Re-upsert with changed detail fields: the conflict update
	// must overwrite them, not keep the first write's values.
	want[0].StorageClass = "GLACIER"
	want[0].CreatedAt = "2026-11-21T09:00:00Z"
	want[0].Shared = false
	if err := db.UpsertNodes("m1", "", want); err != nil {
		t.Fatalf("UpsertNodes (second): %v", err)
	}
	cached, err = db.ListCached("m1", "")
	if err != nil {
		t.Fatalf("ListCached (second): %v", err)
	}
	if len(cached) != 2 {
		t.Fatalf("ListCached (second): got %d nodes, want 2", len(cached))
	}
	byPath := map[string]domain.Node{}
	for _, n := range cached {
		byPath[n.Path] = n
	}
	rep := byPath["/report.pdf"]
	if rep.StorageClass != "GLACIER" || rep.CreatedAt != "2026-11-21T09:00:00Z" || rep.Shared {
		t.Fatalf("ListCached (second): report.pdf = storageClass %q createdAt %q shared %v, want GLACIER / 2026-11-21T09:00:00Z / false",
			rep.StorageClass, rep.CreatedAt, rep.Shared)
	}
}
