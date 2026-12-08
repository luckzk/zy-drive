// SPDX-License-Identifier: MPL-2.0
package app

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/luckzk/zy-drive/internal/player"
)

// vault_local.go — local plaintext traces of vault files
// (v0.71.0, full fix). Vault local records (favorites, recents,
// browse state, nodes cache, transfer history, playback
// progress) are sealed in app.db with the master.key
// SecretsStore via cache.LocalCodec; while a vault is locked
// the favorites/recents lists show placeholders instead of
// names, and log lines never carry a vault ref.

func isVaultMountID(mountID string) bool {
	_, ok := parseVaultMountID(mountID)
	return ok
}

// vaultLocalCodec adapts the SecretsStore to cache.LocalCodec.
type vaultLocalCodec struct{ a *App }

func (c vaultLocalCodec) IsVaultMount(mountID string) bool { return isVaultMountID(mountID) }

func (c vaultLocalCodec) Seal(plaintext string) (string, error) {
	if c.a.secrets == nil {
		return "", fmt.Errorf("app: 本地加密不可用")
	}
	return c.a.secrets.SealString(plaintext)
}

func (c vaultLocalCodec) Open(stored string) (string, error) {
	if c.a.secrets == nil {
		return "", fmt.Errorf("app: 本地加密不可用")
	}
	return c.a.secrets.OpenString(stored)
}

func (c vaultLocalCodec) Token(mountID, value string) string {
	if c.a.secrets == nil {
		return value
	}
	return c.a.secrets.LookupToken(mountID, value)
}

// installVaultLocalCodec attaches the codec and migrates legacy
// plaintext vault rows. Called from SetSecrets at startup.
func (a *App) installVaultLocalCodec() {
	if a.DB == nil || a.secrets == nil {
		return
	}
	a.DB.SetLocalCodec(vaultLocalCodec{a: a})
	if err := a.DB.MigrateVaultLocalPlaintext(); err != nil {
		log.Printf("vault: migrate local records: %v", err)
	}
}

// vaultLockedState reports (isVault, locked, vaultName).
func (a *App) vaultLockedState(mountID string) (bool, bool, string) {
	id, ok := parseVaultMountID(mountID)
	if !ok {
		return false, false, ""
	}
	name := "保险库"
	if a.DB != nil {
		if row, err := a.DB.GetVault(id); err == nil && row != nil && row.Name != "" {
			name = row.Name
		}
	}
	a.vaultMu.Lock()
	_, unlocked := a.vaultUnlocked[id]
	a.vaultMu.Unlock()
	return true, !unlocked, name
}

// logRef redacts a ref for log lines: vault refs are plaintext
// paths inside the vault and never go to the log.
func logRef(mountID, ref string) string {
	if isVaultMountID(mountID) {
		return "<vault>"
	}
	return ref
}

// logRefForTransfer redacts when either side is a vault mount.
func logRefForTransfer(srcMount, dstMount, ref string) string {
	if isVaultMountID(srcMount) || isVaultMountID(dstMount) {
		return "<vault>"
	}
	return ref
}

// playerLocalRefCodec seals playback_progress refs for vault
// mounts (payload in dir_ref, token in ref — same shape as the
// cache migration).
func (a *App) playerLocalRefCodec() *player.LocalRefCodec {
	return &player.LocalRefCodec{
		Seal: func(mountID, ref, dirRef string) (string, string, error) {
			if !isVaultMountID(mountID) {
				return ref, dirRef, nil
			}
			if a.secrets == nil {
				return "", "", fmt.Errorf("app: 本地加密不可用")
			}
			payload, err := json.Marshal(map[string]string{"ref": ref, "dirRef": dirRef})
			if err != nil {
				return "", "", err
			}
			sealed, err := a.secrets.SealString(string(payload))
			if err != nil {
				return "", "", err
			}
			return a.secrets.LookupToken(mountID, ref), sealed, nil
		},
		Open: func(mountID, storedRef, storedDirRef string) (string, string, error) {
			if !isVaultMountID(mountID) || !strings.HasPrefix(storedDirRef, "zyv1:") {
				return storedRef, storedDirRef, nil
			}
			if a.secrets == nil {
				return "", "", fmt.Errorf("app: 本地加密不可用")
			}
			plain, err := a.secrets.OpenString(storedDirRef)
			if err != nil {
				return "", "", err
			}
			var payload map[string]string
			if err := json.Unmarshal([]byte(plain), &payload); err != nil {
				return "", "", err
			}
			return payload["ref"], payload["dirRef"], nil
		},
		Token: func(mountID, ref string) string {
			if !isVaultMountID(mountID) || a.secrets == nil || strings.HasPrefix(ref, "zyv1h:") {
				return ref
			}
			return a.secrets.LookupToken(mountID, ref)
		},
	}
}
