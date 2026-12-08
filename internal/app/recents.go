// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

// recents.go — local "recently used" files (v0.32.0). The rows
// live in the local SQLite `recents` table (migration v55),
// one per file the user personally touched, newest first (50
// rows). Only these actions write here — open, preview, upload,
// download, rename. Sync runs never write: the list is "what
// you did", not "what the machine did". Same desktop-only
// discipline as favorites: never synced, keyed by (mount_id,
// ref) with the same stable-identity derivation (see
// storedRefFor in favorites.go), validated the same way on list.

// RecentItem is one recently-touched file for the recents page.
// Valid says the file is still there (see FavoriteItem);
// Path is the current display path, re-resolved from the
// stored identity, so a rename on an ID-based mount shows the
// new location instead of invalidating the row.
type RecentItem struct {
	MountID      string `json:"mountId"`
	Ref          string `json:"ref"`
	Path         string `json:"path,omitempty"`
	Name         string `json:"name"`
	Kind         string `json:"kind"` // open / preview / upload / download / rename
	Size         int64  `json:"size"`
	IsDir        bool   `json:"isDir"`
	LastOpenedAt string `json:"lastOpenedAt,omitempty"` // RFC3339
	Valid        bool   `json:"valid"`
	// Locked: vault placeholder while locked (see FavoriteItem).
	Locked    bool   `json:"locked,omitempty"`
	VaultName string `json:"vaultName,omitempty"`
}

// RecordRecent records one user touch (v0.32.0). ref is the
// display path, like every other bind; kind is one of "open" /
// "preview" / "upload" / "download" / "rename" (anything else
// is stored as-is — the list only displays it). The frontend
// calls this for open / preview; upload / download / rename
// are recorded by the backend itself (see recordRecentForPath).
// A repeat touch upserts the row and moves it to the top.
func (a *App) RecordRecent(ctx context.Context, mountID, ref, name, kind string, size int64, isDir bool) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库不可用")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("app: 请先选要记录的文件")
	}
	if kind = strings.TrimSpace(kind); kind == "" {
		kind = string(cache.RecentOpen)
	}
	storedRef, n, err := a.storedRefFor(ctx, mountID, ref)
	if err != nil {
		return err
	}
	if name = strings.TrimSpace(name); name == "" {
		name = n.Name
	}
	if size < 0 {
		size = n.Size
	}
	if err := a.DB.RecordRecent(mountID, storedRef, name, cache.RecentKind(kind), size, isDir || n.IsDir); err != nil {
		log.Printf("recents: record mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: 记录最近文件失败，请重试")
	}
	return nil
}

// recordRecentForPath is the backend-side writer (upload /
// download / rename): derive the stable row key from the UI
// path ref and write the row. Best-effort by design — the user
// action already succeeded, so a failure here only logs and
// never fails the transfer or the rename. It also never writes
// for sync runs: the sync engine never calls this.
func (a *App) recordRecentForPath(ctx context.Context, mountID, pathRef, kind string) {
	if a.DB == nil {
		return
	}
	storedRef, n, err := a.storedRefFor(ctx, mountID, pathRef)
	if err != nil {
		log.Printf("recents: record mount=%s ref=%s kind=%s: %v", mountID, logRef(mountID, pathRef), kind, err)
		return
	}
	if err := a.DB.RecordRecent(mountID, storedRef, n.Name, cache.RecentKind(kind), n.Size, n.IsDir); err != nil {
		log.Printf("recents: record mount=%s ref=%s kind=%s: %v", mountID, logRef(mountID, pathRef), kind, err)
	}
}

// ListRecents returns the newest 50 recently-touched files,
// most recently touched first, each Stat-validated against its
// live provider (see FavoriteItem). Rows whose file is
// provably gone come back Valid=false.
func (a *App) ListRecents(ctx context.Context) ([]RecentItem, error) {
	if a.DB == nil {
		return nil, fmt.Errorf("app: 本地数据库不可用")
	}
	rows, err := a.DB.ListRecents(50)
	if err != nil {
		return nil, fmt.Errorf("app: 列出最近文件失败，请重试")
	}
	// Locked vault rows are placeholders and never validated
	// (v0.71.0); the rest validate in one grouped batch.
	// Recents store no path column: the stored ref is the
	// lookup key (a server ID on ID-based mounts, the path
	// elsewhere), and validation re-resolves the current
	// path from it.
	toValidate := make([]storedRefRow, 0, len(rows))
	validateIdx := make([]int, 0, len(rows))
	for i, r := range rows {
		if isVault, locked, _ := a.vaultLockedState(r.MountID); isVault && locked {
			continue
		}
		toValidate = append(toValidate, storedRefRow{
			mountID: r.MountID, ref: r.Ref,
			storedName: r.Name, storedIsDir: r.IsDir,
		})
		validateIdx = append(validateIdx, i)
	}
	results := a.validateStoredRefs(ctx, toValidate)
	byRow := make(map[int]storedRefResult, len(results))
	for j, i := range validateIdx {
		byRow[i] = results[j]
	}
	out := make([]RecentItem, 0, len(rows))
	for i, r := range rows {
		if isVault, locked, vaultName := a.vaultLockedState(r.MountID); isVault && locked {
			out = append(out, RecentItem{
				MountID: r.MountID, Ref: vaultLocalCodec{a: a}.Token(r.MountID, r.Ref),
				Name: "保险库文件", Kind: string(r.Kind), Size: r.Size,
				IsDir: r.IsDir, LastOpenedAt: r.LastOpenedAt.Format(time.RFC3339),
				Valid: true, Locked: true, VaultName: vaultName,
			})
			continue
		}
		res := byRow[i]
		out = append(out, RecentItem{
			MountID:      r.MountID,
			Ref:          r.Ref,
			Path:         res.path,
			Name:         res.name,
			Kind:         string(r.Kind),
			Size:         r.Size,
			IsDir:        res.isDir,
			LastOpenedAt: r.LastOpenedAt.Format(time.RFC3339),
			Valid:        res.valid,
		})
	}
	return out, nil
}

// RemoveRecent deletes one recent row (v0.53.0). ref is the
// stored ref ListRecents returned — no derivation needed.
// Removing a row that is not there is a no-op, not an error.
func (a *App) RemoveRecent(ctx context.Context, mountID, ref string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库不可用")
	}
	if _, err := a.DB.DeleteRecents([]cache.Recent{{MountID: mountID, Ref: ref}}); err != nil {
		log.Printf("recents: remove mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: 移除最近文件失败，请重试")
	}
	return nil
}

// CleanupInvalidRecents deletes every recent row whose file is
// provably gone (ListRecents marks them Valid=false) and
// returns how many were removed.
func (a *App) CleanupInvalidRecents(ctx context.Context) (int, error) {
	if a.DB == nil {
		return 0, fmt.Errorf("app: 本地数据库不可用")
	}
	items, err := a.ListRecents(ctx)
	if err != nil {
		return 0, err
	}
	invalid := make([]cache.Recent, 0)
	for _, it := range items {
		if !it.Valid {
			invalid = append(invalid, cache.Recent{MountID: it.MountID, Ref: it.Ref})
		}
	}
	return a.DB.DeleteRecents(invalid)
}
