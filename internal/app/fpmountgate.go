// SPDX-License-Identifier: MPL-2.0
package app

// fpmountgate.go — Finder-mount count gate (2026-12-20
// pricing decision): the free tier mounts up to 3 drives,
// read-write; Pro mounts without limit. This replaces the
// old all-or-nothing gate (no entitlement = no mount at
// all, every write refused), which contradicted the
// published free tier.
//
// Which 3 are "the first 3" must be deterministic — the
// same enabled set must always rank the same way, in the
// desktop and in the resident helper, or a drive would
// flip between writable and read-only between processes.
// Ranking: fp_domains.created_at ascending (the domain
// row is created on the mount's first enable attempt, so
// this is "earliest first-enabled first"), tie-broken by
// mount_id lexicographically. Consequences, all intended:
//   - Re-enabling a mount that was turned off restores its
//     original rank (the row survives the off switch), so
//     it can push a later mount back out of the first 3.
//   - Turning one of the first 3 off promotes the next
//     enabled mount into the writable set automatically —
//     the ranking is recomputed from the live domain rows
//     on every check, nothing is cached or persisted.
//   - "Enabled" means domain state != "off" (the same
//     definition GetFPStatus uses), so an error/enabling
//     domain still occupies its slot until turned off.
//
// Known limitation (A phase): the resident helper process
// (cmd/fphelper) has no LicenseManager registered, so
// ProEntitled() is always false there and the helper
// applies the free-tier ranking even when the desktop is
// Pro-activated — with >3 mounts on, the 4th+ are
// read-only through the helper until B phase gives the
// helper the license state. The first 3 stay writable in
// both processes, which is the free-tier promise; the
// desktop-embedded runtime (helper switch off) sees the
// real entitlement and lifts the limit.

import (
	"fmt"
	"sort"

	"github.com/luckzk/zy-drive/internal/cache"
)

// freeFPMountLimit is the free tier's Finder-mount count:
// 3 drives mounted read-write, Pro unlimited
// (docs/monetization.md, 2026-12-20).
const freeFPMountLimit = 3

// rankEnabledFPDomains returns the enabled domains in
// gate-ranking order: created_at asc, mount_id asc as the
// deterministic tie-break (see file header).
func rankEnabledFPDomains(domains []*cache.FPDomain) []*cache.FPDomain {
	out := make([]*cache.FPDomain, 0, len(domains))
	for _, d := range domains {
		if d.State != "off" {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].MountID < out[j].MountID
	})
	return out
}

// freeWritableMountIDs is the set of mount IDs writable
// without Pro entitlement: the first freeFPMountLimit
// enabled mounts in ranking order.
func freeWritableMountIDs(domains []*cache.FPDomain) map[string]bool {
	ranked := rankEnabledFPDomains(domains)
	out := make(map[string]bool, freeFPMountLimit)
	for i, d := range ranked {
		if i >= freeFPMountLimit {
			break
		}
		out[d.MountID] = true
	}
	return out
}

// fpMountWritable reports whether writes through this
// mount's Finder domain are allowed right now: always
// when Pro-entitled, otherwise only inside the free
// first-3. Injected into fpapi as Deps.MountWritable by
// both the desktop-embedded runtime and the resident
// helper (same fpRuntime construction; see the helper
// limitation in the file header). A DB read failure fails
// closed for unentitled users — refusing a write beats
// silently ungating it.
func (a *App) fpMountWritable(mountID string) bool {
	if ProEntitled() {
		return true
	}
	if a.DB == nil {
		return false
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return false
	}
	return freeWritableMountIDs(domains)[mountID]
}

// checkFPEnableAllowed gates turning a mount's Finder
// switch on: entitled = unlimited; otherwise the mount
// may join only while fewer than freeFPMountLimit other
// mounts are enabled. Re-enabling an already-enabled
// mount is never blocked (it occupies its existing slot).
// A nil DB defers to the caller's later initialisation
// error instead of masking it with a gate message.
func (a *App) checkFPEnableAllowed(mountID string) error {
	if ProEntitled() || a.DB == nil {
		return nil
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return err
	}
	enabled := 0
	for _, d := range domains {
		if d.State == "off" {
			continue
		}
		if d.MountID == mountID {
			return nil
		}
		enabled++
	}
	if enabled >= freeFPMountLimit {
		return fmt.Errorf("免费版可挂载 %d 个网盘（可读写），已开启 %d 个；关闭一个，或到设置 → Pro 升级 Pro 后不限挂载",
			freeFPMountLimit, enabled)
	}
	return nil
}
