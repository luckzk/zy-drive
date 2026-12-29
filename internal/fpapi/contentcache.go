// SPDX-License-Identifier: MPL-2.0
package fpapi

// contentcache.go — mount content cache + small-file
// prefetch (2026-12-29 backend optimisation batch).
//
// Until now opening a mounted folder only warmed directory
// metadata (dircache.go / prefetch.go); file bytes were
// downloaded on first open and thrown away after
// materialisation, so every re-open of a small file paid
// the full cloud latency chain again (stat + download
// address + connect + body). Two pieces fix that:
//
//   - Content cache: materialised / prefetched / just-saved
//     copies are kept under
//     StagingRoot/content-cache/<domainId>/<itemId>.bin
//     with a JSON fingerprint sidecar (size / modTime /
//     hash / version at store time). A download whose item
//     row still matches the fingerprint is served from the
//     cache — no provider call at all. Any comparable
//     fingerprint field that moved (version, hash, size,
//     modTime) invalidates the entry, and a remote change
//     entry drops it outright: the cache must never hand
//     back a stale version. Total size is capped (default
//     1 GB, Settings → 缓存） with LRU eviction by last
//     access (the .bin mtime, touched on every hit).
//   - Small-file prefetch: enumerating a folder in Finder
//     queues its small files (default ≤1 MB, ≤32 MB and
//     ≤200 files per folder) for background download into
//     the cache, so the first open is already a hit.
//     Background directory prefetch never triggers it —
//     only a folder the user actually opened — otherwise
//     mounting a drive would download every small file in
//     the whole tree. It runs at most 2 wide globally and
//     1 per drive, yields while any user download is in
//     flight, and pauses on battery / provider backoff
//     under exactly the directory-prefetch rules.
//
// Freshness rests on the item row plus the change feed
// that maintains it, so a hit is refused (degraded to a
// re-download, entry kept) when the feed is unhealthy and
// the copy is older than contentCacheUnhealthyMaxAge — a
// dead feed must not serve a weeks-old version forever.
// Desktop-side writes that bypass fpapi invalidate through
// DropContentCacheForRefs / Server.
// InvalidateContentForDesktopChange (the app layer calls
// them after its own cloud writes); change entries with a
// non-"fp" origin (remote / sync / ui) drop entries here
// too, including entries whose item row is unknown.
//
// Vault content never enters the plaintext cache: items
// under a registered vault folder (Deps.VaultPaths, by ref
// prefix or reconstructed display path), the vault header
// file itself, and items whose ancestry cannot be fully
// reconstructed (so vault membership cannot be ruled out)
// are all excluded. Native Google documents are not
// prefetched (their enumerated size is not the export
// size), but a materialised export is cached keyed by its
// revision like any other file.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// Settings keys (shared with internal/app/settings.go; the
// helper process reads them straight from the DB so a
// Settings change applies without a restart).
const (
	SettingContentPrefetchEnabled     = "fp.content_prefetch_enabled"
	SettingContentPrefetchThresholdKB = "fp.content_prefetch_threshold_kb"
	SettingContentCacheLimitMB        = "fp.content_cache_limit_mb"
)

// Defaults + bounds. The per-folder caps bound the traffic
// one folder-open can cause: 32 MB is ~32 worst-case 1 MB
// files, enough to warm a document folder without turning
// a glance into a bulk download; 200 files bounds the
// request count when the folder holds thousands of tiny
// files. The 1 GB cache matches the gallery thumbnail
// cache default.
const (
	DefaultContentPrefetchThresholdKB = 1024
	DefaultContentCacheLimitMB        = 1024
	contentPrefetchFolderMaxFiles     = 200
	contentPrefetchQueueMax           = 512
	contentPrefetchWorkers            = 2
	// Copies at or below this size are stored synchronously
	// on the download/upload completion path; larger ones
	// copy in the background (download) or are skipped
	// (upload staging may be a hardlink to the user's
	// editable copy, so it is always copied, never linked,
	// and a huge synchronous copy would delay the save
	// completion Finder is waiting on).
	contentStoreSyncMaxBytes = 64 << 20
)

// contentPrefetchFolderMaxBytes is a var so tests can
// shrink the per-folder cap without allocating 32 MB.
var contentPrefetchFolderMaxBytes int64 = 32 << 20

type contentCacheConfig struct {
	enabled   bool
	threshold int64 // bytes
	limit     int64 // bytes
}

func defaultContentCacheConfig() contentCacheConfig {
	return contentCacheConfig{
		enabled:   true,
		threshold: DefaultContentPrefetchThresholdKB << 10,
		limit:     DefaultContentCacheLimitMB << 20,
	}
}

// contentConfig reads the settings rows (cached 5s: the
// enumeration path asks per folder-open, and a Settings
// change should apply promptly without a DB hit per file).
func (s *Server) contentConfig() contentCacheConfig {
	c := s.content
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if time.Since(c.cfgAt) < 5*time.Second && !c.cfgAt.IsZero() {
		return c.cfg
	}
	cfg := defaultContentCacheConfig()
	if s.deps.DB != nil {
		if v, ok, _ := s.deps.DB.GetSetting(SettingContentPrefetchEnabled); ok {
			cfg.enabled = v == "1"
		}
		if v, ok, _ := s.deps.DB.GetSetting(SettingContentPrefetchThresholdKB); ok {
			if n, err := strconv.Atoi(v); err == nil {
				switch n {
				case 256, 512, 1024, 2048, 5120:
					cfg.threshold = int64(n) << 10
				}
			}
		}
		if v, ok, _ := s.deps.DB.GetSetting(SettingContentCacheLimitMB); ok {
			if n, err := strconv.Atoi(v); err == nil {
				switch n {
				case 256, 512, 1024, 2048, 5120:
					cfg.limit = int64(n) << 20
				}
			}
		}
	}
	c.cfg, c.cfgAt = cfg, time.Now()
	return cfg
}

// contentMeta is the fingerprint sidecar. NodeSize is the
// provider-reported size at store time (0 for native
// exports); Bytes is the cached file's real length.
type contentMeta struct {
	ItemID   string `json:"itemId"`
	MountID  string `json:"mountId"`
	StableID string `json:"stableId,omitempty"`
	Ref      string `json:"ref"`
	// Bin is the basename of the bytes file this sidecar
	// points at. Stores write a fresh uniquely-named bin
	// and atomically rename the sidecar over the old one,
	// so a concurrent lookup never sees new bytes under an
	// old fingerprint (or the reverse) and never drops a
	// just-stored entry mistaking it for a mismatch.
	// Empty = legacy "<itemId>.bin".
	Bin      string `json:"bin,omitempty"`
	Bytes    int64  `json:"bytes"`
	NodeSize int64  `json:"nodeSize"`
	ModTime  string `json:"modTime,omitempty"`
	Hash     string `json:"hash,omitempty"`
	HashKind string `json:"hashKind,omitempty"`
	Version  string `json:"version,omitempty"`
	StoredAt int64  `json:"storedAt"`
}

// fingerprintMatches reports whether the cached copy is
// provably the item's current version. Every comparable
// field must agree, and at least one field must be
// comparable — with nothing to compare, the copy is not
// trusted (a stale hit is worse than a re-download).
func (m *contentMeta) fingerprintMatches(it *cache.FPItem) bool {
	comparable := false
	if m.Version != "" && it.Version != "" {
		comparable = true
		if m.Version != it.Version {
			return false
		}
	}
	if m.Hash != "" && it.Hash != "" {
		comparable = true
		if !strings.EqualFold(m.Hash, it.Hash) {
			return false
		}
	}
	if m.ModTime != "" && it.ModTime != "" {
		comparable = true
		if m.ModTime != it.ModTime {
			return false
		}
	}
	if m.NodeSize > 0 && it.Size > 0 {
		comparable = true
		if m.NodeSize != it.Size {
			return false
		}
	}
	return comparable
}

// nodeFingerprintComparable reports whether a node carries
// at least one field a later lookup can compare against
// the item row. Storing bytes with no comparable
// fingerprint is pure plaintext retention: lookup would
// (correctly) never trust them.
func nodeFingerprintComparable(node domain.Node) bool {
	return node.Version != "" || node.Hash != "" ||
		!node.ModTime.IsZero() || node.Size > 0
}

// fingerprintConflicts reports whether node's fingerprint
// provably disagrees with the item row's current one —
// the row has moved to another version since the bytes
// were obtained, so storing them would resurrect a stale
// copy under a fingerprint lookup might still match if
// the row later regresses.
func fingerprintConflicts(it *cache.FPItem, node domain.Node) bool {
	if it.Version != "" && node.Version != "" && it.Version != node.Version {
		return true
	}
	if it.Hash != "" && node.Hash != "" && !strings.EqualFold(it.Hash, node.Hash) {
		return true
	}
	if it.Size > 0 && node.Size > 0 && it.Size != node.Size {
		return true
	}
	if it.ModTime != "" && !node.ModTime.IsZero() &&
		it.ModTime != node.ModTime.UTC().Format(time.RFC3339) {
		return true
	}
	return false
}

// itemFingerprintMoved reports whether the row's
// fingerprint changed between two snapshots (a feed /
// listing update landed while bytes were in flight).
func itemFingerprintMoved(a, b *cache.FPItem) bool {
	return a.Version != b.Version || a.Hash != b.Hash ||
		a.Size != b.Size || a.ModTime != b.ModTime
}

func (s *Server) contentCacheDir(domainID string) string {
	return filepath.Join(s.deps.StagingRoot, "content-cache", domainID)
}

func (s *Server) contentCachePaths(domainID, itemID string) (bin, meta string) {
	dir := s.contentCacheDir(domainID)
	return filepath.Join(dir, itemID+".bin"), filepath.Join(dir, itemID+".json")
}

// contentCacheUnhealthyMaxAge bounds how old a cached
// copy may be and still serve a hit while the change feed
// is unhealthy (backing off, or no discoverer running):
// the row the fingerprint is checked against may itself
// be stale then, so an old copy degrades to a re-download
// instead of being served indefinitely. The entry is
// kept — if the feed recovers and no change invalidated
// it, hits resume. A var so tests can shrink it.
var contentCacheUnhealthyMaxAge = 90 * time.Second

// feedHealthy reports whether the change feed can be
// trusted to have maintained the item rows. No feed wired
// (tests / embedded use) counts as healthy: the caller
// opted out of the channel, and fingerprint checks still
// apply.
func (s *Server) feedHealthy(mountID string) bool {
	if s.deps.Feed == nil {
		return true
	}
	return s.deps.Feed.Running(mountID) && !s.deps.Feed.BackingOff(mountID)
}

// lockContentEntry serialises lookup / store / drop of
// one cache entry in-process. Entries are refcounted and
// deleted on release, like uploadLocks.
func (s *Server) lockContentEntry(domainID, itemID string) func() {
	c := s.content
	key := domainID + "\x00" + itemID
	c.entryMu.Lock()
	if c.entryLocks == nil {
		c.entryLocks = map[string]*uploadLockEntry{}
	}
	e := c.entryLocks[key]
	if e == nil {
		e = &uploadLockEntry{}
		c.entryLocks[key] = e
	}
	e.refs++
	c.entryMu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		c.entryMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(c.entryLocks, key)
		}
		c.entryMu.Unlock()
	}
}

// contentGeneration is the entry's invalidation counter.
// A download / prefetch / save captures it before the
// bytes are obtained and passes it to the store: if an
// invalidation (remote change, desktop write, vault move,
// delete) landed in between, the store is skipped instead
// of resurrecting the entry the invalidation just dropped.
func (s *Server) contentGeneration(domainID, itemID string) uint64 {
	c := s.content
	c.entryMu.Lock()
	defer c.entryMu.Unlock()
	return c.gens[domainID+"\x00"+itemID].gen
}

func (s *Server) bumpContentGeneration(domainID, itemID string) {
	c := s.content
	c.entryMu.Lock()
	defer c.entryMu.Unlock()
	if c.gens == nil {
		c.gens = map[string]contentGenEntry{}
	}
	key := domainID + "\x00" + itemID
	e := c.gens[key]
	e.gen++
	e.at = time.Now()
	c.gens[key] = e
	// Bound the map: generations only matter to stores
	// already in flight, so hour-old entries can go.
	if len(c.gens) > 4096 {
		cutoff := time.Now().Add(-time.Hour)
		for k, v := range c.gens {
			if v.at.Before(cutoff) {
				delete(c.gens, k)
			}
		}
	}
}

type contentGenEntry struct {
	gen uint64
	at  time.Time
}

// readContentMeta loads one sidecar; ok=false when absent
// or unparseable.
func readContentMeta(metaPath string) (*contentMeta, bool) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, false
	}
	var m contentMeta
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	return &m, true
}

// binPath resolves the bytes file a sidecar points at,
// refusing names that escape the domain directory.
func (m *contentMeta) binPath(dir, itemID string) (string, bool) {
	name := m.Bin
	if name == "" {
		name = itemID + ".bin"
	}
	if name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		return "", false
	}
	return filepath.Join(dir, name), true
}

// contentCacheLookup returns the cached file path when a
// provably-current copy exists. A fingerprint mismatch
// drops the entry on the spot (the cloud moved on). This
// is the existence check for prefetch queueing; serving a
// user download goes through contentCacheLookupHit,
// which additionally enforces vault exclusion and feed
// health.
func (s *Server) contentCacheLookup(dom *cache.FPDomain, it *cache.FPItem) (string, *contentMeta, bool) {
	return s.contentCacheLookupMode(dom, it, false)
}

// contentCacheLookupHit is the download-hit check: vault
// content is never served from (or left in) the plaintext
// cache even if it entered before the vault was
// registered or the file was moved into one, and an
// unhealthy change feed degrades old copies to a
// re-download rather than serving a possibly-stale
// version indefinitely.
func (s *Server) contentCacheLookupHit(dom *cache.FPDomain, it *cache.FPItem) (string, *contentMeta, bool) {
	return s.contentCacheLookupMode(dom, it, true)
}

func (s *Server) contentCacheLookupMode(dom *cache.FPDomain, it *cache.FPItem, hit bool) (string, *contentMeta, bool) {
	unlock := s.lockContentEntry(dom.DomainID, it.ItemID)
	defer unlock()
	return s.lookupLocked(dom, it, hit)
}

// lookupLocked is the lookup for a caller already holding
// the entry lock (contentCacheLookupOpen opens the bin
// under the same lock).
func (s *Server) lookupLocked(dom *cache.FPDomain, it *cache.FPItem, hit bool) (string, *contentMeta, bool) {
	dir := s.contentCacheDir(dom.DomainID)
	_, metaPath := s.contentCachePaths(dom.DomainID, it.ItemID)
	m, ok := readContentMeta(metaPath)
	if !ok {
		if _, err := os.Stat(metaPath); err == nil {
			s.dropContentCacheEntryLocked(dom.DomainID, it.ItemID)
		}
		return "", nil, false
	}
	if hit && s.vaultExcluded(dom, it) {
		s.dropContentCacheEntryLocked(dom.DomainID, it.ItemID)
		log.Printf("[fp-content] mount=%q result=invalidated reason=vault", dom.DisplayName)
		return "", nil, false
	}
	if !m.fingerprintMatches(it) {
		s.dropContentCacheEntryLocked(dom.DomainID, it.ItemID)
		log.Printf("[fp-content] mount=%q result=invalidated reason=fingerprint", dom.DisplayName)
		return "", nil, false
	}
	bin, ok := m.binPath(dir, it.ItemID)
	if !ok {
		s.dropContentCacheEntryLocked(dom.DomainID, it.ItemID)
		return "", nil, false
	}
	st, err := os.Stat(bin)
	if err != nil || st.Size() != m.Bytes {
		s.dropContentCacheEntryLocked(dom.DomainID, it.ItemID)
		return "", nil, false
	}
	if hit && !s.feedHealthy(dom.MountID) &&
		time.Since(time.Unix(m.StoredAt, 0)) > contentCacheUnhealthyMaxAge {
		// Degrade, don't drop: the copy may still be
		// current, but the row it matched may be stale
		// while the feed is down. Re-download proves the
		// version; the entry survives for when the feed
		// recovers (a real change will invalidate it).
		log.Printf("[fp-content] mount=%q result=degraded reason=feed-unhealthy age=%s",
			dom.DisplayName, time.Since(time.Unix(m.StoredAt, 0)).Round(time.Second))
		return "", nil, false
	}
	return bin, m, true
}

// contentCacheLookupOpen is the hit check plus an open
// file handle, taken under the entry lock: a store /
// drop / trim landing after the lookup cannot swap or
// delete the bytes the caller is about to copy (the open
// fd pins the inode), so the copied bytes always match
// the returned fingerprint.
func (s *Server) contentCacheLookupOpen(dom *cache.FPDomain, it *cache.FPItem) (*os.File, *contentMeta, bool) {
	unlock := s.lockContentEntry(dom.DomainID, it.ItemID)
	defer unlock()
	bin, m, ok := s.lookupLocked(dom, it, true)
	if !ok {
		return nil, nil, false
	}
	f, err := os.Open(bin)
	if err != nil {
		return nil, nil, false
	}
	return f, m, true
}

func (s *Server) dropContentCacheEntry(domainID, itemID string) {
	unlock := s.lockContentEntry(domainID, itemID)
	defer unlock()
	s.dropContentCacheEntryLocked(domainID, itemID)
}

// dropContentCacheEntryLocked removes sidecar first (so a
// concurrent cross-process lookup stops trusting the
// entry before the bytes go), then the bytes it pointed
// at plus any legacy bin, and bumps the generation so an
// in-flight store cannot resurrect it.
func (s *Server) dropContentCacheEntryLocked(domainID, itemID string) {
	dir := s.contentCacheDir(domainID)
	legacyBin, metaPath := s.contentCachePaths(domainID, itemID)
	m, _ := readContentMeta(metaPath)
	_ = os.Remove(metaPath)
	if m != nil {
		if bin, ok := m.binPath(dir, itemID); ok {
			_ = os.Remove(bin)
		}
	}
	_ = os.Remove(legacyBin)
	s.bumpContentGeneration(domainID, itemID)
}

// vaultList returns the registered vault folder refs on
// one mount from both sources: the app callback and the
// vaults table directly. The table read is what makes
// the check fail-closed — the callback signature cannot
// report an error (the app returns nil on a failed list,
// indistinguishable from "no vaults"), so a table error
// here is returned and the caller excludes the item.
func (s *Server) vaultList(dom *cache.FPDomain) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		if v = strings.Trim(v, "/"); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if s.deps.VaultPaths != nil {
		for _, v := range s.deps.VaultPaths(dom.MountID) {
			add(v)
		}
	}
	if s.deps.DB != nil {
		rows, err := s.deps.DB.ListVaults()
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.MountID == dom.MountID {
				add(r.Path)
			}
		}
	}
	return out, nil
}

// vaultExcluded reports whether the item must stay out of
// the plaintext cache. Fail-closed on every uncertainty:
// the vault list cannot be read, or the item's parent
// chain cannot be reconstructed to the root (vault
// membership cannot be ruled out for it).
func (s *Server) vaultExcluded(dom *cache.FPDomain, it *cache.FPItem) bool {
	vaults, err := s.vaultList(dom)
	return s.vaultExcludedWith(dom, it, vaults, err, nil)
}

// vaultExcludedWith is vaultExcluded against a pre-fetched
// vault list (batch callers fetch once per folder instead
// of once per file) with a shared ancestor-row cache.
func (s *Server) vaultExcludedWith(dom *cache.FPDomain, it *cache.FPItem, vaults []string, listErr error, parents map[string]*cache.FPItem) bool {
	if it.Name == "zy-vault.json" {
		return true
	}
	if listErr != nil {
		return true
	}
	if len(vaults) == 0 {
		return false
	}
	// Reconstruct the display path; every ancestor row must
	// be known.
	parts := []string{it.Name}
	seen := map[string]bool{it.ItemID: true}
	for cur := it; ; {
		parentID := cache.NormalizeFPParentID(dom.DomainID, cur.ParentID)
		if parentID == "" {
			break
		}
		if seen[parentID] {
			return true
		}
		seen[parentID] = true
		parent, cached := parents[parentID]
		if !cached {
			var err error
			parent, err = s.deps.DB.FPItemByID(dom.DomainID, parentID)
			if err != nil {
				parent = nil
			}
			if parents != nil {
				parents[parentID] = parent
			}
		}
		if parent == nil {
			return true
		}
		parts = append([]string{parent.Name}, parts...)
		cur = parent
	}
	displayPath := strings.Join(parts, "/")
	ref := strings.Trim(it.Ref, "/")
	for _, v := range vaults {
		if displayPath == v || strings.HasPrefix(displayPath, v+"/") ||
			ref == v || strings.HasPrefix(ref, v+"/") {
			return true
		}
	}
	return false
}

// dropContentForVaultMove drops the plaintext copies of an
// item (and, for a folder, its known descendants) when a
// rename/move may have carried it into a vault — or out
// of one, or renamed the vault folder itself so the
// registered path no longer matches. Called with the
// pre-rename row (wasVault) and again after the row is
// updated; either side being vault-excluded drops the
// copies immediately instead of leaving plaintext on disk
// until the next hit happens to notice.
func (s *Server) dropContentForVaultMove(dom *cache.FPDomain, it *cache.FPItem, wasVault bool) {
	if !wasVault && !s.vaultExcluded(dom, it) {
		return
	}
	s.dropContentTree(dom, it)
}

// dropContentTree drops an item's cached copy and, for a
// folder, every known descendant's.
func (s *Server) dropContentTree(dom *cache.FPDomain, it *cache.FPItem) {
	s.dropContentCacheEntry(dom.DomainID, it.ItemID)
	for _, child := range s.contentDescendants(dom, it) {
		s.dropContentCacheEntry(dom.DomainID, child.ItemID)
	}
}

// contentDescendants returns known descendants of a
// folder by parent chain (ID-ref drives) or ref prefix
// (path-ref drives).
func (s *Server) contentDescendants(dom *cache.FPDomain, it *cache.FPItem) []*cache.FPItem {
	if !it.IsDir {
		return nil
	}
	known, err := s.deps.DB.FPKnownItems(dom.DomainID)
	if err != nil {
		return nil
	}
	byParent := map[string][]*cache.FPItem{}
	for _, k := range known {
		byParent[k.ParentID] = append(byParent[k.ParentID], k)
	}
	seen := map[string]bool{it.ItemID: true}
	var out []*cache.FPItem
	queue := []*cache.FPItem{it}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range byParent[cur.ItemID] {
			if seen[child.ItemID] {
				continue
			}
			seen[child.ItemID] = true
			out = append(out, child)
			queue = append(queue, child)
		}
	}
	refPrefix := strings.Trim(it.Ref, "/")
	if refPrefix != "" {
		for _, k := range known {
			if seen[k.ItemID] {
				continue
			}
			if r := strings.Trim(k.Ref, "/"); r == refPrefix ||
				strings.HasPrefix(r, refPrefix+"/") {
				out = append(out, k)
			}
		}
	}
	return out
}

// refreshContentMetaRefs rewrites sidecar ref/stableID
// after a rename/move so desktop-write invalidation by
// the new ref still finds the entry. Fingerprint and
// bytes are untouched.
func (s *Server) refreshContentMetaRefs(dom *cache.FPDomain, items []*cache.FPItem) {
	for _, it := range items {
		unlock := s.lockContentEntry(dom.DomainID, it.ItemID)
		_, metaPath := s.contentCachePaths(dom.DomainID, it.ItemID)
		if m, ok := readContentMeta(metaPath); ok &&
			(m.Ref != it.Ref || m.StableID != it.StableID) {
			m.Ref, m.StableID = it.Ref, it.StableID
			if raw, err := json.Marshal(m); err == nil {
				dir := s.contentCacheDir(dom.DomainID)
				if tmp, terr := os.CreateTemp(dir, ".meta-*"); terr == nil {
					tmpPath := tmp.Name()
					_, werr := tmp.Write(raw)
					_ = tmp.Close()
					if werr != nil || os.Rename(tmpPath, metaPath) != nil {
						_ = os.Remove(tmpPath)
					}
				}
			}
		}
		unlock()
	}
}

// storeContentFileGen is storeContentFile with the
// invalidation generation captured before the bytes were
// obtained. The store is refused (tmp removed) when:
// the item is vault-excluded now, the fingerprint has
// nothing a lookup could compare, the item row has moved
// to a different version than the bytes, the row is
// deleted, or an invalidation landed while the bytes
// were in flight. Bytes with no trustworthy version must
// not enter the cache under any fingerprint.
func (s *Server) storeContentFileGen(dom *cache.FPDomain, it *cache.FPItem, node domain.Node, tmpPath string, gen uint64, checkGen bool) {
	cfg := s.contentConfig()
	st, err := os.Stat(tmpPath)
	if err != nil {
		return
	}
	refuse := func() { _ = os.Remove(tmpPath) }
	if st.Size() > cfg.limit || !nodeFingerprintComparable(node) {
		refuse()
		return
	}
	// Re-read the row: it is the lookup's reference, and
	// it may have moved (feed, listing, rename into a
	// vault) while the bytes were in flight.
	row := it
	if fresh, ferr := s.deps.DB.FPItemByID(dom.DomainID, it.ItemID); ferr == nil && fresh != nil {
		row = fresh
	}
	if row.Deleted || s.vaultExcluded(dom, row) ||
		fingerprintConflicts(row, node) {
		refuse()
		return
	}
	dir := s.contentCacheDir(dom.DomainID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		refuse()
		return
	}
	unlock := s.lockContentEntry(dom.DomainID, it.ItemID)
	if checkGen && s.contentGeneration(dom.DomainID, it.ItemID) != gen {
		unlock()
		refuse()
		return
	}
	_, metaPath := s.contentCachePaths(dom.DomainID, it.ItemID)
	old, _ := readContentMeta(metaPath)
	// Fresh bin name per store; the sidecar rename is the
	// atomic commit point.
	binName := fmt.Sprintf("%s.%d.bin", it.ItemID, time.Now().UnixNano())
	bin := filepath.Join(dir, binName)
	m := contentMeta{
		ItemID: it.ItemID, MountID: dom.MountID, StableID: row.StableID,
		Ref: row.Ref, Bin: binName,
		Bytes: st.Size(), NodeSize: node.Size,
		Hash: node.Hash, HashKind: node.HashKind, Version: node.Version,
		StoredAt: time.Now().Unix(),
	}
	if !node.ModTime.IsZero() {
		m.ModTime = node.ModTime.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(m)
	if err := os.Rename(tmpPath, bin); err != nil {
		unlock()
		refuse()
		return
	}
	metaTmp, err := os.CreateTemp(dir, ".meta-*")
	if err != nil {
		_ = os.Remove(bin)
		unlock()
		return
	}
	metaTmpPath := metaTmp.Name()
	_, werr := metaTmp.Write(raw)
	_ = metaTmp.Close()
	if werr != nil || os.Rename(metaTmpPath, metaPath) != nil {
		_ = os.Remove(metaTmpPath)
		_ = os.Remove(bin)
		unlock()
		return
	}
	now := time.Now()
	_ = os.Chtimes(bin, now, now)
	if old != nil {
		if oldBin, ok := old.binPath(dir, it.ItemID); ok && oldBin != bin {
			_ = os.Remove(oldBin)
		}
	}
	unlock()
	TrimContentCache(s.deps.StagingRoot, cfg.limit, bin)
}

// storeContentCopy copies srcPath into the cache (never a
// hardlink: upload staging can share an inode with the
// user's editable materialised copy, and a cache entry
// must be immutable once fingerprinted).
func (s *Server) storeContentCopy(dom *cache.FPDomain, it *cache.FPItem, node domain.Node, srcPath string) {
	s.storeContentCopyGen(dom, it, node, srcPath, 0, false)
}

func (s *Server) storeContentCopyGen(dom *cache.FPDomain, it *cache.FPItem, node domain.Node, srcPath string, gen uint64, checkGen bool) {
	if s.vaultExcluded(dom, it) {
		return
	}
	dir := s.contentCacheDir(dom.DomainID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".store-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	src, err := os.Open(srcPath)
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	_, copyErr := io.Copy(tmp, src)
	_ = src.Close()
	_ = tmp.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	s.storeContentFileGen(dom, it, node, tmpPath, gen, checkGen)
}

// --- usage / clear / trim (also used by Settings) ---

// ContentCacheDomainUsage is one drive's cache footprint.
type ContentCacheDomainUsage struct {
	DomainID  string
	SizeBytes int64
	FileCount int
}

// ContentCacheUsage walks StagingRoot/content-cache and
// reports per-domain usage. Missing root = empty cache.
func ContentCacheUsage(stagingRoot string) []ContentCacheDomainUsage {
	base := filepath.Join(stagingRoot, "content-cache")
	domains, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []ContentCacheDomainUsage
	for _, d := range domains {
		if !d.IsDir() {
			continue
		}
		u := ContentCacheDomainUsage{DomainID: d.Name()}
		files, _ := os.ReadDir(filepath.Join(base, d.Name()))
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".bin") {
				continue
			}
			if info, err := f.Info(); err == nil {
				u.SizeBytes += info.Size()
				u.FileCount++
			}
		}
		if u.FileCount > 0 {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DomainID < out[j].DomainID })
	return out
}

// ClearContentCache wipes every cached copy under one
// staging root. Cloud originals are untouched; the next
// open re-downloads.
func ClearContentCache(stagingRoot string) error {
	return os.RemoveAll(filepath.Join(stagingRoot, "content-cache"))
}

// RemoveContentCacheDomain drops one drive's cache (mount
// removed / FP reset).
func RemoveContentCacheDomain(stagingRoot, domainID string) {
	if domainID == "" || strings.ContainsAny(domainID, `/\`) {
		return
	}
	_ = os.RemoveAll(filepath.Join(stagingRoot, "content-cache", domainID))
}

// TrimContentCache evicts least-recently-accessed entries
// (bin mtime, touched on hit) until the total is at or
// below 90% of limitBytes. keepPath (the entry just
// stored) is never evicted by its own trim. Sidecars are
// removed before their bins so a concurrent lookup stops
// trusting an entry before its bytes disappear; bins no
// sidecar points at (a store that died between bin and
// sidecar rename, or a superseded store) are orphans and
// go first once they are an hour old, or immediately
// when the cache is over its limit. Orphan temps older
// than an hour are swept too.
func TrimContentCache(stagingRoot string, limitBytes int64, keepPath string) {
	if limitBytes <= 0 {
		return
	}
	base := filepath.Join(stagingRoot, "content-cache")
	domains, err := os.ReadDir(base)
	if err != nil {
		return
	}
	type entry struct {
		bin, meta string
		size      int64
		mtime     time.Time
		orphan    bool
	}
	var entries []entry
	var total int64
	for _, d := range domains {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(base, d.Name())
		files, _ := os.ReadDir(dir)
		// Map bin basename -> sidecar path from the
		// sidecars themselves (bin names are unique per
		// store; legacy sidecars point at <itemId>.bin).
		metaForBin := map[string]string{}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			metaPath := filepath.Join(dir, f.Name())
			m, ok := readContentMeta(metaPath)
			if !ok {
				continue
			}
			itemID := strings.TrimSuffix(f.Name(), ".json")
			if bin, ok := m.binPath(dir, itemID); ok {
				metaForBin[filepath.Base(bin)] = metaPath
			}
		}
		for _, f := range files {
			p := filepath.Join(dir, f.Name())
			info, err := f.Info()
			if err != nil {
				continue
			}
			switch {
			case strings.HasSuffix(f.Name(), ".bin"):
				meta, referenced := metaForBin[f.Name()]
				entries = append(entries, entry{p, meta,
					info.Size(), info.ModTime(), !referenced})
				total += info.Size()
			case strings.HasPrefix(f.Name(), ".store-") ||
				strings.HasPrefix(f.Name(), ".prefetch-") ||
				strings.HasPrefix(f.Name(), ".meta-"):
				if time.Since(info.ModTime()) > time.Hour {
					_ = os.Remove(p)
				}
			}
		}
	}
	// Old orphans go even under the limit; young ones may
	// be a store in flight in another process.
	kept := entries[:0]
	for _, e := range entries {
		if e.orphan && e.bin != keepPath &&
			time.Since(e.mtime) > time.Hour {
			if os.Remove(e.bin) == nil {
				total -= e.size
			}
			continue
		}
		kept = append(kept, e)
	}
	entries = kept
	if total <= limitBytes {
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].orphan != entries[j].orphan {
			return entries[i].orphan // orphans first
		}
		return entries[i].mtime.Before(entries[j].mtime)
	})
	target := limitBytes * 9 / 10
	for _, e := range entries {
		if total <= target {
			break
		}
		if e.bin == keepPath {
			continue
		}
		if e.meta != "" {
			_ = os.Remove(e.meta)
		}
		if os.Remove(e.bin) == nil {
			total -= e.size
		}
	}
}

// DropContentCacheForRefs drops every cached copy on one
// mount whose sidecar names one of refs / stableIDs (a
// ref also matches everything under it, for folder
// writes), across every domain directory under the
// staging root. It is the invalidation entry point for
// desktop-side cloud writes that bypass fpapi — upload,
// rename, delete, sync, vault moves from the app layer —
// which otherwise leave the mount serving the pre-write
// copy until the change feed happens to name it. The app
// layer calls it (for every staging candidate) after its
// own writes; Server.InvalidateContentForDesktopChange
// is the in-process form. Returns how many entries went.
func DropContentCacheForRefs(stagingRoot, mountID string, refs, stableIDs []string) int {
	return len(dropContentCacheMatching(stagingRoot, mountID, refs, stableIDs, false))
}

// DropContentCacheForMount drops every cached copy on one
// mount (bulk desktop operations that cannot name the
// touched refs). Returns how many entries went.
func DropContentCacheForMount(stagingRoot, mountID string) int {
	return len(dropContentCacheMatching(stagingRoot, mountID, nil, nil, true))
}

// dropContentCacheMatching is the shared sidecar scan;
// it returns the "domainId\x00itemId" keys dropped so the
// in-process caller can bump generations and dequeue
// prefetches for them.
func dropContentCacheMatching(stagingRoot, mountID string, refs, stableIDs []string, all bool) []string {
	if mountID == "" || (!all && len(refs) == 0 && len(stableIDs) == 0) {
		return nil
	}
	refSet := map[string]bool{}
	for _, r := range refs {
		if r = strings.Trim(r, "/"); r != "" {
			refSet[r] = true
		}
	}
	stableSet := map[string]bool{}
	for _, id := range stableIDs {
		if id != "" {
			stableSet[id] = true
		}
	}
	base := filepath.Join(stagingRoot, "content-cache")
	domains, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var dropped []string
	for _, d := range domains {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(base, d.Name())
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			metaPath := filepath.Join(dir, f.Name())
			m, ok := readContentMeta(metaPath)
			if !ok || m.MountID != mountID {
				continue
			}
			match := all || stableSet[m.StableID]
			if !match {
				r := strings.Trim(m.Ref, "/")
				if refSet[r] {
					match = true
				} else {
					for prefix := range refSet {
						if strings.HasPrefix(r, prefix+"/") {
							match = true
							break
						}
					}
				}
			}
			if !match {
				continue
			}
			itemID := strings.TrimSuffix(f.Name(), ".json")
			_ = os.Remove(metaPath)
			if bin, ok := m.binPath(dir, itemID); ok {
				_ = os.Remove(bin)
			}
			_ = os.Remove(filepath.Join(dir, itemID+".bin"))
			dropped = append(dropped, d.Name()+"\x00"+itemID)
		}
	}
	return dropped
}

// InvalidateContentForDesktopChange is the in-process
// form of DropContentCacheForRefs: it also bumps the
// invalidation generations (an in-flight prefetch /
// download store cannot resurrect a dropped entry) and
// dequeues queued prefetches of the dropped items.
func (s *Server) InvalidateContentForDesktopChange(mountID string, refs, stableIDs []string) int {
	dropped := dropContentCacheMatching(s.deps.StagingRoot, mountID, refs, stableIDs, false)
	for _, key := range dropped {
		domainID, itemID, _ := strings.Cut(key, "\x00")
		s.bumpContentGeneration(domainID, itemID)
		s.content.dequeue(domainID, itemID)
	}
	if len(dropped) > 0 {
		log.Printf("[fp-content] result=invalidated reason=desktop-write entries=%d", len(dropped))
	}
	return len(dropped)
}

// --- small-file prefetch queue ---

type contentJob struct {
	domainID string
	mountID  string
	itemID   string
}

type contentCache struct {
	srv *Server

	cfgMu sync.Mutex
	cfg   contentCacheConfig
	cfgAt time.Time

	mu       sync.Mutex
	queue    []contentJob
	queued   map[string]bool
	inflight map[string]bool // domainID -> one running
	// scanPending/scanRerun coalesce the asynchronous
	// enumeration scans per folder (enqueueContentPrefetch).
	scanPending map[string]bool
	scanRerun   map[string]bool
	// entryMu guards entryLocks and gens (per-entry
	// store/lookup/drop serialisation + invalidation
	// generations).
	entryMu    sync.Mutex
	entryLocks map[string]*uploadLockEntry
	gens       map[string]contentGenEntry
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

func newContentCache(s *Server) *contentCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &contentCache{srv: s, queued: map[string]bool{},
		inflight:    map[string]bool{},
		scanPending: map[string]bool{}, scanRerun: map[string]bool{},
		entryLocks: map[string]*uploadLockEntry{},
		gens:       map[string]contentGenEntry{},
		ctx:        ctx, cancel: cancel}
}

func (c *contentCache) start() {
	c.wg.Add(contentPrefetchWorkers)
	for i := 0; i < contentPrefetchWorkers; i++ {
		go c.worker()
	}
}

func (c *contentCache) stop() {
	c.cancel()
	c.wg.Wait()
}

// dequeue removes a queued prefetch job (its entry was
// invalidated before it ran).
func (c *contentCache) dequeue(domainID, itemID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := domainID + "\x00" + itemID
	if !c.queued[key] {
		return
	}
	delete(c.queued, key)
	for i, job := range c.queue {
		if job.domainID == domainID && job.itemID == itemID {
			c.queue = append(c.queue[:i], c.queue[i+1:]...)
			break
		}
	}
}

// enqueueContentPrefetch queues a just-enumerated folder's
// small files. Called from handleChildren only (the user
// opened this folder). It must never block enumeration:
// the only work done inline is the in-memory size/dir
// filter over the already-listed items. The per-file
// cache lookups and vault checks (file reads + DB queries
// per file — seconds on a folder with thousands of small
// files) run in a coalesced background scan per folder:
// re-opening the folder while a scan is running marks it
// for one re-run instead of stacking scans.
func (s *Server) enqueueContentPrefetch(dom *cache.FPDomain, items []*cache.FPItem) {
	cfg := s.contentConfig()
	if !cfg.enabled {
		return
	}
	var cands []*cache.FPItem
	for _, it := range items {
		if it.IsDir || it.Deleted || isNativeMime(it.Mime) {
			continue
		}
		if it.Size <= 0 || it.Size > cfg.threshold {
			continue
		}
		cands = append(cands, it)
	}
	if len(cands) == 0 {
		return
	}
	c := s.content
	key := dom.DomainID + "\x00" + cands[0].ParentID
	c.mu.Lock()
	if c.scanPending[key] {
		c.scanRerun[key] = true
		c.mu.Unlock()
		return
	}
	c.scanPending[key] = true
	c.mu.Unlock()
	go func() {
		for {
			s.scanContentPrefetch(dom, cands)
			c.mu.Lock()
			if c.scanRerun[key] && c.ctx.Err() == nil {
				delete(c.scanRerun, key)
				c.mu.Unlock()
				continue
			}
			delete(c.scanPending, key)
			delete(c.scanRerun, key)
			c.mu.Unlock()
			return
		}
	}()
}

// scanContentPrefetch is the background half of
// enqueueContentPrefetch: vault exclusion (vault list and
// ancestor rows fetched once for the folder), cache
// existence, then queueing under the per-folder caps.
// The caps count every selected file — including ones
// already queued by an earlier open — so repeated opens
// or overlapping folders cannot walk past the file/byte
// budget a folder-open may cause; already-cached files
// are the only ones that do not count (they cause no
// traffic).
func (s *Server) scanContentPrefetch(dom *cache.FPDomain, cands []*cache.FPItem) {
	cfg := s.contentConfig()
	if !cfg.enabled {
		return
	}
	// Smallest first: the most files warmed per byte, and
	// the ones most likely to be opened next (documents,
	// configs) land before a near-threshold binary.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Size != cands[j].Size {
			return cands[i].Size < cands[j].Size
		}
		return cands[i].Name < cands[j].Name
	})
	vaults, vaultErr := s.vaultList(dom)
	parents := map[string]*cache.FPItem{}
	c := s.content
	var selected []*cache.FPItem
	var bytes int64
	for _, it := range cands {
		if s.content.ctx.Err() != nil {
			return
		}
		if len(selected) >= contentPrefetchFolderMaxFiles ||
			bytes+it.Size > contentPrefetchFolderMaxBytes {
			break
		}
		if s.vaultExcludedWith(dom, it, vaults, vaultErr, parents) {
			continue
		}
		if _, _, ok := s.contentCacheLookup(dom, it); ok {
			continue
		}
		selected = append(selected, it)
		bytes += it.Size
	}
	if len(selected) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	queued := 0
	var queuedBytes int64
	for _, it := range selected {
		key := dom.DomainID + "\x00" + it.ItemID
		if c.queued[key] {
			continue // counted against the folder caps above
		}
		if len(c.queue)+len(c.inflight) >= contentPrefetchQueueMax {
			break
		}
		c.queued[key] = true
		c.queue = append(c.queue, contentJob{dom.DomainID, dom.MountID, it.ItemID})
		queued++
		queuedBytes += it.Size
	}
	if queued > 0 {
		log.Printf("[fp-content] mount=%q prefetch queued=%d bytes=%d threshold=%d",
			dom.DisplayName, queued, queuedBytes, cfg.threshold)
	}
}

// runnableLocked mirrors the directory-prefetch pause
// rules (battery, provider backoff, feed backoff) plus
// yielding to user downloads: prefetch is the lowest
// priority traffic on the drive.
func (c *contentCache) runnableLocked(job contentJob) bool {
	if c.inflight[job.domainID] {
		return false
	}
	return c.yieldFree(job)
}

// yieldFree reports whether prefetch traffic may run at
// all right now (no user download, on AC, no provider /
// feed backoff). Checked before a job starts AND
// throughout its download: a user materialisation that
// begins mid-prefetch must not compete with background
// traffic for the whole file.
func (c *contentCache) yieldFree(job contentJob) bool {
	if c.srv.userDownloads.Load() > 0 {
		return false
	}
	if !onACPower() {
		return false
	}
	if c.srv.feedBackingOff(job.mountID) {
		return false
	}
	if p := c.srv.prefetch; p != nil {
		p.mu.Lock()
		until, paused := p.paused[job.domainID]
		p.mu.Unlock()
		if paused && time.Now().Before(until) {
			return false
		}
	}
	return true
}

// contentPrefetchYieldCheck is how often a running
// prefetch re-checks yieldFree. A var so tests can
// shrink it.
var contentPrefetchYieldCheck = 100 * time.Millisecond

// watchYield cancels ctx when prefetch must yield. The
// returned yielded flag distinguishes a yield (requeue
// the job, no error) from a real failure.
func (c *contentCache) watchYield(ctx context.Context, job contentJob) (context.Context, *atomic.Bool, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	yielded := &atomic.Bool{}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(contentPrefetchYieldCheck)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if !c.yieldFree(job) {
					yielded.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	return ctx, yielded, func() { close(done); cancel() }
}

// requeueFront puts a yielded job back at the head of
// the queue (it was already selected under the folder
// caps; the worker's runnable check keeps it parked
// while the yield condition holds).
func (c *contentCache) requeueFront(job contentJob) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := job.domainID + "\x00" + job.itemID
	if c.queued[key] {
		return
	}
	c.queued[key] = true
	c.queue = append([]contentJob{job}, c.queue...)
}

func (c *contentCache) worker() {
	defer c.wg.Done()
	for {
		if c.ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		idx := -1
		for i, job := range c.queue {
			if c.runnableLocked(job) {
				idx = i
				break
			}
		}
		if idx < 0 {
			c.mu.Unlock()
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		job := c.queue[idx]
		c.queue = append(c.queue[:idx], c.queue[idx+1:]...)
		delete(c.queued, job.domainID+"\x00"+job.itemID)
		c.inflight[job.domainID] = true
		c.mu.Unlock()

		c.runJob(job)

		c.mu.Lock()
		delete(c.inflight, job.domainID)
		c.mu.Unlock()
	}
}

func (c *contentCache) runJob(job contentJob) {
	s := c.srv
	cfg := s.contentConfig()
	if !cfg.enabled {
		return
	}
	dom, err := s.deps.DB.FPDomainByID(job.domainID)
	if err != nil || dom == nil || dom.State == "off" {
		return
	}
	it, err := s.deps.DB.FPItemByID(job.domainID, job.itemID)
	if err != nil || it == nil || it.Deleted || it.IsDir ||
		it.Size <= 0 || it.Size > cfg.threshold || isNativeMime(it.Mime) {
		return
	}
	if _, _, ok := s.contentCacheLookup(dom, it); ok {
		return
	}
	if s.vaultExcluded(dom, it) {
		return
	}
	// Capture the invalidation generation and the row
	// fingerprint the job was selected under: if either
	// moves while downloading, the bytes may already be
	// superseded and must neither overwrite the row nor
	// enter the cache.
	gen := s.contentGeneration(job.domainID, job.itemID)
	enumerated := *it
	dir := s.contentCacheDir(dom.DomainID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".prefetch-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	yieldCtx, yielded, stopYield := c.watchYield(c.ctx, job)
	ctx, watch, stop := watchStall(yieldCtx, fpFetchStallAfter)
	node, _, derr := s.ops.Download(ctx, dom.MountID, it.Ref, tmp,
		func(_, _ int64) { watch.touch() })
	stop()
	stopYield()
	_ = tmp.Close()
	if yielded.Load() {
		// A user download / battery / backoff claimed the
		// drive mid-prefetch: park the job, don't count
		// it as a failure or a provider error.
		_ = os.Remove(tmpPath)
		c.requeueFront(job)
		return
	}
	if derr != nil {
		_ = os.Remove(tmpPath)
		if isDomainWideErr(derr) && s.prefetch != nil {
			// Same pause the directory prefetcher takes:
			// 429/auth pauses the whole drive, visibly.
			s.prefetch.noteError(dom, derr)
		}
		log.Printf("[fp-content] mount=%q prefetch failed size=%d err=%v",
			dom.DisplayName, it.Size, derr)
		return
	}
	st, serr := os.Stat(tmpPath)
	if serr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	// Empty-body guard, same rule as runDownload; and the
	// threshold applies to the bytes actually fetched,
	// not only the enumerated size — a stale row naming a
	// small size must not pull a huge file as "prefetch".
	if (node.Size > 0 && st.Size() == 0) ||
		st.Size() > cfg.threshold || node.Size > cfg.threshold {
		_ = os.Remove(tmpPath)
		return
	}
	// The listing this job came from may have been stale;
	// the download just proved the current version.
	// Refresh the item row's version fields (not
	// baseVersion — the user has not materialised
	// anything yet) — unless the row moved while we
	// downloaded: then the feed/listing knows a newer
	// version than these bytes, and overwriting the row
	// back would make the stale copy look current.
	fresh, ferr := s.deps.DB.FPItemByID(job.domainID, job.itemID)
	if ferr != nil || fresh == nil || fresh.Deleted {
		_ = os.Remove(tmpPath)
		return
	}
	if itemFingerprintMoved(&enumerated, fresh) &&
		fingerprintConflicts(fresh, node) {
		_ = os.Remove(tmpPath)
		log.Printf("[fp-content] mount=%q prefetch discarded reason=row-moved", dom.DisplayName)
		return
	}
	fresh.Version = node.Version
	fresh.Hash, fresh.HashKind = node.Hash, node.HashKind
	if node.Size >= 0 {
		fresh.Size = node.Size
	}
	if !node.ModTime.IsZero() {
		fresh.ModTime = node.ModTime.UTC().Format(time.RFC3339)
	}
	_ = s.deps.DB.UpsertFPItem(fresh)
	s.storeContentFileGen(dom, fresh, node, tmpPath, gen, true)
	log.Printf("[fp-content] mount=%q prefetch done size=%d", dom.DisplayName, fresh.Size)
}

// invalidateContentForChanges drops cached copies a
// change batch touches. Local FP operations are
// excluded: our own save re-stores the cache from the
// uploaded bytes (rename/delete handle their entries
// explicitly). Every other origin — remote delta, and
// desktop sync/ui writes recorded into the feed — drops
// the entry, by item row when known and by sidecar scan
// when the row is unknown or its ref shape differs, so a
// desktop-side write cannot leave a stale copy serving.
func (s *Server) invalidateContentForChanges(dom *cache.FPDomain, entries []cache.ChangeEntry) {
	var unknownRefs, unknownStable []string
	for _, e := range entries {
		if e.Origin == "fp" {
			continue
		}
		it, _ := s.deps.DB.FPItemByStableIDAny(dom.DomainID, e.StableID)
		if it == nil {
			it, _ = s.deps.DB.FPItemByRefAny(dom.DomainID, e.Ref)
		}
		if it != nil {
			s.dropContentCacheEntry(dom.DomainID, it.ItemID)
			s.content.dequeue(dom.DomainID, it.ItemID)
			continue
		}
		// Unknown row: the copy may still be cached under
		// a surrogate ID this batch cannot name. Collected
		// and dropped with one sidecar scan for the batch.
		if e.Ref != "" {
			unknownRefs = append(unknownRefs, e.Ref)
		}
		if e.StableID != "" {
			unknownStable = append(unknownStable, e.StableID)
		}
	}
	if len(unknownRefs) > 0 || len(unknownStable) > 0 {
		s.InvalidateContentForDesktopChange(dom.MountID, unknownRefs, unknownStable)
	}
}
