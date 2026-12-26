// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// galleryDeltaStub is a Drive-shaped provider: ID refs, stable
// IDs, and a scripted change feed keyed by cursor. List calls
// are counted through the embedded stub so tests can prove a
// delta rescan did not re-list the tree.
type galleryDeltaStub struct {
	galleryStubProvider
	byCursor   map[string]fakeDeltaAnswer
	deltaCalls []string
}

func (p *galleryDeltaStub) Caps() domain.Caps {
	return domain.Caps{SupportsDelta: true}
}

func (p *galleryDeltaStub) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	p.deltaCalls = append(p.deltaCalls, cursor)
	if ans, ok := p.byCursor[cursor]; ok {
		return ans.changes, ans.newCursor, ans.err
	}
	if cursor == "" {
		return nil, "cursor-fresh", nil
	}
	return nil, cursor, nil
}

func galleryDeltaMount(t *testing.T, a *App, id string, p storage.Provider) {
	t.Helper()
	now := time.Now().UTC()
	m := &domain.Mount{
		ID: id, DisplayName: "stub盘", Provider: domain.ProviderDrive,
		AccountID: secretIDFor(id), Status: domain.MountOK,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatalf("SaveMount: %v", err)
	}
	a.setHandle(id, MountHandle{Mount: m, Provider: p})
}

func galleryItemPaths(t *testing.T, a *App, srcID string) []string {
	t.Helper()
	items, err := a.DB.ListGalleryItemsBySource(srcID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		out = append(out, it.Path)
	}
	sort.Strings(out)
	return out
}

// TestGalleryDeltaScan: first scan is a full scan that binds
// a cursor; the rescan replays only the feed (add / rename /
// delete / move-out / folder rename / arrived folder /
// outside-source noise) without re-listing the tree; a
// no-change rescan lists nothing at all.
func TestGalleryDeltaScan(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	file := func(ref, path, name string) domain.Node {
		return domain.Node{Ref: ref, StableID: ref, Path: path, Name: name, Size: 10, ModTime: mt}
	}
	p := &galleryDeltaStub{
		galleryStubProvider: galleryStubProvider{listings: map[string][]domain.Node{
			"dir-photos": {
				file("f1", "/photos/a.jpg", "a.jpg"),
				file("f4", "/photos/d.jpg", "d.jpg"),
				{Ref: "d1", StableID: "d1", Path: "/photos/sub", Name: "sub", IsDir: true, Size: -1, ModTime: mt},
			},
			"d1": {file("f5", "/photos/sub/e.jpg", "e.jpg")},
			"d9": {file("f6", "/photos/newdir/g.jpg", "g.jpg")},
		}},
		byCursor: map[string]fakeDeltaAnswer{
			"": {newCursor: "c1"},
			"c1": {newCursor: "c2", changes: []domain.Node{
				file("f3", "/photos/c.jpg", "c.jpg"),    // added
				file("f1", "/photos/a2.jpg", "a2.jpg"),  // renamed
				file("f4", "/elsewhere/d.jpg", "d.jpg"), // moved out
				file("f9", "/other/x.jpg", "x.jpg"),     // outside, ignore
				{Ref: "d1", StableID: "d1", Path: "/photos/sub2", Name: "sub2", IsDir: true, Size: -1, ModTime: mt},     // folder renamed
				{Ref: "d9", StableID: "d9", Path: "/photos/newdir", Name: "newdir", IsDir: true, Size: -1, ModTime: mt}, // arrived folder
			}},
			"c2": {newCursor: "c2"},
		},
	}
	a := newTestApp(t)
	galleryDeltaMount(t, a, "mnt-drive", p)
	sources, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: "mnt-drive", Ref: "dir-photos", Path: "/photos"},
	})
	if err != nil {
		t.Fatalf("AddGallerySources: %v", err)
	}
	srcID := sources[0].ID
	waitGalleryScanIdle(t, a, srcID)
	waitGalleryCount(t, a, srcID, 3)
	row, err := a.DB.GallerySourceByID(srcID)
	if err != nil {
		t.Fatal(err)
	}
	if row.DeltaCursor != "c1" || row.LastScanMode != "full" || row.LastFullScanAt.IsZero() {
		t.Fatalf("after full scan cursor=%q mode=%q lastFull=%v", row.DeltaCursor, row.LastScanMode, row.LastFullScanAt)
	}
	listsAfterFull := p.lists

	galleryRescan(t, a, srcID)
	want := []string{"/photos/a2.jpg", "/photos/c.jpg", "/photos/newdir/g.jpg", "/photos/sub2/e.jpg"}
	if got := galleryItemPaths(t, a, srcID); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after delta paths = %v, want %v", got, want)
	}
	// Only the arrived folder was listed, not the tree.
	if p.lists != listsAfterFull+1 {
		t.Fatalf("delta rescan listed %d folders, want 1 (arrived subtree)", p.lists-listsAfterFull)
	}
	row, _ = a.DB.GallerySourceByID(srcID)
	if row.DeltaCursor != "c2" || row.LastScanMode != "delta" {
		t.Fatalf("after delta cursor=%q mode=%q", row.DeltaCursor, row.LastScanMode)
	}
	if view, _ := a.ListGallerySources(); len(view) != 1 || view[0].LastScanMode != "delta" {
		t.Fatalf("source view mode = %+v", view)
	}

	// No-change rescan: feed only, zero listings.
	lists := p.lists
	galleryRescan(t, a, srcID)
	if p.lists != lists {
		t.Fatalf("no-change delta listed %d folders, want 0", p.lists-lists)
	}
	if got := galleryItemPaths(t, a, srcID); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after no-change delta paths = %v", got)
	}
}

// TestGalleryDeltaFallbacks: a dead cursor and a stale
// last-full-scan both fall back to the fingerprint full scan
// (index rebuilt, cursor recaptured, mode full) instead of
// silently keeping a stale index.
func TestGalleryDeltaFallbacks(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	file := func(ref, path, name string) domain.Node {
		return domain.Node{Ref: ref, StableID: ref, Path: path, Name: name, Size: 10, ModTime: mt}
	}
	p := &galleryDeltaStub{
		galleryStubProvider: galleryStubProvider{listings: map[string][]domain.Node{
			"dir-photos": {file("f1", "/photos/a.jpg", "a.jpg")},
		}},
		byCursor: map[string]fakeDeltaAnswer{
			"":   {newCursor: "c1"},
			"c1": {err: errorString("410 invalid page token")},
		},
	}
	a := newTestApp(t)
	galleryDeltaMount(t, a, "mnt-drive", p)
	sources, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: "mnt-drive", Ref: "dir-photos", Path: "/photos"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srcID := sources[0].ID
	waitGalleryScanIdle(t, a, srcID)
	waitGalleryCount(t, a, srcID, 1)

	// Cloud gained a photo; the cursor is dead. The rescan
	// must full-scan and pick it up, not keep the stale index.
	p.listings["dir-photos"] = append(p.listings["dir-photos"],
		file("f2", "/photos/b.jpg", "b.jpg"))
	galleryRescan(t, a, srcID)
	waitGalleryCount(t, a, srcID, 2)
	row, _ := a.DB.GallerySourceByID(srcID)
	if row.LastScanMode != "full" || row.DeltaCursor != "c1" {
		t.Fatalf("after dead-cursor fallback mode=%q cursor=%q", row.LastScanMode, row.DeltaCursor)
	}

	// Weekly calibration: last full scan 8 days ago forces a
	// full scan even with a live cursor.
	p.byCursor["c1"] = fakeDeltaAnswer{newCursor: "c2"}
	if _, err := a.DB.SQL.Exec(`UPDATE gallery_sources
		SET last_full_scan_at = ? WHERE id = ?`,
		time.Now().Add(-8*24*time.Hour).UTC().Format(time.RFC3339), srcID); err != nil {
		t.Fatal(err)
	}
	lists := p.lists
	galleryRescan(t, a, srcID)
	if p.lists == lists {
		t.Fatal("calibration rescan did not list (delta path taken?)")
	}
	row, _ = a.DB.GallerySourceByID(srcID)
	if row.LastScanMode != "full" {
		t.Fatalf("after calibration mode=%q, want full", row.LastScanMode)
	}
	if time.Since(row.LastFullScanAt) > time.Minute {
		t.Fatalf("calibration did not restamp last full scan: %v", row.LastFullScanAt)
	}
}

// TestGalleryNoDeltaDriveStaysFull: a drive without a change
// feed keeps the fingerprint scan and never stores a cursor.
func TestGalleryNoDeltaDriveStaysFull(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {{Ref: "a.jpg", Path: "/a.jpg", Name: "a.jpg", Size: 10, ModTime: mt}},
	}}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-s3", domain.ProviderS3, p)
	srcID := galleryAddAndScan(t, a, "mnt-s3")
	galleryRescan(t, a, srcID)
	row, err := a.DB.GallerySourceByID(srcID)
	if err != nil {
		t.Fatal(err)
	}
	if row.DeltaCursor != "" || row.LastScanMode != "full" {
		t.Fatalf("no-delta source cursor=%q mode=%q", row.DeltaCursor, row.LastScanMode)
	}
}
