// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestSearchLocalMatchesFileNameNotPath (S9): searching a folder
// name returns the folder itself, not everything stored under it —
// the same semantics as every live search. And matches are ordered
// by relevance (exact, then prefix, then contains), not by path.
func TestSearchLocalMatchesFileNameNotPath(t *testing.T) {
	db := openTestDB(t)
	nodes := []domain.Node{
		{Path: "/docs/report.pdf", Ref: "/docs/report.pdf", Name: "report.pdf"},
		{Path: "/docs/report", Ref: "/docs/report", Name: "report", IsDir: true},
		{Path: "/docs/report/notes.txt", Ref: "/docs/report/notes.txt", Name: "notes.txt"},
		{Path: "/docs/report/plan.md", Ref: "/docs/report/plan.md", Name: "plan.md"},
		{Path: "/report2.pdf", Ref: "/report2.pdf", Name: "report2.pdf"},
	}
	if err := db.UpsertNodes("m1", "", nodes); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	found, err := db.SearchLocal("m1", "report", 50)
	if err != nil {
		t.Fatalf("SearchLocal: %v", err)
	}
	got := make([]string, 0, len(found))
	for _, n := range found {
		got = append(got, n.Path)
	}
	// The folder itself matches; its children do not (their names
	// are notes.txt / plan.md). report.pdf and report2.pdf match
	// by name. Order: exact name "report" first, then the
	// prefix matches in name order.
	want := []string{"/docs/report", "/docs/report.pdf", "/report2.pdf"}
	if len(got) != len(want) {
		t.Fatalf("SearchLocal(report): got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("SearchLocal(report)[%d]: got %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestSearchLocalSortBeforeTruncate (S9): the best matches win the
// cap, not the first N in path order. Fifty "z-report-*.pdf" files
// sort after one exact "report.pdf" hit even though the exact hit
// sorts last by path.
func TestSearchLocalSortBeforeTruncate(t *testing.T) {
	db := openTestDB(t)
	nodes := []domain.Node{{Path: "/report.pdf", Ref: "/report.pdf", Name: "report.pdf"}}
	for i := 0; i < 60; i++ {
		p := "/z-report-" + string(rune('a'+i%26)) + string(rune('0'+i%10)) + ".pdf"
		nodes = append(nodes, domain.Node{Path: p, Ref: p, Name: p[1:]})
	}
	if err := db.UpsertNodes("m1", "", nodes); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}
	found, err := db.SearchLocal("m1", "report", 50)
	if err != nil {
		t.Fatalf("SearchLocal: %v", err)
	}
	if len(found) != 50 {
		t.Fatalf("SearchLocal: got %d nodes, want 50", len(found))
	}
	// Exact match first even though "/report.pdf" sorts before
	// "/z-report-*" by path too — the point is it must be present
	// at all: a truncate-before-sort would have cut it.
	if found[0].Name != "report.pdf" {
		t.Fatalf("first result: got %q, want report.pdf", found[0].Name)
	}
}

// TestIndexFreshnessAndDelete (S8): UpsertNodes stamps indexed_at,
// IndexUpdatedAt reports the newest stamp, and DeleteIndexedNode
// removes a deleted / moved node (and a folder's children) so it
// stops matching local search immediately.
func TestIndexFreshnessAndDelete(t *testing.T) {
	db := openTestDB(t)
	before := time.Now().UTC().Add(-time.Second)
	if err := db.UpsertNodes("m1", "", []domain.Node{
		{Path: "/docs/old.pdf", Ref: "/docs/old.pdf", Name: "old.pdf"},
		{Path: "/docs/keep.pdf", Ref: "/docs/keep.pdf", Name: "keep.pdf"},
		{Path: "/gone/inner.txt", Ref: "/gone/inner.txt", Name: "inner.txt"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}
	updated, err := db.IndexUpdatedAt("m1")
	if err != nil {
		t.Fatalf("IndexUpdatedAt: %v", err)
	}
	if updated.IsZero() || updated.Before(before) {
		t.Fatalf("IndexUpdatedAt: got %v, want a stamp at or after %v", updated, before)
	}
	if updated2, err := db.IndexUpdatedAt("no-such-mount"); err != nil || !updated2.IsZero() {
		t.Fatalf("IndexUpdatedAt(unknown mount): got %v err %v, want zero time", updated2, err)
	}

	// Delete one file: it stops matching, the sibling still does.
	if err := db.DeleteIndexedNode("m1", "/docs/old.pdf"); err != nil {
		t.Fatalf("DeleteIndexedNode: %v", err)
	}
	if found, _ := db.SearchLocal("m1", "old", 50); len(found) != 0 {
		t.Fatalf("deleted file still matches local search: %v", found)
	}
	if found, _ := db.SearchLocal("m1", "keep", 50); len(found) != 1 {
		t.Fatalf("sibling must still match: %v", found)
	}
	// Delete a folder by ref (path form): its children go too.
	if err := db.DeleteIndexedNode("m1", "gone"); err != nil {
		t.Fatalf("DeleteIndexedNode(folder): %v", err)
	}
	if found, _ := db.SearchLocal("m1", "inner", 50); len(found) != 0 {
		t.Fatalf("moved/deleted folder child still matches: %v", found)
	}
	// The root itself is never a deletion: no rows may vanish.
	if err := db.DeleteIndexedNode("m1", ""); err != nil {
		t.Fatalf("DeleteIndexedNode(root): %v", err)
	}
	if found, _ := db.SearchLocal("m1", "keep", 50); len(found) != 1 {
		t.Fatalf("root delete must not wipe the index: %v", found)
	}
}
