// SPDX-License-Identifier: MPL-2.0
package app

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// accountlock.go — process-wide per-account serialisation for
// the two places that can refresh a stored session/token pair
// concurrently: the startup mount build (mountload.go) and the
// batch quota probe (quotas.go). Two mounts of one account
// refreshing the same grant at once can rotate each other's
// tokens out, so same-account work serialises; different
// accounts never wait on each other.
//
// The lock key is a hash of the mount's real account identity.
// Mount.AccountID is NOT that identity — it is "mount:<id>",
// unique per mount by construction, so keying on it (the old
// code, in two separate local maps that did not even share
// locks between build and quota) serialised nothing. The
// identity used here, strongest first:
//
//   - MEGA email / 189 login name (non-secret config): the
//     account itself, so a 189 personal + family pair (same
//     login, different sessions) still serialises;
//   - refresh token: the shared grant two OAuth mounts of one
//     account would rotate (separately authorised mounts hold
//     different grants and may safely run in parallel);
//   - S3 access key + endpoint, MEGA session, 189 session key,
//     access token (access-token-only drivers);
//   - local root path.
//
// Only the SHA-256 of provider+identity is kept, in memory
// only: the key is never logged and never reaches the
// frontend. A mount with no readable identity (credentials
// undecryptable, secrets store not attached yet) falls back
// to one shared lock per provider kind — serialising
// unrelated same-provider mounts in that rare case is the
// safe side to err on; the residual risk is only slowness,
// never a token rotation.

// accountLocks is the process-wide lock table:
// key -> chan struct{} with capacity 1 (a channel, not a
// Mutex, so a waiter can give up at a deadline instead of
// blocking forever behind a hung build). Entries are never
// removed: one small channel per account ever seen, bounded
// by the mount count's own scale.
var accountLocks sync.Map

func accountLockChan(key string) chan struct{} {
	ch, _ := accountLocks.LoadOrStore(key, make(chan struct{}, 1))
	return ch.(chan struct{})
}

// acquireAccountLock takes the account lock, waiting at most
// timeout (<= 0 waits without a deadline). ok=false means the
// wait timed out and nothing is held. The returned release is
// idempotent and may run on a different goroutine than the
// acquirer — the mount-load timeout path hands ownership to
// the abandoned build goroutine so the lock is held until the
// build truly ends, not until the caller stops waiting.
func acquireAccountLock(key string, timeout time.Duration) (release func(), ok bool) {
	if key == "" {
		return func() {}, true
	}
	ch := accountLockChan(key)
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		select {
		case ch <- struct{}{}:
			timer.Stop()
		case <-timer.C:
			return func() {}, false
		}
	} else {
		ch <- struct{}{}
	}
	var once sync.Once
	return func() { once.Do(func() { <-ch }) }, true
}

// accountLockKey derives the hashed lock key for one mount
// from its non-secret config and decrypted credentials (see
// the file header for the identity ladder). cfg may be nil.
func accountLockKey(kind domain.ProviderKind, cfg map[string]string, creds mountCredentials) string {
	id := ""
	switch {
	case strings.TrimSpace(cfg["mega_email"]) != "":
		id = "email:" + strings.ToLower(strings.TrimSpace(cfg["mega_email"]))
	case strings.TrimSpace(cfg["cloud189_login_name"]) != "":
		id = "login:" + strings.ToLower(strings.TrimSpace(cfg["cloud189_login_name"]))
	case creds.RefreshToken != "":
		id = "refresh:" + creds.RefreshToken
	case creds.AccessKey != "":
		id = "accesskey:" + strings.TrimSpace(cfg["endpoint"]) + "\x00" + creds.AccessKey
	case creds.MegaSession != "":
		id = "megasession:" + creds.MegaSession
	case creds.Cloud189SessionKey != "":
		id = "cloud189session:" + creds.Cloud189SessionKey
	case creds.AccessToken != "":
		id = "accesstoken:" + creds.AccessToken
	case strings.TrimSpace(cfg["root"]) != "":
		id = "root:" + strings.TrimSpace(cfg["root"])
	case strings.TrimSpace(cfg["cloudflare_account_id"]) != "":
		id = "cfaccount:" + strings.TrimSpace(cfg["cloudflare_account_id"])
	}
	if id == "" {
		return "unidentified:" + string(kind)
	}
	sum := sha256.Sum256([]byte(string(kind) + "\x00" + id))
	return "acct:" + hex.EncodeToString(sum[:])
}

// mountAccountLockKey is accountLockKey for a live/persisted
// mount: it decrypts the stored credentials (local, cheap)
// to reach the refresh-token rung of the ladder. Any failure
// degrades to the config-only identity, never to no lock.
func (a *App) mountAccountLockKey(m *domain.Mount, cfg map[string]string) string {
	var creds mountCredentials
	if a.DB != nil && a.secrets != nil && m.AccountID != "" {
		if c, found, err := a.decryptMountCreds(m.AccountID); err == nil && found {
			creds = c
		}
	}
	return accountLockKey(m.Provider, cfg, creds)
}
