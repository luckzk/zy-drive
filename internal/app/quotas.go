// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// quotas.go — batch quota fetch for the sidebar / browse header.
//
// One Bind call returns every mount's quota so the frontend opens
// the app with a single round-trip and then refreshes on a 5-minute
// timer (or a manual refresh), never once per file listing: Drime
// especially must not be polled per List (its 429s have meant a
// ~15h penalty window in the past).
//
// Per-mount isolation: each mount is probed with its own 15s
// timeout, and a failure fills only that mount's Error field —
// the rest still report, and the whole call never fails because
// of one mount. A mount whose provider has no QuotaSource
// reports Unlimited, not an error. S3 implements the detailed
// interface anyway: plain S3 reports Unlimited from inside,
// while an R2 mount with a Cloudflare token saved fills the
// R2 free-tier usage fields (v0.72.25) — a failed usage query
// lands in R2Error and never blocks the quota line.
//
// Auth convergence: a mount whose stored credential is dead is
// marked auth_expired on its first auth failure (see mountQuota),
// and later polls skip the probe entirely — no network call, no
// repeat log line. A dead credential can only fail again, so
// polling it every few minutes would only spam the log with the
// same 401. Transient failures (network, 5xx) never mark the
// mount and keep logging per poll.

const quotaProbeTimeout = 15 * time.Second

// quotaProbeConcurrency bounds parallel quota probes. The batch
// used to probe serially, so one slow mount (15s timeout) delayed
// every later mount's capacity line — at startup that made the
// sidebar cards fill in one by one. Four at a time, same-account
// mounts serialised (a quota probe can refresh the shared token;
// two concurrent refreshes of one account can rotate each other
// out), results still in ListMounts order.
const quotaProbeConcurrency = 4

// quotaAccountLockWait bounds the per-account lock wait: two
// probe timeouts cover a same-account sibling probe ahead in
// the queue; beyond that something is hung and this mount
// reports retryable instead of blocking the batch. A var so
// tests can shrink it.
var quotaAccountLockWait = 2 * quotaProbeTimeout

// MountQuotas returns one MountQuota per mount, in ListMounts order.
func (a *App) MountQuotas(ctx context.Context) []*domain.MountQuota {
	mounts := a.ListMounts()
	out := make([]*domain.MountQuota, len(mounts))
	// Persisted config per mount for the account-identity
	// ladder (mega_email / 189 login / local root live there;
	// the refresh token is decrypted per mount). A read
	// failure degrades identity to credentials-only, never to
	// no lock.
	configs := map[string]map[string]string{}
	if a.DB != nil {
		if persisted, err := a.DB.ListMounts(); err == nil {
			for _, pm := range persisted {
				configs[pm.Mount.ID] = pm.Config
			}
		}
	}
	sem := make(chan struct{}, quotaProbeConcurrency)
	var wg sync.WaitGroup
	for i, m := range mounts {
		wg.Add(1)
		go func(i int, m *domain.Mount) {
			defer wg.Done()
			// Process-wide per-account lock, shared with the
			// startup mount build (accountlock.go): a quota
			// probe refreshing the shared token must not race
			// a same-account build or sibling probe. The wait
			// is bounded — a hung same-account build holding
			// the lock must not hang the whole batch; this
			// mount reports retryable instead.
			release, ok := acquireAccountLock(
				a.mountAccountLockKey(m, configs[m.ID]), quotaAccountLockWait)
			if !ok {
				out[i] = &domain.MountQuota{MountID: m.ID,
					Error: "同账号的另一个网盘正在处理，容量稍后再查"}
				return
			}
			defer release()
			semTimer := time.NewTimer(quotaAccountLockWait)
			select {
			case sem <- struct{}{}:
				semTimer.Stop()
			case <-semTimer.C:
				out[i] = &domain.MountQuota{MountID: m.ID,
					Error: "容量查询正忙，稍后再查"}
				return
			}
			defer func() { <-sem }()
			out[i] = a.mountQuota(ctx, m)
		}(i, m)
	}
	wg.Wait()
	return out
}

func (a *App) mountQuota(ctx context.Context, m *domain.Mount) *domain.MountQuota {
	q := &domain.MountQuota{MountID: m.ID}
	if m.Status == domain.MountAuthExpired {
		// Converged: this mount already needs re-authorisation
		// (marked on its first auth failure below). Do not probe
		// the network or log again on every poll — the sidebar
		// just keeps showing the re-authorise reason.
		q.Error = "授权已过期或被撤销：请重新授权这个网盘"
		return q
	}
	p, err := a.ProviderFor(m.ID)
	if err != nil {
		// ProviderFor already words this with the mount's
		// display name; only the internal "app:" prefix goes.
		q.Error = strings.TrimPrefix(err.Error(), "app: ")
		return q
	}
	qs, ok := p.(storage.QuotaSource)
	if !ok {
		// No quota API for this provider: unlimited, and this
		// is not a failure — the UI shows "不限量".
		q.Unlimited = true
		return q
	}
	probeCtx, cancel := context.WithTimeout(ctx, quotaProbeTimeout)
	defer cancel()
	var used, total, orgUsed int64
	if ds, ok := p.(storage.DetailedQuotaSource); ok {
		var d storage.QuotaDetail
		d, err = ds.QuotaDetail(probeCtx)
		used, total, orgUsed = d.Used, d.Total, d.OrgUsed
		q.Unlimited = d.Unlimited
		q.R2, q.R2Hint, q.R2Error = d.R2, d.R2Hint, d.R2Error
	} else {
		used, total, err = qs.Quota(probeCtx)
	}
	if err != nil {
		// A dead credential marks the mount once: the next poll
		// takes the converged branch above instead of logging
		// another 401. The first failure still logs the real
		// reason here. Transient failures (network, 5xx) never
		// mark the mount and keep logging per poll.
		if isAuthExpiredError(err) {
			a.markMountAuthExpired(m.ID, friendlyQuotaError(err))
		}
		// Log the real reason: the UI only shows "容量暂不可用",
		// so without this line the cause (e.g. a missing scope)
		// is invisible anywhere. ProviderError never contains
		// tokens, so this is safe to log.
		log.Printf("quota: mount=%s provider=%s: %v", m.ID, m.Provider, err)
		q.Error = friendlyQuotaError(err)
		return q
	}
	if m.Provider == domain.ProviderLocal {
		q.IsLocalDisk = true
	}
	if total <= 0 {
		// Provider reports usage but no total (unlimited plan):
		// show used only, never invent a total.
		total = -1
	}
	q.Used, q.Total, q.OrgUsed = used, total, orgUsed
	return q
}

// isAuthExpiredError reports whether a quota failure means the
// stored credential is dead, not a blip: the refresh endpoint
// rejected the grant (typed storage.ErrSessionExpired, set by the
// Dropbox/Drive drivers on invalid_grant and friends), or the API
// still answers 401 after the refresh. Only these mark the mount
// auth_expired. A bare "token refresh failed" is deliberately NOT
// enough — a network blip during the refresh must never send the
// user to re-authorise.
func isAuthExpiredError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrSessionExpired) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "401") ||
		strings.Contains(msg, "invalid_grant") ||
		strings.Contains(msg, "invalid_client") ||
		strings.Contains(msg, "expired_access_token") ||
		strings.Contains(msg, "invalid_access_token") ||
		strings.Contains(msg, "no refresh token stored")
}

// friendlyQuotaError turns a quota failure into one plain-language
// reason the UI shows next to "容量暂不可用" (sidebar tooltip,
// browse header / Inspector inline, Settings drives row). The raw
// message is only kept in the backend log (see mountQuota, which
// logs the raw error before calling this) — ProviderError never
// contains tokens. The default is a generic retry prompt, never
// the raw text.
func friendlyQuotaError(err error) string {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "storage: ")
	switch {
	case strings.Contains(msg, "missing_scope") && strings.Contains(msg, "dropbox"):
		// get_space_usage needs account_info.read: the token was
		// authorized before ZyDrive requested it (0.8.4 and
		// earlier did not). Files still work; only capacity
		// fails. Enabling the scope in the App Console alone is
		// not enough — an old token never gains a new scope, so
		// the user must re-authorize this mount.
		return "容量接口需要 account_info.read 权限：请先在 Dropbox 应用控制台 → Permissions 里勾选 account_info.read 并提交，然后在设置页 → 网盘 → 重新授权这个网盘"
	case strings.Contains(msg, "401"), strings.Contains(msg, "invalid_access_token"), strings.Contains(msg, "expired_access_token"),
		// The refresh endpoint rejected the stored grant
		// (invalid_grant / invalid_client, or the typed
		// storage.ErrSessionExpired wrap): only a fresh login
		// revives the mount. A bare "token refresh failed" is
		// deliberately NOT here — a network blip during the
		// refresh must not read as "re-authorise".
		strings.Contains(msg, "invalid_grant"), strings.Contains(msg, "invalid_client"),
		strings.Contains(msg, "saved session expired"), strings.Contains(msg, "no refresh token stored"):
		return "授权已过期或被撤销：请重新授权这个网盘"
	case strings.Contains(msg, "connection"), strings.Contains(msg, "timeout"), strings.Contains(msg, "network"), strings.Contains(msg, "no such host"):
		return "网络问题，容量暂时查不到：请检查网络或代理设置（设置 → 网络）"
	default:
		return "容量暂时查不到，请稍后再试"
	}
}
