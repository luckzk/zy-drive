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
	if v, err := db.SchemaVersion(); err != nil || v != 65 {
		t.Fatalf("schema version = %d, err = %v, want 65", v, err)
	}

	modTime := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	want := []domain.Node{
		{Path: "/report.pdf", Ref: "id-1", Size: 1024, ModTime: modTime,
			Mime: "application/pdf", StorageClass: "STANDARD_IA",
			CreatedAt: "2026-11-20T08:30:00Z", Shared: true,
			WebURL:         "https://drive.google.com/file/d/id-1/view",
			SharedReadOnly: true, NotDownloadable: true},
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
		// v0.72.10 display fields round-trip too (v63–v65).
		if rep.WebURL != "https://drive.google.com/file/d/id-1/view" || !rep.SharedReadOnly || !rep.NotDownloadable {
			t.Fatalf("%s: report.pdf = webUrl %q sharedReadOnly %v notDownloadable %v, want the written values",
				where, rep.WebURL, rep.SharedReadOnly, rep.NotDownloadable)
		}
		notes := byPath["/notes.txt"]
		if notes.StorageClass != "" || notes.CreatedAt != "" || notes.Shared || notes.WebURL != "" || notes.SharedReadOnly || notes.NotDownloadable {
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

// TestNodesRoundTripThumbStableNano covers v0.25.0 E9 + #7: a node
// written through UpsertNodes must come back from ListCached (and
// SearchLocal) with its ThumbURL, its StableID, and its ModTime at
// full nanosecond precision — otherwise the first background
// refresh after a cold-cache open swaps the selected object, and a
// cached listing can never re-anchor a renamed file. It also
// covers the pre-v0.25.0 rows: a seconds-precision RFC3339 value
// stored by an older build must still parse (to that precision),
// not come back as zero time.
func TestNodesRoundTripThumbStableNano(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	// Sub-second ModTime: S3 LastModified and friends carry it.
	modTime := time.Date(2026, 11, 30, 8, 0, 0, 123456789, time.UTC)
	want := []domain.Node{
		{Path: "/photo.jpg", Ref: "photo.jpg", StableID: "drive-id-1", Size: 2048,
			ModTime: modTime, Mime: "image/jpeg",
			ThumbURL: "https://example.invalid/thumb?id=1"},
		{Path: "/doc.txt", Ref: "doc.txt", Size: 10, ModTime: modTime,
			Mime: "text/plain"}, // no thumb, no stable ID: path identity
	}
	if err := db.UpsertNodes("m1", "", want); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}
	cached, err := db.ListCached("m1", "")
	if err != nil {
		t.Fatalf("ListCached: %v", err)
	}
	if len(cached) != 2 {
		t.Fatalf("ListCached: got %d nodes, want 2", len(cached))
	}
	byPath := map[string]domain.Node{}
	for _, n := range cached {
		byPath[n.Path] = n
	}
	photo := byPath["/photo.jpg"]
	if photo.ThumbURL != "https://example.invalid/thumb?id=1" {
		t.Fatalf("photo ThumbURL = %q, want the stored thumbnail URL", photo.ThumbURL)
	}
	if photo.StableID != "drive-id-1" {
		t.Fatalf("photo StableID = %q, want drive-id-1", photo.StableID)
	}
	if !photo.ModTime.Equal(modTime) || photo.ModTime.Nanosecond() != 123456789 {
		t.Fatalf("photo ModTime = %v, want %v (nanoseconds must survive)", photo.ModTime, modTime)
	}
	doc := byPath["/doc.txt"]
	if doc.ThumbURL != "" || doc.StableID != "" {
		t.Fatalf("doc ThumbURL/StableID = %q/%q, want empty/empty", doc.ThumbURL, doc.StableID)
	}
	if !doc.ModTime.Equal(modTime) {
		t.Fatalf("doc ModTime = %v, want %v", doc.ModTime, modTime)
	}

	// SearchLocal must carry the same three fields.
	found, err := db.SearchLocal("m1", "photo", 50)
	if err != nil {
		t.Fatalf("SearchLocal: %v", err)
	}
	if len(found) != 1 {
		t.Fatalf("SearchLocal: got %d nodes, want 1", len(found))
	}
	if found[0].ThumbURL != "https://example.invalid/thumb?id=1" ||
		found[0].StableID != "drive-id-1" || !found[0].ModTime.Equal(modTime) {
		t.Fatalf("SearchLocal: photo = thumb %q stable %q modTime %v, want stored values",
			found[0].ThumbURL, found[0].StableID, found[0].ModTime)
	}

	// Old-format row: seconds-precision RFC3339, written as an
	// older build would have (no thumb / stable columns set).
	if _, err := db.SQL.Exec(`UPDATE nodes SET mod_time = ? WHERE mount_id = ? AND path = ?`,
		"2026-11-30T08:00:00Z", "m1", "/doc.txt"); err != nil {
		t.Fatalf("backdate mod_time: %v", err)
	}
	cached, err = db.ListCached("m1", "")
	if err != nil {
		t.Fatalf("ListCached (old row): %v", err)
	}
	byPath = map[string]domain.Node{}
	for _, n := range cached {
		byPath[n.Path] = n
	}
	wantOld := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	if !byPath["/doc.txt"].ModTime.Equal(wantOld) {
		t.Fatalf("old-row ModTime = %v, want %v", byPath["/doc.txt"].ModTime, wantOld)
	}
}
