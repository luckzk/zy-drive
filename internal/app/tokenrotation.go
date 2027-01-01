// SPDX-License-Identifier: MPL-2.0
package app

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// tokenrotation.go — never lose a rotated OAuth refresh token
// during a wizard save (2027-01-01 audit), and never let a
// stale rotation overwrite newer credentials (v0.73.63 audit).
//
// Several providers rotate the refresh token on every
// redemption, and the old one may die immediately. Two save
// paths redeem before anything is persisted:
//
//   - SharePoint save-time ownership validation refreshes an
//     expired access token, then may still refuse the save
//     (mismatched library) or fail later at the probe/persist.
//   - The save probe itself: the driver hits a 401, refreshes,
//     and reports the new pair through OnTokenRefreshed. On
//     Add there is no secret row yet to write back into; on
//     Update the row exists but the save then marshals the
//     pre-probe credentials over it.
//
// In both cases the frontend still holds the OLD refresh
// token, so "fix the pick and save again" would redeem a dead
// token and force a full re-authorization. The stash below
// keeps the rotated pair in memory two ways:
//
//   - by mount id, so the save that probed can merge it into
//     the credential blob it persists (the cloud189 scheme-B
//     pattern, generalised to OAuth);
//   - by SHA-256 of the refresh token it replaced, so the
//     NEXT save attempt carrying that old token is silently
//     upgraded to the rotated pair before it validates or
//     probes. Entries chain: a second rotation updates every
//     entry that pointed at the intermediate token.
//
// The mount-id stash is only filled inside a save window
// (beginTokenSaveWindow) and only by a refresh whose chain
// starts at the credentials being saved: a runtime refresh
// of the still-live old provider (previous account, during
// or after a re-auth save) must never stash its pair where
// the save would merge it over the new credentials. The
// window also clears any stash left from before the save,
// so a rename-only / paste-access-token-only save cannot
// merge an hour-old pair. Merge additionally requires the
// stash's chain base to be exactly the refresh token in the
// blob being persisted.
//
// Pending-by-old-token entries are bound to the provider and
// the OAuth client (app) that redeemed them: the same pasted
// token under a different app must not be silently upgraded
// to a pair that app cannot refresh. They are NOT cleared
// when a save persists the pair — the same old token may
// back a second mount whose save still needs the upgrade —
// they expire after an hour, and runtime rotations chain
// them forward so the pair they point at stays live.
//
// Memory only (the pair is a secret; it is never logged or
// persisted here), pruned after an hour.

type pendingTokenRotation struct {
	accessToken  string
	refreshToken string
	at           time.Time
	// baseKey is the hash of the refresh token the chain
	// started from (the credentials the save is persisting).
	// Merge refuses a stash whose base is anything else.
	baseKey string
	// provider/clientID bind a pending entry to the app that
	// redeemed it (pending entries only).
	provider domain.ProviderKind
	clientID string
}

// tokenSaveWindow marks a save probe in flight for one
// mount: only refreshes chained from baseKey may stash.
type tokenSaveWindow struct {
	baseKey string
}

const pendingTokenRotationTTL = time.Hour

func oldRefreshTokenKey(refreshToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(refreshToken)))
	return hex.EncodeToString(sum[:])
}

// pendingRotationKey keys a pending entry by the redeemed
// token AND the app that redeemed it, so the same token
// pasted under two apps keeps two independent entries.
func pendingRotationKey(provider domain.ProviderKind, clientID, refreshToken string) string {
	return string(provider) + "\x00" + clientID + "\x00" + oldRefreshTokenKey(refreshToken)
}

// effectiveOAuthClientID normalises the client a save will
// refresh with: an empty input means the builtin app.
func (a *App) effectiveOAuthClientID(provider domain.ProviderKind, clientID string) string {
	if id := strings.TrimSpace(clientID); id != "" {
		return id
	}
	return a.BuiltinOAuthClientID(provider)
}

// pruneTokenRotationsLocked drops stale entries. Caller holds
// tokenRotationMu.
func (a *App) pruneTokenRotationsLocked(now time.Time) {
	for id, p := range a.tokenRotations {
		if now.Sub(p.at) > pendingTokenRotationTTL {
			delete(a.tokenRotations, id)
		}
	}
	for k, p := range a.pendingTokenByOldRT {
		if now.Sub(p.at) > pendingTokenRotationTTL {
			delete(a.pendingTokenByOldRT, k)
		}
	}
}

// beginTokenSaveWindow opens the probe window for a save of
// mountID persisting credentials whose refresh token is
// baseRefreshToken. Any stash from before the save is
// dropped: only a rotation chained from these credentials,
// reported while the window is open, may merge into them.
func (a *App) beginTokenSaveWindow(mountID, baseRefreshToken string) {
	if mountID == "" {
		return
	}
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	if a.tokenSaveWindows == nil {
		a.tokenSaveWindows = map[string]tokenSaveWindow{}
	}
	delete(a.tokenRotations, mountID)
	a.tokenSaveWindows[mountID] = tokenSaveWindow{baseKey: oldRefreshTokenKey(baseRefreshToken)}
}

// endTokenSaveWindow closes the probe window. The stash (if
// the save did not take it) is dropped with it: outside a
// save there is nothing legitimate left to merge it into.
func (a *App) endTokenSaveWindow(mountID string) {
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	delete(a.tokenSaveWindows, mountID)
	delete(a.tokenRotations, mountID)
}

// stashTokenRotation records a driver-reported rotation for
// mountID (probe merge), but only inside that mount's save
// window and only when the refresh chain is related to the
// credentials being saved: either it redeemed exactly those
// credentials' refresh token (baseRefreshToken == window
// base), or it redeemed the pair an earlier refresh in the
// same window already stashed (chain). A refresh from the
// still-live old provider — previous account, or the same
// mount before the save — is refused here, so its pair can
// never be merged over the new credentials. Empty refresh
// token keeps the previously stashed one (some providers
// only rotate the access token).
func (a *App) stashTokenRotation(mountID, baseRefreshToken, accessToken, refreshToken string) {
	if mountID == "" || (accessToken == "" && refreshToken == "") {
		return
	}
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	win, ok := a.tokenSaveWindows[mountID]
	if !ok {
		return // runtime refresh: write-back only, never stash
	}
	if a.tokenRotations == nil {
		a.tokenRotations = map[string]pendingTokenRotation{}
	}
	now := time.Now()
	a.pruneTokenRotationsLocked(now)
	cur, has := a.tokenRotations[mountID]
	baseKey := oldRefreshTokenKey(baseRefreshToken)
	switch {
	case baseKey == win.baseKey:
		// Redeemed the very credentials being saved.
		if !has {
			cur = pendingTokenRotation{baseKey: win.baseKey}
		}
	case has && cur.refreshToken != "" && cur.refreshToken == strings.TrimSpace(baseRefreshToken):
		// Chained: redeemed the pair stashed earlier in this
		// window; keep the original base so merge still
		// recognises the chain as belonging to these creds.
	default:
		return
	}
	if accessToken != "" {
		cur.accessToken = accessToken
	}
	if refreshToken != "" {
		cur.refreshToken = refreshToken
	}
	cur.at = now
	a.tokenRotations[mountID] = cur
}

// takeTokenRotation takes (and clears) the stashed rotation
// for mountID, for the Add/Update merge before persisting.
// Expired entries are pruned first and never handed out.
func (a *App) takeTokenRotation(mountID string) (pendingTokenRotation, bool) {
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	a.pruneTokenRotationsLocked(time.Now())
	p, ok := a.tokenRotations[mountID]
	if ok {
		delete(a.tokenRotations, mountID)
	}
	return p, ok
}

// rememberPendingRotation records that oldRefreshToken was
// redeemed into the (accessToken, refreshToken) pair by
// provider's clientID app, so a later save still carrying
// the old token under the same app can be upgraded. No-op
// when nothing actually rotated.
func (a *App) rememberPendingRotation(provider domain.ProviderKind, clientID, oldRefreshToken, accessToken, refreshToken string) {
	oldRefreshToken = strings.TrimSpace(oldRefreshToken)
	refreshToken = strings.TrimSpace(refreshToken)
	if oldRefreshToken == "" || refreshToken == "" || oldRefreshToken == refreshToken {
		return
	}
	clientID = a.effectiveOAuthClientID(provider, clientID)
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	if a.pendingTokenByOldRT == nil {
		a.pendingTokenByOldRT = map[string]pendingTokenRotation{}
	}
	now := time.Now()
	a.pruneTokenRotationsLocked(now)
	pair := pendingTokenRotation{
		accessToken: accessToken, refreshToken: refreshToken, at: now,
		provider: provider, clientID: clientID,
	}
	// Chain: entries that pointed at the token just redeemed
	// (an earlier failed save's pair) now point at the newest,
	// keeping their own provider/client binding.
	for k, p := range a.pendingTokenByOldRT {
		if p.refreshToken == oldRefreshToken && p.provider == provider && p.clientID == clientID {
			p.accessToken = accessToken
			p.refreshToken = refreshToken
			p.at = now
			a.pendingTokenByOldRT[k] = p
		}
	}
	a.pendingTokenByOldRT[pendingRotationKey(provider, clientID, oldRefreshToken)] = pair
}

// applyPendingRotation upgrades an input still carrying a
// refresh token that a previous failed save (or a runtime
// refresh) already redeemed into the rotated pair — but
// only when the input is for the same provider and the same
// OAuth app that redeemed it. Under a different app the
// rotated pair would not refresh, so the input is left
// exactly as pasted and fails (or succeeds) on its own
// merits. The entry is kept (TTL-bound): the same old token
// may back a second mount whose save still needs it.
func (a *App) applyPendingRotation(in *AddMountInput) {
	rt := strings.TrimSpace(in.RefreshToken)
	if rt == "" {
		return
	}
	clientID := a.effectiveOAuthClientID(in.Provider, in.ClientID)
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	a.pruneTokenRotationsLocked(time.Now())
	p, ok := a.pendingTokenByOldRT[pendingRotationKey(in.Provider, clientID, rt)]
	if !ok || p.refreshToken == "" || p.refreshToken == rt {
		return
	}
	if p.provider != in.Provider || p.clientID != clientID {
		return
	}
	if p.accessToken != "" {
		in.AccessToken = p.accessToken
	}
	in.RefreshToken = p.refreshToken
}

// rememberProbeRotation moves a failed save's probe rotation
// into the pending-by-old-token stash: the frontend still
// holds oldRefreshToken, so its next save attempt must be
// upgraded to the rotated pair instead of redeeming a dead
// token. Only a stash chained from oldRefreshToken itself
// is remembered.
func (a *App) rememberProbeRotation(mountID string, provider domain.ProviderKind, clientID, oldRefreshToken string) {
	if p, ok := a.takeTokenRotation(mountID); ok {
		if p.baseKey != "" && p.baseKey != oldRefreshTokenKey(oldRefreshToken) {
			return
		}
		a.rememberPendingRotation(provider, clientID, oldRefreshToken, p.accessToken, p.refreshToken)
	}
}

// mergeTokenRotation applies a stashed probe rotation to the
// credential blob about to be persisted. Only a refresh-token
// rotation chained from the blob's own refresh token merges:
// a pair redeemed from some other chain (previous account,
// an older generation) is refused, however fresh it is. An
// access-token-only refresh leaves the blob as the save
// built it (the next use refreshes again), which keeps the
// stored pair's meaning unchanged.
func mergeTokenRotation(creds *mountCredentials, p pendingTokenRotation) bool {
	if p.baseKey != "" && p.baseKey != oldRefreshTokenKey(creds.RefreshToken) {
		return false
	}
	// No rotation (provider kept the old refresh token and
	// reported it back): leave the blob exactly as built.
	if p.refreshToken == "" || p.refreshToken == creds.RefreshToken {
		return false
	}
	if p.accessToken != "" {
		creds.AccessToken = p.accessToken
	}
	creds.RefreshToken = p.refreshToken
	return true
}
