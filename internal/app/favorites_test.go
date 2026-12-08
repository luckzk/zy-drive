// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// TestFavoritesAndRecentsLocal (v0.32.0): starring, listing with
// Stat validation, rename invalidating a path-based row,
// un-starring a gone file by path, and the recents write points
// (RecordRecent bind + RenameNode backend write). Local mounts
// are path-based, so a rename must invalidate the row — the
// ID-based rename-proof path is covered by the driver StatByID
// tests instead.
func TestFavoritesAndRecentsLocal(t *testing.T) {
	dst := t.TempDir()
	a := newTestApp(t)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地目标", Provider: domain.ProviderLocal, LocalPath: dst,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}
	writeTestFile(t, filepath.Join(dst, "a.txt"), "hello")
	writeTestFile(t, filepath.Join(dst, "b.txt"), "world")

	// Starring a missing file fails honestly.
	if err := a.Favorite(ctx, m.ID, "missing.txt"); err == nil {
		t.Fatalf("Favorite missing: want an error")
	}
	if err := a.Favorite(ctx, m.ID, "a.txt"); err != nil {
		t.Fatalf("Favorite a.txt: %v", err)
	}
	if ok, err := a.IsFavorite(m.ID, "a.txt"); err != nil || !ok {
		t.Fatalf("IsFavorite a.txt: ok=%v err=%v, want true", ok, err)
	}
	favs, err := a.ListFavorites(ctx)
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(favs) != 1 || favs[0].Name != "a.txt" || !favs[0].Valid || favs[0].Path != "/a.txt" {
		t.Fatalf("ListFavorites: got %+v, want one valid a.txt at /a.txt", favs)
	}

	// RecordRecent via the bind (the open/preview path the
	// frontend calls), then rename b.txt: the rename writes a
	// second recent itself and invalidates the b.txt rows.
	if err := a.RecordRecent(ctx, m.ID, "b.txt", "b.txt", "open", 5, false); err != nil {
		t.Fatalf("RecordRecent b.txt: %v", err)
	}
	if err := a.Favorite(ctx, m.ID, "b.txt"); err != nil {
		t.Fatalf("Favorite b.txt: %v", err)
	}
	if _, err := a.RenameNode(ctx, m.ID, "b.txt", "c.txt"); err != nil {
		t.Fatalf("RenameNode b.txt: %v", err)
	}
	favs, err = a.ListFavorites(ctx)
	if err != nil {
		t.Fatalf("ListFavorites after rename: %v", err)
	}
	if len(favs) != 2 {
		t.Fatalf("ListFavorites after rename: got %d, want 2", len(favs))
	}
	for _, f := range favs {
		switch f.Name {
		case "a.txt":
			if !f.Valid {
				t.Fatalf("a.txt favorite must stay valid after an unrelated rename")
			}
		case "b.txt":
			if f.Valid {
				t.Fatalf("b.txt favorite must be invalid after a path-based rename")
			}
		default:
			t.Fatalf("unexpected favorite %+v", f)
		}
	}
	recents, err := a.ListRecents(ctx)
	if err != nil {
		t.Fatalf("ListRecents: %v", err)
	}
	if len(recents) != 2 {
		t.Fatalf("ListRecents: got %d, want 2 (open b.txt + rename c.txt)", len(recents))
	}
	if recents[0].Name != "c.txt" || recents[0].Kind != "rename" || !recents[0].Valid {
		t.Fatalf("ListRecents[0]: got %+v, want valid c.txt (rename)", recents[0])
	}
	if recents[1].Name != "b.txt" || recents[1].Kind != "open" || recents[1].Valid {
		t.Fatalf("ListRecents[1]: got %+v, want invalid b.txt (open)", recents[1])
	}

	// Cleanup removes exactly the invalid rows on both pages.
	if n, err := a.CleanupInvalidFavorites(ctx); err != nil || n != 1 {
		t.Fatalf("CleanupInvalidFavorites: n=%d err=%v, want 1", n, err)
	}
	if n, err := a.CleanupInvalidRecents(ctx); err != nil || n != 1 {
		t.Fatalf("CleanupInvalidRecents: n=%d err=%v, want 1", n, err)
	}
	favs, _ = a.ListFavorites(ctx)
	if len(favs) != 1 || favs[0].Name != "a.txt" {
		t.Fatalf("ListFavorites after cleanup: got %+v, want only a.txt", favs)
	}
	recents, _ = a.ListRecents(ctx)
	if len(recents) != 1 || recents[0].Name != "c.txt" {
		t.Fatalf("ListRecents after cleanup: got %+v, want only c.txt", recents)
	}

	// Un-starring a gone file by its old path still clears the
	// row (ref OR path match): delete a.txt on disk, then
	// Unfavorite("a.txt") must remove the star even though the
	// file cannot be Stat'ed back to an ID.
	if err := os.Remove(filepath.Join(dst, "a.txt")); err != nil {
		t.Fatalf("remove a.txt: %v", err)
	}
	favs, _ = a.ListFavorites(ctx)
	if len(favs) != 1 || favs[0].Valid {
		t.Fatalf("ListFavorites after disk delete: got %+v, want one invalid a.txt", favs)
	}
	if err := a.Unfavorite(m.ID, "a.txt"); err != nil {
		t.Fatalf("Unfavorite gone a.txt: %v", err)
	}
	if ok, _ := a.IsFavorite(m.ID, "a.txt"); ok {
		t.Fatalf("IsFavorite after Unfavorite of a gone file: want false")
	}
}

// TestRemoveRecentSingle (v0.53.0): one row can be removed
// without touching the others; removing a row that is not
// there is a no-op, not an error.
func TestRemoveRecentSingle(t *testing.T) {
	dst := t.TempDir()
	a := newTestApp(t)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地目标", Provider: domain.ProviderLocal, LocalPath: dst,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}
	writeTestFile(t, filepath.Join(dst, "a.txt"), "hello")
	writeTestFile(t, filepath.Join(dst, "b.txt"), "world")
	if err := a.RecordRecent(ctx, m.ID, "a.txt", "a.txt", "open", 5, false); err != nil {
		t.Fatalf("RecordRecent a.txt: %v", err)
	}
	if err := a.RecordRecent(ctx, m.ID, "b.txt", "b.txt", "open", 5, false); err != nil {
		t.Fatalf("RecordRecent b.txt: %v", err)
	}
	recents, err := a.ListRecents(ctx)
	if err != nil || len(recents) != 2 {
		t.Fatalf("ListRecents before remove: %d items err=%v, want 2", len(recents), err)
	}
	if err := a.RemoveRecent(ctx, m.ID, recents[0].Ref); err != nil {
		t.Fatalf("RemoveRecent: %v", err)
	}
	recents, err = a.ListRecents(ctx)
	if err != nil || len(recents) != 1 {
		t.Fatalf("ListRecents after remove: %d items err=%v, want 1", len(recents), err)
	}
	// Removing the same row again, and a row that never
	// existed, must not error.
	if err := a.RemoveRecent(ctx, m.ID, "a.txt"); err != nil {
		t.Fatalf("RemoveRecent of a missing row: %v", err)
	}
}

// groupedCountingProvider records List/Stat calls per ref; List
// answers from a fixed folder map, Stat always errors (the
// grouped path must never call it).
type groupedCountingProvider struct {
	folders   map[string][]domain.Node
	listCalls map[string]int
	statCalls int
}

func (p *groupedCountingProvider) List(_ context.Context, ref string) ([]domain.Node, error) {
	p.listCalls[ref]++
	nodes, ok := p.folders[ref]
	if !ok {
		return nil, fmt.Errorf("fake: no such folder %q: %w", ref, storage.ErrNotFound)
	}
	return nodes, nil
}
func (p *groupedCountingProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	p.statCalls++
	return domain.Node{}, fmt.Errorf("fake: Stat must not be called for %q", ref)
}
func (p *groupedCountingProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("fake: no download")
}
func (p *groupedCountingProvider) Upload(context.Context, string, io.Reader, int64) (domain.Node, error) {
	return domain.Node{}, fmt.Errorf("fake: no upload")
}
func (p *groupedCountingProvider) Mkdir(context.Context, string) error { return nil }
func (p *groupedCountingProvider) Rename(context.Context, string, string) error {
	return nil
}
func (p *groupedCountingProvider) Delete(context.Context, string) error { return nil }
func (p *groupedCountingProvider) Caps() domain.Caps                    { return domain.Caps{} }

// TestFavoritesRecentsGroupedValidation is the v0.72.5
// regression: on an expensive-Stat mount (cloud189), many
// favorite/recent rows in one folder validate with a single
// List of that parent and zero per-row Stat; a vanished row
// still comes back invalid, a row in a vanished folder too,
// and an inconclusive listing failure keeps rows valid.
func TestFavoritesRecentsGroupedValidation(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	prov := &groupedCountingProvider{
		folders: map[string][]domain.Node{
			"music": {
				{Ref: "music/a.mp3", Path: "/music/a.mp3", Name: "a.mp3"},
				{Ref: "music/b.mp3", Path: "/music/b.mp3", Name: "b.mp3"},
				{Ref: "music/c.mp3", Path: "/music/c.mp3", Name: "c.mp3"},
			},
		},
		listCalls: map[string]int{},
	}
	a.mounts["m189"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m189", DisplayName: "天翼云盘", Provider: domain.ProviderCloud189,
			Status: domain.MountOK,
		},
		Provider: prov,
	}
	// Three favorites in music/ (one vanished) + one in a
	// vanished folder; two recents in music/.
	for _, f := range []struct{ ref, path, name string }{
		{"music/a.mp3", "/music/a.mp3", "a.mp3"},
		{"music/b.mp3", "/music/b.mp3", "b.mp3"},
		{"music/gone.mp3", "/music/gone.mp3", "gone.mp3"},
		{"old/x.mp3", "/old/x.mp3", "x.mp3"},
	} {
		if err := a.DB.AddFavorite("m189", f.ref, f.path, f.name, false); err != nil {
			t.Fatalf("AddFavorite %s: %v", f.ref, err)
		}
	}
	for _, name := range []string{"a.mp3", "c.mp3"} {
		if err := a.DB.RecordRecent("m189", "music/"+name, name, "open", 100, false); err != nil {
			t.Fatalf("RecordRecent %s: %v", name, err)
		}
	}
	favs, err := a.ListFavorites(ctx)
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(favs) != 4 {
		t.Fatalf("ListFavorites = %d rows, want 4", len(favs))
	}
	validByName := map[string]bool{}
	for _, f := range favs {
		validByName[f.Name] = f.Valid
	}
	if !validByName["a.mp3"] || !validByName["b.mp3"] || validByName["gone.mp3"] || validByName["x.mp3"] {
		t.Fatalf("favorite validity = %v, want a/b valid, gone/x invalid", validByName)
	}
	recs, err := a.ListRecents(ctx)
	if err != nil {
		t.Fatalf("ListRecents: %v", err)
	}
	if len(recs) != 2 || !recs[0].Valid || !recs[1].Valid {
		t.Fatalf("ListRecents = %+v, want 2 valid", recs)
	}
	if prov.statCalls != 0 {
		t.Fatalf("Stat calls = %d, want 0 (grouped validation)", prov.statCalls)
	}
	// music/ listed once for favorites and once for recents;
	// the vanished folder listed once. Never per row.
	if prov.listCalls["music"] != 2 || prov.listCalls["old"] != 1 || len(prov.listCalls) != 2 {
		t.Fatalf("List calls = %v, want music x2 (fav+recent) + old x1", prov.listCalls)
	}
}
