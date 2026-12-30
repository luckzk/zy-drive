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
	case domain.ProviderDrive, domain.ProviderOneDrive, domain.ProviderSharePoint:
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

// storedRefRow is one favorites/recents row to validate.
type storedRefRow struct {
	mountID, ref, storedPath, storedName string
	storedIsDir                          bool
}

// storedRefResult is the validated display values for one row.
type storedRefResult struct {
	path, name string
	isDir      bool
	valid      bool
}

// validateStoredRefs checks stored (ref, path) rows against
// their live providers and reports the current display values.
// Only a provable absence (storage.IsNotFound on every lookup
// tried, or absence from a successfully listed parent folder)
// yields valid=false; any other failure keeps the stored
// values with valid=true — a blip must never offer to delete
// a good row.
//
// Rows are grouped by mount (v0.72.5). ID-based mounts
// (Google Drive / OneDrive) keep the per-row StatByID single
// request, and cheap-Stat mounts (Dropbox / S3 / MEGA /
// local: one metadata request, no folder listing) keep the
// per-row Stat — listing a huge parent folder there would
// cost more than the Stats it replaces. Expensive-Stat
// mounts (天翼云盘, where one Stat re-lists the whole parent
// folder; Drime / Box / pCloud cold resolution; vaults on
// top of any of those) group rows by parent folder and List
// each parent once, validating every row in it from that
// one listing: O(parents) listings instead of
// O(rows x folder size). pCloud id refs ("f123") resolve
// directly without a folder walk, so those rows keep the
// per-row Stat (and a rename still re-resolves).
func (a *App) validateStoredRefs(ctx context.Context, rows []storedRefRow) []storedRefResult {
	out := make([]storedRefResult, len(rows))
	byMount := map[string][]int{}
	var mounts []string
	for i, r := range rows {
		out[i] = storedRefResult{path: r.storedPath, name: r.storedName, isDir: r.storedIsDir, valid: true}
		if _, seen := byMount[r.mountID]; !seen {
			mounts = append(mounts, r.mountID)
		}
		byMount[r.mountID] = append(byMount[r.mountID], i)
	}
	for _, mountID := range mounts {
		idxs := byMount[mountID]
		p, err := a.ProviderFor(mountID)
		if err != nil {
			continue // unloaded mount: rows stay unvalidated
		}
		if s, ok := p.(storage.IDStatter); ok {
			for _, i := range idxs {
				out[i] = validateOneByID(ctx, p, s, rows[i])
			}
			continue
		}
		switch providerKindOf(a, mountID) {
		case domain.ProviderCloud189, domain.ProviderDrime, domain.ProviderBox,
			domain.ProviderPCloud, domain.ProviderKind("vault"):
			a.validateGroupedByParent(ctx, p, providerKindOf(a, mountID), rows, idxs, out)
		default:
			for _, i := range idxs {
				out[i] = validateOneByStat(ctx, p, rows[i])
			}
		}
	}
	return out
}

// validateOneByID is the ID-based lookup (Drive / OneDrive):
// the stored ref is the server ID, so a rename re-resolves
// instead of invalidating. A provably-gone ID falls back to
// one Stat on the stored path (rows predating the ID scheme
// store a path as ref) before declaring the row invalid.
func validateOneByID(ctx context.Context, p storage.Provider, s storage.IDStatter, r storedRefRow) storedRefResult {
	keep := storedRefResult{path: r.storedPath, name: r.storedName, isDir: r.storedIsDir, valid: true}
	if n, err := s.StatByID(ctx, r.ref); err == nil {
		return storedRefResult{path: n.Path, name: n.Name, isDir: n.IsDir, valid: true}
	} else if !storage.IsNotFound(err) {
		return keep
	}
	if r.storedPath != "" && r.storedPath != r.ref {
		if n, err := p.Stat(ctx, r.storedPath); err == nil {
			return storedRefResult{path: n.Path, name: n.Name, isDir: n.IsDir, valid: true}
		} else if !storage.IsNotFound(err) {
			return keep
		}
	}
	keep.valid = false
	return keep
}

// validateOneByStat is the per-row path lookup: the stored
// ref itself (a path, or pCloud's "f123" id ref), then the
// stored path as a fallback for rows whose ref went stale.
func validateOneByStat(ctx context.Context, p storage.Provider, r storedRefRow) storedRefResult {
	keep := storedRefResult{path: r.storedPath, name: r.storedName, isDir: r.storedIsDir, valid: true}
	if n, err := p.Stat(ctx, r.ref); err == nil {
		return storedRefResult{path: n.Path, name: n.Name, isDir: n.IsDir, valid: true}
	} else if !storage.IsNotFound(err) {
		return keep
	}
	if r.storedPath != "" && r.storedPath != r.ref {
		if n, err := p.Stat(ctx, r.storedPath); err == nil {
			return storedRefResult{path: n.Path, name: n.Name, isDir: n.IsDir, valid: true}
		} else if !storage.IsNotFound(err) {
			return keep
		}
	}
	keep.valid = false
	return keep
}

// validateGroupedByParent validates one mount's rows with one
// List per parent folder (see validateStoredRefs). Each row
// tries its ref first, then its stored path, exactly like
// validateOneByStat; a lookup is provably absent when the
// parent listing succeeds without the name, or the parent
// itself is provably gone. Any other listing failure is
// inconclusive and keeps the row valid.
func (a *App) validateGroupedByParent(ctx context.Context, p storage.Provider, kind domain.ProviderKind, rows []storedRefRow, idxs []int, out []storedRefResult) {
	// lookups[i] is the ordered candidate paths for row i;
	// rows with none (root, pCloud id ref) validate per-row.
	lookups := map[int][]string{}
	var pending []int
	for _, i := range idxs {
		r := rows[i]
		if kind == domain.ProviderPCloud && isPCloudIDRef(r.ref) {
			out[i] = validateOneByStat(ctx, p, r)
			continue
		}
		var paths []string
		for _, cand := range []string{r.ref, r.storedPath} {
			cand = strings.Trim(cand, "/")
			if cand == "" {
				continue
			}
			dup := false
			for _, seen := range paths {
				if seen == cand {
					dup = true
				}
			}
			if !dup {
				paths = append(paths, cand)
			}
		}
		if len(paths) == 0 {
			out[i] = validateOneByStat(ctx, p, r)
			continue
		}
		lookups[i] = paths
		pending = append(pending, i)
	}
	// One pass per candidate position: pass 0 tries every
	// row's ref grouped by parent; rows provably absent
	// there retry their stored path in pass 1, grouped the
	// same way. A parent listed in an earlier pass is not
	// listed again.
	type listing struct {
		byName map[string][]domain.Node
		gone   bool // parent provably absent
		failed bool // inconclusive failure
	}
	listings := map[string]*listing{}
	listParent := func(parent string) *listing {
		if l, ok := listings[parent]; ok {
			return l
		}
		l := &listing{byName: map[string][]domain.Node{}}
		nodes, err := p.List(ctx, parent)
		switch {
		case err == nil:
			for _, n := range nodes {
				l.byName[n.Name] = append(l.byName[n.Name], n)
			}
		case storage.IsNotFound(err):
			l.gone = true
		default:
			l.failed = true
		}
		listings[parent] = l
		return l
	}
	for pass := 0; pass < 2 && len(pending) > 0; pass++ {
		var retry []int
		for _, i := range pending {
			paths := lookups[i]
			if pass >= len(paths) {
				// Every lookup provably absent.
				out[i].valid = false
				continue
			}
			parent, name := splitParentPath(paths[pass])
			l := listParent(parent)
			switch {
			case l.failed:
				// Inconclusive: keep stored values, valid.
			case l.gone:
				retry = append(retry, i)
			default:
				cands := l.byName[name]
				if len(cands) == 0 {
					retry = append(retry, i)
					continue
				}
				n := cands[0]
				for _, c := range cands {
					if c.IsDir == rows[i].storedIsDir {
						n = c
						break
					}
				}
				out[i] = storedRefResult{path: n.Path, name: n.Name, isDir: n.IsDir, valid: true}
			}
		}
		pending = retry
	}
	// Rows still pending after the last pass had every lookup
	// provably absent.
	for _, i := range pending {
		out[i].valid = false
	}
}

// splitParentPath splits a trimmed logical path into parent
// folder ("" for root) and base name.
func splitParentPath(p string) (parent, name string) {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i], p[i+1:]
	}
	return "", p
}

// isPCloudIDRef reports whether ref is pCloud's "f123"/"d456"
// id form, which resolves directly without a folder walk.
func isPCloudIDRef(ref string) bool {
	if len(ref) < 2 || (ref[0] != 'f' && ref[0] != 'd') {
		return false
	}
	for _, c := range ref[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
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
	// Locked vault rows are placeholders and never validated
	// (v0.71.0); the rest validate in one grouped batch.
	toValidate := make([]storedRefRow, 0, len(rows))
	validateIdx := make([]int, 0, len(rows))
	for i, r := range rows {
		if isVault, locked, _ := a.vaultLockedState(r.MountID); isVault && locked {
			continue
		}
		toValidate = append(toValidate, storedRefRow{
			mountID: r.MountID, ref: r.Ref, storedPath: r.Path,
			storedName: r.Name, storedIsDir: r.IsDir,
		})
		validateIdx = append(validateIdx, i)
	}
	results := a.validateStoredRefs(ctx, toValidate)
	byRow := make(map[int]storedRefResult, len(results))
	for j, i := range validateIdx {
		byRow[i] = results[j]
	}
	out := make([]FavoriteItem, 0, len(rows))
	for i, r := range rows {
		if isVault, locked, vaultName := a.vaultLockedState(r.MountID); isVault && locked {
			out = append(out, FavoriteItem{
				MountID: r.MountID, Ref: vaultLocalCodec{a: a}.Token(r.MountID, r.Ref),
				Name: "保险库文件", IsDir: r.IsDir,
				AddedAt: r.AddedAt.Format(time.RFC3339), Valid: true,
				Locked: true, VaultName: vaultName,
			})
			continue
		}
		res := byRow[i]
		out = append(out, FavoriteItem{
			MountID: r.MountID,
			Ref:     r.Ref,
			Path:    res.path,
			Name:    res.name,
			IsDir:   res.isDir,
			AddedAt: r.AddedAt.Format(time.RFC3339),
			Valid:   res.valid,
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
