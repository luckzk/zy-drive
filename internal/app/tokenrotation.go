// SPDX-License-Identifier: MPL-2.0
package app

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// tokenrotation.go — never lose a rotated OAuth refresh token
// during a wizard save (2027-01-01 audit).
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
// Memory only (the pair is a secret; it is never logged or
// persisted here), pruned after an hour, and cleared once a
// save persists the pair.

type pendingTokenRotation struct {
	accessToken  string
	refreshToken string
	at           time.Time
}

const pendingTokenRotationTTL = time.Hour

func oldRefreshTokenKey(refreshToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(refreshToken)))
	return hex.EncodeToString(sum[:])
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

// stashTokenRotation records a driver-reported rotation for
// mountID (probe merge). Empty refresh token keeps the
// previously stashed one (some providers only rotate the
// access token).
func (a *App) stashTokenRotation(mountID, accessToken, refreshToken string) {
	if mountID == "" || (accessToken == "" && refreshToken == "") {
		return
	}
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	if a.tokenRotations == nil {
		a.tokenRotations = map[string]pendingTokenRotation{}
	}
	now := time.Now()
	a.pruneTokenRotationsLocked(now)
	cur := a.tokenRotations[mountID]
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
func (a *App) takeTokenRotation(mountID string) (pendingTokenRotation, bool) {
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	p, ok := a.tokenRotations[mountID]
	if ok {
		delete(a.tokenRotations, mountID)
	}
	return p, ok
}

// rememberPendingRotation records that oldRefreshToken was
// redeemed into the (accessToken, refreshToken) pair, so a
// later save still carrying the old token can be upgraded.
// No-op when nothing actually rotated.
func (a *App) rememberPendingRotation(oldRefreshToken, accessToken, refreshToken string) {
	oldRefreshToken = strings.TrimSpace(oldRefreshToken)
	refreshToken = strings.TrimSpace(refreshToken)
	if oldRefreshToken == "" || refreshToken == "" || oldRefreshToken == refreshToken {
		return
	}
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	if a.pendingTokenByOldRT == nil {
		a.pendingTokenByOldRT = map[string]pendingTokenRotation{}
	}
	now := time.Now()
	a.pruneTokenRotationsLocked(now)
	pair := pendingTokenRotation{accessToken: accessToken, refreshToken: refreshToken, at: now}
	// Chain: entries that pointed at the token just redeemed
	// (an earlier failed save's pair) now point at the newest.
	for k, p := range a.pendingTokenByOldRT {
		if p.refreshToken == oldRefreshToken {
			a.pendingTokenByOldRT[k] = pair
		}
	}
	a.pendingTokenByOldRT[oldRefreshTokenKey(oldRefreshToken)] = pair
}

// applyPendingRotation upgrades an input still carrying a
// refresh token that a previous failed save already redeemed
// into the rotated pair. The entry is kept until a save
// actually persists the pair (clearPendingRotation), so
// repeated failures keep working.
func (a *App) applyPendingRotation(in *AddMountInput) {
	rt := strings.TrimSpace(in.RefreshToken)
	if rt == "" {
		return
	}
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	a.pruneTokenRotationsLocked(time.Now())
	p, ok := a.pendingTokenByOldRT[oldRefreshTokenKey(rt)]
	if !ok || p.refreshToken == "" || p.refreshToken == rt {
		return
	}
	if p.accessToken != "" {
		in.AccessToken = p.accessToken
	}
	in.RefreshToken = p.refreshToken
}

// clearPendingRotation drops pending entries once a save has
// persisted refreshToken: the pair is in the encrypted blob
// now, the in-memory copy has no job left.
func (a *App) clearPendingRotation(refreshToken string) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return
	}
	a.tokenRotationMu.Lock()
	defer a.tokenRotationMu.Unlock()
	delete(a.pendingTokenByOldRT, oldRefreshTokenKey(refreshToken))
	for k, p := range a.pendingTokenByOldRT {
		if p.refreshToken == refreshToken {
			delete(a.pendingTokenByOldRT, k)
		}
	}
}

// rememberProbeRotation moves a failed save's probe rotation
// into the pending-by-old-token stash: the frontend still
// holds oldRefreshToken, so its next save attempt must be
// upgraded to the rotated pair instead of redeeming a dead
// token.
func (a *App) rememberProbeRotation(mountID, oldRefreshToken string) {
	if p, ok := a.takeTokenRotation(mountID); ok {
		a.rememberPendingRotation(oldRefreshToken, p.accessToken, p.refreshToken)
	}
}

// mergeTokenRotation applies a stashed probe rotation to the
// credential blob about to be persisted. Only a refresh-token
// rotation merges: an access-token-only refresh leaves the
// blob as the save built it (the next use refreshes again),
// which keeps the stored pair's meaning unchanged.
func mergeTokenRotation(creds *mountCredentials, p pendingTokenRotation) bool {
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
