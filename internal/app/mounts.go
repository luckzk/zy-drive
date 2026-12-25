// SPDX-License-Identifier: MPL-2.0
package app

import (
	"errors"
	"fmt"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
)

// User-facing lookup failures never carry internal IDs
// (mnt-…/agent/job ids): the UI shows these sentences verbatim,
// so they name the thing in plain language or stay neutral.
// Diagnosis with IDs stays in the logs.
var (
	errUnknownMount = errors.New("app: 找不到这个网盘，它可能已被删除，请重新添加后再试")
	errUnknownAgent = errors.New("app: 找不到这个 Agent，它可能已被删除，请重新添加后再试")
	errUnknownJob   = errors.New("app: 找不到这个同步任务，它可能已被删除")
)

// mountDisplayName is the name shown to the user for a mount,
// falling back to a neutral phrase when the row has no name —
// never the internal mount ID.
func mountDisplayName(m *domain.Mount) string {
	if m != nil && m.DisplayName != "" {
		return "「" + m.DisplayName + "」"
	}
	return "这个网盘"
}

// Mounts returns the mount management helpers. (The core Add/List/
// Remove operations live in accounts.go; this file holds mount-scoped
// provider access shared by browse/transfers/syncjobs.)

// ProviderFor returns the live provider for a mount, or an error when
// the mount is unknown. All operations go through here so the app layer
// never keeps provider references in more than one place.
//
// The "local" pseudo-mount (domain.LocalMountID) resolves to the
// on-demand local-filesystem provider rooted at "/": a sync side of
// local://<absolute path> is served by this machine's disk. Provider
// instances are per Mount (never per type): two mounts of the same
// kind each built their own provider in AddMount, with their own
// token, cache and cursors.
func (a *App) ProviderFor(mountID string) (storage.Provider, error) {
	if id, ok := parseVaultMountID(mountID); ok {
		// Synthetic vault mount (v0.70.0): locked vaults fail
		// with vault.ErrLocked ("保险库已锁定，请先解锁").
		return a.vaultProviderFor(id)
	}
	if mountID == domain.LocalMountID {
		// Lazy init under the write lock: two concurrent first
		// calls must not build two providers.
		a.mountsMu.Lock()
		defer a.mountsMu.Unlock()
		if a.localProv == nil {
			p, err := local.New(storage.Config{Extra: map[string]string{"root": "/"}})
			if err != nil {
				return nil, fmt.Errorf("app: local provider: %w", err)
			}
			a.localProv = p
		}
		return a.localProv, nil
	}
	h, ok := a.Mount(mountID)
	if !ok {
		return nil, errUnknownMount
	}
	if h.Provider == nil {
		if h.Mount.Status == domain.MountAuthExpired {
			return nil, fmt.Errorf("app: %s的授权已过期，请在设置 → 网盘里点“重新授权”", mountDisplayName(h.Mount))
		}
		return nil, fmt.Errorf("app: %s未能加载（可能是网络问题），请点“重试”，不行再在设置 → 网盘里重新授权", mountDisplayName(h.Mount))
	}
	return h.Provider, nil
}

// markMountAuthExpired flips a live mount to auth_expired: its
// stored credential is dead (the refresh endpoint rejected the
// grant, or the API still answers 401 after a refresh) and only
// a fresh login in Settings → 网盘 → 重新授权 revives it. The
// provider is dropped like the load path does (mountload.go):
// a dead credential must not keep serving calls that can only
// 401 again, and ProviderFor then answers with the re-authorise
// prompt instead of another provider error. No-op when the mount
// is unknown or already marked.
func (a *App) markMountAuthExpired(mountID, reason string) {
	h, ok := a.Mount(mountID)
	if !ok || h.Mount == nil || h.Mount.Status == domain.MountAuthExpired {
		return
	}
	m := *h.Mount
	m.Status = domain.MountAuthExpired
	m.LoadError = reason
	a.setHandle(mountID, MountHandle{Mount: &m, Provider: nil})
}

// MountByID returns the mount metadata for a mount ID.
func (a *App) MountByID(mountID string) (*domain.Mount, error) {
	if id, ok := parseVaultMountID(mountID); ok {
		return a.vaultMountByID(id)
	}
	if mountID == domain.LocalMountID {
		return &domain.Mount{
			ID: mountID, DisplayName: "本地文件夹",
			Provider: domain.ProviderLocal, RootRef: "/",
			Status: domain.MountOK,
		}, nil
	}
	h, ok := a.Mount(mountID)
	if !ok {
		return nil, errUnknownMount
	}
	return h.Mount, nil
}
