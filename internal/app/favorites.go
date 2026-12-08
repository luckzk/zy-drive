// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// favorites.go — local favorites (v0.32.0): star / unstar / list
// / cleanup. Favorites are a desktop-only feature, never synced:
// the rows live in the local SQLite `favorites` table (migration
// v54), one per starred file, keyed by (mount_id, ref) so two
// accounts on the same provider never share a star.
//
// The ref the UI passes in is the display path — the same ref
// every other bind takes (DeleteNodes, ShareLink, ...). The
// stored key is derived from it (storedRefFor): the server item
// ID on Google Drive / OneDrive (StableID) and the "f123"/"d456"
// id ref on pCloud, so a rename keeps the row valid; the path
// itself everywhere else, where a rename does break the row (the
// spec's path-type list: Dropbox / S3 / Drime / local). The
// display path at star time is stored alongside, so the list can
// still show the row when the provider cannot be reached.

// FavoriteItem is one starred file for the favorites page.
// Valid says the file is still there: false means the live
// Stat proved it gone ("原文件已不在"), and the row is offered
// for cleanup. Valid stays true on any inconclusive check (the
// mount is unloaded, the network blipped) — a blip must never
// offer to delete a good star.
type FavoriteItem struct {
	MountID string `json:"mountId"`
	Ref     string `json:"ref"`
	Path    string `json:"path"`
	Name    string `json:"name"`
	IsDir   bool   `json:"isDir"`
	AddedAt string `json:"addedAt,omitempty"` // RFC3339
	Valid   bool   `json:"valid"`
	// Locked marks a vault row shown as placeholder while the
	// vault is locked (v0.71.0): Name is "保险库文件", Path is
	// empty, Ref is the opaque lookup token (removal still
	// works). VaultName names the vault to unlock.
	Locked    bool   `json:"locked,omitempty"`
	VaultName string `json:"vaultName,omitempty"`
}

// storedRefFor derives the favorites/recents row key for a UI
// path ref: Stat the path, then take the rename-proof identity
// where the driver has one. A Stat failure is returned: starring
// a file the backend cannot read would store a row that can
// never validate.
func (a *App) storedRefFor(ctx context.Context, mountID, pathRef string) (string, domain.Node, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return "", domain.Node{}, err
	}
	n, err := p.Stat(ctx, pathRef)
	if err != nil {
		log.Printf("favorites: stat mount=%s ref=%s: %v", mountID, logRef(mountID, pathRef), err)
		return "", domain.Node{}, fmt.Errorf("app: %s", humanCloudError("查看文件", providerKindOf(a, mountID), err))
	}
	switch providerKindOf(a, mountID) {
	case domain.ProviderDrive, domain.ProviderOneDrive:
		// StableID is the server item ID (Drive file ID,
		// OneDrive item ID); StatByID re-resolves the current
		// path from it after a rename.
		if n.StableID != "" {
			return n.StableID, n, nil
		}
	case domain.ProviderPCloud:
		// The "f123"/"d456" id ref (see pcloud.resolve):
		// StableID is the bare numeric id, so the prefix is
		// rebuilt from IsDir.
		if n.StableID != "" {
			if n.IsDir {
				return "d" + n.StableID, n, nil
			}
			return "f" + n.StableID, n, nil
		}
	}
	return pathRef, n, nil
}

// validateStoredRef checks one stored (ref, path) pair against
// the live provider and reports the current display values.
// Only a provable absence (storage.IsNotFound on every lookup
// tried) yields valid=false; any other failure keeps the stored
// values with valid=true.
func (a *App) validateStoredRef(ctx context.Context, mountID, ref, storedPath, storedName string, storedIsDir bool) (path, name string, isDir, valid bool) {
	keep := func() (string, string, bool, bool) {
		return storedPath, storedName, storedIsDir, true
	}
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return keep()
	}
	// ID-based lookup first where the driver has one (Drive /
	// OneDrive): the stored ref is the server ID, so a rename
	// re-resolves instead of invalidating.
	if s, ok := p.(storage.IDStatter); ok {
		if n, err := s.StatByID(ctx, ref); err == nil {
			return n.Path, n.Name, n.IsDir, true
		} else if !storage.IsNotFound(err) {
			return keep()
		}
		// The ID is provably gone — but the row may predate the
		// ID scheme (its ref is a path): one fallback Stat on
		// the stored path before declaring it invalid.
		if storedPath != "" && storedPath != ref {
			if n, err := p.Stat(ctx, storedPath); err == nil {
				return n.Path, n.Name, n.IsDir, true
			} else if !storage.IsNotFound(err) {
				return keep()
			}
		}
		return storedPath, storedName, storedIsDir, false
	}
	// Everywhere else the stored ref is itself Stat'able
	// (a path, or pCloud's "f123" id ref): try it, then the
	// stored path as a fallback for rows whose ref went stale.
	if n, err := p.Stat(ctx, ref); err == nil {
		return n.Path, n.Name, n.IsDir, true
	} else if !storage.IsNotFound(err) {
		return keep()
	}
	if storedPath != "" && storedPath != ref {
		if n, err := p.Stat(ctx, storedPath); err == nil {
			return n.Path, n.Name, n.IsDir, true
		} else if !storage.IsNotFound(err) {
			return keep()
		}
	}
	return storedPath, storedName, storedIsDir, false
}

// Favorite stars one file or folder (v0.32.0). ref is the display
// path, like every other bind. Re-starring only refreshes the
// display values, never duplicates the row.
func (a *App) Favorite(ctx context.Context, mountID, ref string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库不可用")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("app: 请先选要收藏的文件")
	}
	storedRef, n, err := a.storedRefFor(ctx, mountID, ref)
	if err != nil {
		return err
	}
	path := n.Path
	if path == "" {
		path = ref
	}
	if err := a.DB.AddFavorite(mountID, storedRef, path, n.Name, n.IsDir); err != nil {
		log.Printf("favorites: add mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: 收藏失败，请重试")
	}
	return nil
}

// Unfavorite removes one star. The match is on ref OR path (see
// cache.RemoveFavorite), so un-starring still works when the
// file is already gone and its ID cannot be re-derived.
func (a *App) Unfavorite(mountID, ref string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库不可用")
	}
	if err := a.DB.RemoveFavorite(mountID, strings.TrimSpace(ref)); err != nil {
		log.Printf("favorites: remove mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: 取消收藏失败，请重试")
	}
	return nil
}

// IsFavorite reports whether a file is starred (for the row
// star / Inspector toggle state). ref is the display path.
func (a *App) IsFavorite(mountID, ref string) (bool, error) {
	if a.DB == nil {
		return false, fmt.Errorf("app: 本地数据库不可用")
	}
	return a.DB.IsFavorite(mountID, strings.TrimSpace(ref))
}

// ListFavorites returns every starred file, newest first, each
// Stat-validated against its live provider (see FavoriteItem).
// A mount that is not loaded contributes its rows unvalidated
// (Valid=true, stored values) instead of failing the whole list.
func (a *App) ListFavorites(ctx context.Context) ([]FavoriteItem, error) {
	if a.DB == nil {
		return nil, fmt.Errorf("app: 本地数据库不可用")
	}
	rows, err := a.DB.ListFavorites()
	if err != nil {
		return nil, fmt.Errorf("app: 列出收藏失败，请重试")
	}
	out := make([]FavoriteItem, 0, len(rows))
	for _, r := range rows {
		if isVault, locked, vaultName := a.vaultLockedState(r.MountID); isVault && locked {
			out = append(out, FavoriteItem{
				MountID: r.MountID, Ref: vaultLocalCodec{a: a}.Token(r.MountID, r.Ref),
				Name: "保险库文件", IsDir: r.IsDir,
				AddedAt: r.AddedAt.Format(time.RFC3339), Valid: true,
				Locked: true, VaultName: vaultName,
			})
			continue
		}
		path, name, isDir, valid := a.validateStoredRef(ctx, r.MountID, r.Ref, r.Path, r.Name, r.IsDir)
		out = append(out, FavoriteItem{
			MountID: r.MountID,
			Ref:     r.Ref,
			Path:    path,
			Name:    name,
			IsDir:   isDir,
			AddedAt: r.AddedAt.Format(time.RFC3339),
			Valid:   valid,
		})
	}
	return out, nil
}

// CleanupInvalidFavorites deletes every starred row whose file
// is provably gone (ListFavorites marks them Valid=false) and
// returns how many were removed.
func (a *App) CleanupInvalidFavorites(ctx context.Context) (int, error) {
	if a.DB == nil {
		return 0, fmt.Errorf("app: 本地数据库不可用")
	}
	items, err := a.ListFavorites(ctx)
	if err != nil {
		return 0, err
	}
	invalid := make([]cache.Favorite, 0)
	for _, it := range items {
		if !it.Valid {
			invalid = append(invalid, cache.Favorite{MountID: it.MountID, Ref: it.Ref})
		}
	}
	return a.DB.DeleteFavorites(invalid)
}
