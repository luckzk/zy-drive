// SPDX-License-Identifier: MPL-2.0
package app

// contentcache.go — Settings surface for the mount content
// cache (internal/fpapi/contentcache.go): usage per drive,
// clear, trim-on-shrink, and the vault-path feed that keeps
// vault content out of the plaintext cache.
//
// The cache lives under the FP staging root, which the
// resident helper may own while the desktop only reads it
// here. Usage sums every staging candidate that actually
// holds a content-cache directory (a root switch can leave
// a previous root's cache behind; reporting only the live
// root would understate what is on disk), and clear wipes
// all of them.

import (
	"github.com/luckzk/zy-drive/internal/fpapi"
)

// ContentCacheInfo mirrors PreviewCacheInfo for Settings,
// plus the per-drive breakdown (cache is stored one
// directory per FP domain).
type ContentCacheInfo struct {
	SizeBytes int64               `json:"sizeBytes"`
	FileCount int                 `json:"fileCount"`
	LimitMB   int                 `json:"limitMB"`
	Drives    []ContentCacheDrive `json:"drives,omitempty"`
}

// ContentCacheDrive is one drive's cache usage. Name is
// the mount display name; a domain whose mount is gone
// reads as a removed-drive leftover instead of vanishing
// from the accounting.
type ContentCacheDrive struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	FileCount int    `json:"fileCount"`
}

// ContentCacheInfo reports the mount content cache as it
// stands on disk, for Settings → 缓存.
func (a *App) ContentCacheInfo() (*ContentCacheInfo, error) {
	info := &ContentCacheInfo{LimitMB: fpapi.DefaultContentCacheLimitMB}
	if s, err := a.GetSettings(); err == nil && s.ContentCacheLimitMB > 0 {
		info.LimitMB = s.ContentCacheLimitMB
	}
	names := map[string]string{} // domainID -> mount display name
	if a.DB != nil {
		if domains, err := a.DB.ListFPDomains(); err == nil {
			for _, d := range domains {
				names[d.DomainID] = d.DisplayName
			}
		}
	}
	byDomain := map[string]ContentCacheDrive{}
	var order []string
	for _, root := range fpStagingCandidates() {
		for _, u := range fpapi.ContentCacheUsage(root) {
			d, ok := byDomain[u.DomainID]
			if !ok {
				name := names[u.DomainID]
				if name == "" {
					name = "已移除网盘的残留缓存"
				}
				d = ContentCacheDrive{Name: name}
				order = append(order, u.DomainID)
			}
			d.SizeBytes += u.SizeBytes
			d.FileCount += u.FileCount
			byDomain[u.DomainID] = d
			info.SizeBytes += u.SizeBytes
			info.FileCount += u.FileCount
		}
	}
	for _, id := range order {
		info.Drives = append(info.Drives, byDomain[id])
	}
	return info, nil
}

// ClearContentCache wipes every cached mount copy. Cloud
// originals are untouched; the next open re-downloads.
func (a *App) ClearContentCache() (*ContentCacheInfo, error) {
	for _, root := range fpStagingCandidates() {
		_ = fpapi.ClearContentCache(root)
	}
	return a.ContentCacheInfo()
}

// trimContentCache applies a (possibly shrunken) limit to
// every staging candidate right away.
func (a *App) trimContentCache(limitMB int) {
	for _, root := range fpStagingCandidates() {
		fpapi.TrimContentCache(root, int64(limitMB)<<20, "")
	}
}

// removeContentCacheForDomain drops one domain's cache
// from every staging candidate (mount removed).
func removeContentCacheForDomain(domainID string) {
	for _, root := range fpStagingCandidates() {
		fpapi.RemoveContentCacheDomain(root, domainID)
	}
}

// fpVaultPaths feeds fpapi.Deps.VaultPaths: registered
// vault folder refs on one mount, so vault content never
// enters the plaintext content cache.
func (a *App) fpVaultPaths(mountID string) []string {
	if a.DB == nil {
		return nil
	}
	rows, err := a.DB.ListVaults()
	if err != nil {
		return nil
	}
	var out []string
	for _, r := range rows {
		if r.MountID == mountID {
			out = append(out, r.Path)
		}
	}
	return out
}

// invalidateContentCache drops cached mount copies after a
// desktop-side write, so Finder never opens the pre-write
// bytes while waiting for the change feed. Embedded runtime
// gets generation bump; helper-owned cache files are removed
// from every staging candidate.
func (a *App) invalidateContentCache(mountID string, refs ...string) {
	if a == nil || mountID == "" || len(refs) == 0 {
		return
	}
	a.fpMu.Lock()
	rt := a.fp
	a.fpMu.Unlock()
	if rt != nil && rt.server != nil {
		rt.server.InvalidateContentForDesktopChange(mountID, refs, nil)
	}
	for _, root := range fpStagingCandidates() {
		fpapi.DropContentCacheForRefs(root, mountID, refs, nil)
	}
}
func (a *App) invalidateContentCacheMount(mountID string) {
	if a == nil || mountID == "" {
		return
	}
	for _, root := range fpStagingCandidates() {
		fpapi.DropContentCacheForMount(root, mountID)
	}
}
