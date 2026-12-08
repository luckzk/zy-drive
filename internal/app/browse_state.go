// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// browse_state.go — per-mount remembered browse directory
// (v0.43.0): each mount remembers the directory the user was
// last looking at, so switching to another mount and back
// restores it. The row lives in the local SQLite `browse_state`
// table (migration v56) — a new table, not a mounts-table
// column, so the hot write path (one upsert per navigation)
// never touches mount config, and DeleteMount already removes
// per-mount rows in one transaction.
//
// The stored ref is the crumb ref verbatim: a folder ID on
// Google Drive / OneDrive, a display path everywhere else.
// Validation follows the favorites discipline
// (validateStoredRef): only a provable absence invalidates
// the row — any inconclusive failure (mount unloaded, network
// blip) keeps the stored directory, so a blip never drops the
// user back to the root. A renamed folder on an ID-based mount
// re-resolves to its current path via StatByID; a renamed
// folder on a path-based mount no longer Stats, so it falls
// back to the root, as specified.

// BrowseState is one mount's remembered browse directory.
// Ref is "" (nil return) when the mount opens at its root.
type BrowseState struct {
	Ref  string `json:"ref"`
	Path string `json:"path"`
}

// GetBrowseState returns the directory a mount should open at:
// the remembered one, validated against the live provider, or
// nil for the root (no row, or the remembered directory is
// provably gone — the row is deleted in that case).
func (a *App) GetBrowseState(ctx context.Context, mountID string) (*BrowseState, error) {
	if a.DB == nil {
		return nil, nil
	}
	if _, locked, _ := a.vaultLockedState(mountID); locked {
		return nil, nil // locked vault opens at root, no plaintext path
	}
	st, found, err := a.DB.GetBrowseState(mountID)
	if err != nil {
		log.Printf("browse-state: get mount=%s: %v", mountID, err)
		return nil, nil
	}
	if !found || st.Ref == "" {
		log.Printf("browse-restore: mount=%s folder=<root> (no row)", mountID)
		return nil, nil
	}
	path, valid := a.validateBrowseState(ctx, mountID, st.Ref, st.Path)
	if !valid {
		// Provably gone (deleted / renamed on a path-based
		// mount / trashed on an ID-based one): forget it so
		// the next switch does not re-validate a dead row.
		if err := a.DB.DeleteBrowseState(mountID); err != nil {
			log.Printf("browse-state: delete gone mount=%s ref=%s: %v", mountID, logRef(mountID, st.Ref), err)
		}
		log.Printf("browse-restore: mount=%s folder=<gone, forgotten>", mountID)
		return nil, nil
	}
	log.Printf("browse-restore: mount=%s folder=%s", mountID, logRef(mountID, path))
	return &BrowseState{Ref: st.Ref, Path: path}, nil
}

// validateBrowseState checks one stored (ref, path) pair against
// the live provider and reports the current display path.
// Only a provable absence yields valid=false; any other failure
// keeps the stored values with valid=true.
func (a *App) validateBrowseState(ctx context.Context, mountID, ref, storedPath string) (string, bool) {
	keep := func() (string, bool) { return storedPath, true }
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return keep()
	}
	// ID-based lookup first where the driver has one (Drive /
	// OneDrive): the stored ref is the server ID, so a rename
	// re-resolves instead of invalidating.
	if s, ok := p.(storage.IDStatter); ok {
		n, err := s.StatByID(ctx, ref)
		if err == nil {
			if !n.IsDir {
				return "", false
			}
			if n.Path != "" {
				return n.Path, true
			}
			return storedPath, true
		}
		if !storage.IsNotFound(err) {
			return keep()
		}
		return "", false
	}
	// Everywhere else the stored ref is itself Stat'able
	// (a path, or pCloud's "f123" id ref).
	n, err := p.Stat(ctx, ref)
	if err == nil {
		if !n.IsDir {
			return "", false
		}
		if n.Path != "" {
			return n.Path, true
		}
		return storedPath, true
	}
	if !storage.IsNotFound(err) {
		return keep()
	}
	return "", false
}

// SetBrowseState remembers a mount's browse directory. The root
// needs no row, so navigating to the root deletes the row
// instead of storing it. A write failure is logged, never
// returned as a browsing error: remembering must not disturb
// browsing.
func (a *App) SetBrowseState(ctx context.Context, mountID, ref, path string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库不可用")
	}
	mount, err := a.MountByID(mountID)
	if err != nil {
		return err
	}
	h := MountHandle{Mount: mount}
	ref = strings.TrimSpace(ref)
	path = strings.TrimSpace(path)
	if ref == "" || ref == h.Mount.RootRef {
		// At the root: forget the row (no row means root).
		if err := a.DB.DeleteBrowseState(mountID); err != nil {
			log.Printf("browse-state: delete root mount=%s: %v", mountID, err)
			return fmt.Errorf("app: 保存浏览位置失败，请重试")
		}
		log.Printf("browse-save: mount=%s folder=<root>", mountID)
		return nil
	}
	if path == "" {
		path = ref
	}
	if err := a.DB.SetBrowseState(mountID, ref, path); err != nil {
		log.Printf("browse-state: set mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: 保存浏览位置失败，请重试")
	}
	log.Printf("browse-save: mount=%s folder=%s", mountID, logRef(mountID, path))
	return nil
}

// lastActiveMountKey stores which regular mount was last being
// browsed, so a restart reopens that mount (and, via its
// browse_state row, its last folder) instead of always the
// first mount in the list. Per-mount folder memory alone was
// not enough: the active mount itself was never persisted.
const lastActiveMountKey = "browse.last_mount_id"

// mountPersisted reports whether a regular mount row exists in
// SQLite. Existence must be checked against the persisted rows,
// NOT the in-memory registry (MountByID): at startup the mounts
// load asynchronously (LoadMountsAsync) and the frontend asks
// for the last mount before that load lands, so an in-memory
// check answered "gone" for a perfectly good mount and the app
// reopened on the first mount every time (v0.72.0 bug, fixed
// v0.72.6).
func (a *App) mountPersisted(mountID string) (bool, error) {
	if mountID == domain.LocalMountID {
		return true, nil
	}
	if _, ok := a.Mount(mountID); ok {
		return true, nil
	}
	persisted, err := a.DB.ListMounts()
	if err != nil {
		return false, err
	}
	for _, pm := range persisted {
		if pm.Mount != nil && pm.Mount.ID == mountID {
			return true, nil
		}
	}
	return false, nil
}

// GetLastActiveMount returns the last browsed regular mount id,
// or "" when none was recorded (or it no longer exists).
func (a *App) GetLastActiveMount() (string, error) {
	if a.DB == nil {
		return "", nil
	}
	id, ok, err := a.DB.GetSetting(lastActiveMountKey)
	if err != nil || !ok || id == "" {
		return "", err
	}
	exists, err := a.mountPersisted(id)
	if err != nil {
		return "", err
	}
	if !exists {
		log.Printf("browse-restore: last mount=%s no longer exists, falling back", id)
		return "", nil // mount deleted since; caller falls back
	}
	log.Printf("browse-restore: last mount=%s", id)
	return id, nil
}

// SetLastActiveMount records the mount being browsed. Vault
// mounts are not recorded: a locked vault must fall back to a
// regular mount on restart, never reopen into the vault.
func (a *App) SetLastActiveMount(mountID string) error {
	if a.DB == nil || mountID == "" || strings.HasPrefix(mountID, "vault:") {
		return nil
	}
	exists, err := a.mountPersisted(mountID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("app: unknown mount %q", mountID)
	}
	if err := a.DB.SetSetting(lastActiveMountKey, mountID); err != nil {
		return err
	}
	log.Printf("browse-save: last mount=%s", mountID)
	return nil
}
