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
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	Ref      string `json:"ref"`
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

func (s *Server) contentCacheDir(domainID string) string {
	return filepath.Join(s.deps.StagingRoot, "content-cache", domainID)
}

func (s *Server) contentCachePaths(domainID, itemID string) (bin, meta string) {
	dir := s.contentCacheDir(domainID)
	return filepath.Join(dir, itemID+".bin"), filepath.Join(dir, itemID+".json")
}

// contentCacheLookup returns the cached file path when a
// provably-current copy exists. A fingerprint mismatch
// drops the entry on the spot (the cloud moved on).
func (s *Server) contentCacheLookup(dom *cache.FPDomain, it *cache.FPItem) (string, *contentMeta, bool) {
	bin, metaPath := s.contentCachePaths(dom.DomainID, it.ItemID)
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return "", nil, false
	}
	var m contentMeta
	if json.Unmarshal(raw, &m) != nil {
		s.dropContentCacheEntry(dom.DomainID, it.ItemID)
		return "", nil, false
	}
	if !m.fingerprintMatches(it) {
		s.dropContentCacheEntry(dom.DomainID, it.ItemID)
		log.Printf("[fp-content] mount=%q result=invalidated reason=fingerprint", dom.DisplayName)
		return "", nil, false
	}
	st, err := os.Stat(bin)
	if err != nil || st.Size() != m.Bytes {
		s.dropContentCacheEntry(dom.DomainID, it.ItemID)
		return "", nil, false
	}
	return bin, &m, true
}

func (s *Server) dropContentCacheEntry(domainID, itemID string) {
	bin, meta := s.contentCachePaths(domainID, itemID)
	_ = os.Remove(bin)
	_ = os.Remove(meta)
}

// vaultExcluded reports whether the item must stay out of
// the plaintext cache. Fail-closed: an item whose parent
// chain cannot be reconstructed to the root is excluded,
// because vault membership cannot be ruled out for it.
func (s *Server) vaultExcluded(dom *cache.FPDomain, it *cache.FPItem) bool {
	if it.Name == "zy-vault.json" {
		return true
	}
	if s.deps.VaultPaths == nil {
		return false
	}
	vaults := s.deps.VaultPaths(dom.MountID)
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
		parent, err := s.deps.DB.FPItemByID(dom.DomainID, parentID)
		if err != nil || parent == nil {
			return true
		}
		parts = append([]string{parent.Name}, parts...)
		cur = parent
	}
	displayPath := strings.Join(parts, "/")
	ref := strings.Trim(it.Ref, "/")
	for _, v := range vaults {
		v = strings.Trim(v, "/")
		if v == "" {
			continue
		}
		if displayPath == v || strings.HasPrefix(displayPath, v+"/") ||
			ref == v || strings.HasPrefix(ref, v+"/") {
			return true
		}
	}
	return false
}

// storeContentFile moves a fully-downloaded temp file (in
// the cache dir) into place with its fingerprint, then
// trims to the configured limit. tmpPath is consumed.
func (s *Server) storeContentFile(dom *cache.FPDomain, it *cache.FPItem, node domain.Node, tmpPath string) {
	cfg := s.contentConfig()
	st, err := os.Stat(tmpPath)
	if err != nil {
		return
	}
	if st.Size() > cfg.limit {
		_ = os.Remove(tmpPath)
		return
	}
	bin, metaPath := s.contentCachePaths(dom.DomainID, it.ItemID)
	m := contentMeta{
		ItemID: it.ItemID, MountID: dom.MountID, Ref: it.Ref,
		Bytes: st.Size(), NodeSize: node.Size,
		Hash: node.Hash, HashKind: node.HashKind, Version: node.Version,
		StoredAt: time.Now().Unix(),
	}
	if !node.ModTime.IsZero() {
		m.ModTime = node.ModTime.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(m)
	if err := os.Rename(tmpPath, bin); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.WriteFile(metaPath, raw, 0o600); err != nil {
		_ = os.Remove(bin)
		return
	}
	now := time.Now()
	_ = os.Chtimes(bin, now, now)
	TrimContentCache(s.deps.StagingRoot, cfg.limit, bin)
}

// storeContentCopy copies srcPath into the cache (never a
// hardlink: upload staging can share an inode with the
// user's editable materialised copy, and a cache entry
// must be immutable once fingerprinted).
func (s *Server) storeContentCopy(dom *cache.FPDomain, it *cache.FPItem, node domain.Node, srcPath string) {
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
	s.storeContentFile(dom, it, node, tmpPath)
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
// stored) is never evicted by its own trim. Orphan
// sidecars/temps older than an hour are swept too.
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
	}
	var entries []entry
	var total int64
	for _, d := range domains {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(base, d.Name())
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			p := filepath.Join(dir, f.Name())
			info, err := f.Info()
			if err != nil {
				continue
			}
			switch {
			case strings.HasSuffix(f.Name(), ".bin"):
				entries = append(entries, entry{p,
					strings.TrimSuffix(p, ".bin") + ".json",
					info.Size(), info.ModTime()})
				total += info.Size()
			case strings.HasPrefix(f.Name(), ".store-") ||
				strings.HasPrefix(f.Name(), ".prefetch-"):
				if time.Since(info.ModTime()) > time.Hour {
					_ = os.Remove(p)
				}
			}
		}
	}
	if total <= limitBytes {
		return
	}
	sort.Slice(entries, func(i, j int) bool {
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
		if os.Remove(e.bin) == nil {
			_ = os.Remove(e.meta)
			total -= e.size
		}
	}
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
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func newContentCache(s *Server) *contentCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &contentCache{srv: s, queued: map[string]bool{},
		inflight: map[string]bool{}, ctx: ctx, cancel: cancel}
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

// enqueueContentPrefetch queues a just-enumerated folder's
// small files. Called from handleChildren only (the user
// opened this folder); never blocks enumeration.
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
		if _, _, ok := s.contentCacheLookup(dom, it); ok {
			continue
		}
		if s.vaultExcluded(dom, it) {
			continue
		}
		cands = append(cands, it)
	}
	if len(cands) == 0 {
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
	c := s.content
	c.mu.Lock()
	defer c.mu.Unlock()
	var bytes int64
	queued := 0
	for _, it := range cands {
		if queued >= contentPrefetchFolderMaxFiles ||
			bytes+it.Size > contentPrefetchFolderMaxBytes ||
			len(c.queue) >= contentPrefetchQueueMax {
			break
		}
		key := dom.DomainID + "\x00" + it.ItemID
		if c.queued[key] {
			continue
		}
		c.queued[key] = true
		c.queue = append(c.queue, contentJob{dom.DomainID, dom.MountID, it.ItemID})
		bytes += it.Size
		queued++
	}
	if queued > 0 {
		log.Printf("[fp-content] mount=%q prefetch queued=%d bytes=%d threshold=%d",
			dom.DisplayName, queued, bytes, cfg.threshold)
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
	dir := s.contentCacheDir(dom.DomainID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".prefetch-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	ctx, watch, stop := watchStall(c.ctx, fpFetchStallAfter)
	node, _, derr := s.ops.Download(ctx, dom.MountID, it.Ref, tmp,
		func(_, _ int64) { watch.touch() })
	stop()
	_ = tmp.Close()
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
	// Empty-body guard, same rule as runDownload.
	if node.Size > 0 {
		if st, serr := os.Stat(tmpPath); serr == nil && st.Size() == 0 {
			_ = os.Remove(tmpPath)
			return
		}
	}
	// The listing this job came from may have been stale;
	// the download just proved the current version. Refresh
	// the item row's version fields (not baseVersion — the
	// user has not materialised anything yet).
	if fresh, err := s.deps.DB.FPItemByID(job.domainID, job.itemID); err == nil && fresh != nil && !fresh.Deleted {
		fresh.Version = node.Version
		fresh.Hash, fresh.HashKind = node.Hash, node.HashKind
		if node.Size >= 0 {
			fresh.Size = node.Size
		}
		if !node.ModTime.IsZero() {
			fresh.ModTime = node.ModTime.UTC().Format(time.RFC3339)
		}
		_ = s.deps.DB.UpsertFPItem(fresh)
		it = fresh
	}
	s.storeContentFile(dom, it, node, tmpPath)
	log.Printf("[fp-content] mount=%q prefetch done size=%d", dom.DisplayName, it.Size)
}

// invalidateContentForChanges drops cached copies a remote
// change batch touches. Local FP operations are excluded:
// our own save re-stores the cache from the uploaded bytes.
func (s *Server) invalidateContentForChanges(dom *cache.FPDomain, entries []cache.ChangeEntry) {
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
		}
	}
}
