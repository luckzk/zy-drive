// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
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
