// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// preview_cache.go — the preview cache manager (v0.9.1).
// Only the "open with system app" tier downloads copies here;
// in-app preview never touches disk (see preview.go).
//
// Rules (docs/roadmap-next.md, "预览缓存管理规则", user-confirmed
// 2026-11-25):
//   - Location: the platform app cache dir (macOS
//     ~/Library/Caches/com.luckzk.zy-drive/preview, Windows
//     %LOCALAPPDATA%/zy-drive/preview, Linux ~/.cache/zy-drive/
//     preview). Key: sha256(mount_id + "\x00" + ref), so two
//     mounts with the same file name never collide. Each copy
//     lives in its own <key>/ subdirectory under the file's REAL
//     name (from Stat, never the ref — Drive/Box refs are opaque
//     IDs with no name or extension), so Finder and the opening
//     app show the true name and pick by the true extension.
//   - Manifest: the preview_cache table in app.db (size, remote
//     mtime, last access). Reconciled with disk at startup: a row
//     without a file is dropped, a file without a row (including
//     orphan .part temp files) is deleted.
//   - Atomic writes: temp file + rename, so a half download is
//     never mistaken for a complete cache copy. Cached files are
//     set read-only (0444) after writing — the user must not edit
//     a preview copy thinking it syncs back to the cloud.
//   - Reuse: same mount+path with matching size AND remote mtime
//     is reused without re-downloading; a changed remote file is
//     re-downloaded over it.
//   - Eviction: over the limit (default 2 GB, Settings 500 MB /
//     1 GB / 2 GB / 5 GB), evict by last access (LRU); files
//     accessed within the last 5 minutes are never evicted (a
//     file open in the system app right now cannot be deleted
//     under it). Shrinking the limit and startup both trim.
//   - "清理缓存" clears ONLY this cache — never mount metadata,
//     sync jobs, or the local decrypted index.

// previewCacheLimitDefaultMB is the default cache cap (2 GB).
const previewCacheLimitDefaultMB = 2048

// previewCacheRecentGuard is the LRU protection window: files
// accessed within this long are never evicted.
const previewCacheRecentGuard = 5 * time.Minute

// previewCacheDir returns the preview cache directory for this
// platform. UserCacheDir already points at the platform cache
// root; only the leaf differs (Apple convention vs the plain
// zy-drive name elsewhere).
func previewCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("app: 找不到缓存目录：%w", err)
		}
		base = filepath.Join(home, ".cache")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(base, "com.luckzk.zy-drive", "preview"), nil
	}
	return filepath.Join(base, "zy-drive", "preview"), nil
}

// previewCacheKey is sha256(mountID + "\x00" + ref), hex.
func previewCacheKey(mountID, ref string) string {
	sum := sha256.Sum256([]byte(mountID + "\x00" + ref))
	return hex.EncodeToString(sum[:])
}

// previewCacheFilename is the on-disk relative path of one
// cached copy: "<key>/<real name>". The name is the file's real
// display name (Stat.Name) with only filesystem-hostile
// characters replaced — Unicode (Chinese names included),
// spaces and parentheses survive, so what Finder shows is the
// name the user knows. Overlong names are trimmed from the stem
// (rune-safe) so the extension always survives: an extensionless
// copy is one the OS cannot pick an app for.
func previewCacheFilename(key, name string) string {
	return filepath.Join(key, sanitizeCacheName(name))
}

func sanitizeCacheName(name string) string {
	// A name is one path segment; take the last segment of
	// either separator flavour (a cloud name must never become
	// a path out of the cache dir).
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte('_')
		case strings.ContainsRune(`<>:"/\\|?*`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	safe := strings.Trim(b.String(), " .")
	if safe == "" {
		return "file"
	}
	ext := filepath.Ext(safe)
	stem := strings.TrimSuffix(safe, ext)
	if strings.Trim(stem, " .") == "" {
		stem = "file"
	}
	// Windows reserved device names cannot be file names there.
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		stem = "_" + stem
	}
	// Cap the component at 200 bytes, trimming the stem
	// rune-by-rune so a multi-byte character is never split
	// and the extension is never the part that goes.
	for len(stem)+len(ext) > 200 && stem != "" {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	stem = strings.TrimRight(stem, " .")
	if stem == "" {
		stem = "file"
	}
	return stem + ext
}

// previewCache is one App's cache manager. All methods are safe
// for concurrent use. Locking: mu is a RWMutex — a download
// holds the read side plus its own per-file lock, so downloads
// of different files run in parallel (one big "用其他应用打开"
// no longer blocks subtitle downloads or other files), while
// clear/reconcile/trim take the write side and wait for
// in-flight downloads instead of deleting under them. The
// manifest itself is SQLite.
type previewCache struct {
	mu      sync.RWMutex
	dir     string
	db      *cache.DB
	locksMu sync.Mutex
	locks   map[string]*sync.Mutex
}

// fileLock returns the per-cache-key download lock, creating it
// on first use. Entries are never removed (one small mutex per
// file ever previewed; bounded by the manifest's own scale).
func (pc *previewCache) fileLock(key string) *sync.Mutex {
	pc.locksMu.Lock()
	defer pc.locksMu.Unlock()
	if pc.locks == nil {
		pc.locks = map[string]*sync.Mutex{}
	}
	l, ok := pc.locks[key]
	if !ok {
		l = &sync.Mutex{}
		pc.locks[key] = l
	}
	return l
}

// countingReader reports bytes read so far (preview-cache
// download progress for the async system-open Toast).
type countingReader struct {
	r      io.Reader
	done   int64
	report func(done int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.done += int64(n)
		if c.report != nil {
			c.report(c.done)
		}
	}
	return n, err
}

// previewCacheManager returns the App's cache manager, creating
// the directory on first use. It does NOT reconcile or trim —
// callers that want startup discipline use InitPreviewCache.
func (a *App) previewCacheManager() (*previewCache, error) {
	if a.DB == nil {
		return nil, fmt.Errorf("app: 本地数据库还没初始化，预览缓存不可用")
	}
	if a.pcache != nil {
		return a.pcache, nil
	}
	dir, err := previewCacheDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("app: 建预览缓存目录失败：%w", err)
	}
	a.pcache = &previewCache{dir: dir, db: a.DB}
	return a.pcache, nil
}

// InitPreviewCache reconciles the manifest with disk and trims to
// the current limit. Called once at desktop startup (a failure is
// logged, never fatal — a stale cache must not block the app) and
// lazily by the first cache use.
func (a *App) InitPreviewCache() error {
	pc, err := a.previewCacheManager()
	if err != nil {
		return err
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if err := pc.reconcileLocked(); err != nil {
		return err
	}
	return pc.trimLocked(a.previewCacheLimitMB())
}

// previewCacheLimitMB reads the current cap from Settings
// (default 2 GB when unset or unreadable).
func (a *App) previewCacheLimitMB() int {
	s, err := a.GetSettings()
	if err != nil {
		return previewCacheLimitDefaultMB
	}
	if s.PreviewCacheLimitMB <= 0 {
		return previewCacheLimitDefaultMB
	}
	return s.PreviewCacheLimitMB
}

// reconcileLocked drops manifest rows whose file is gone and
// deletes files (including orphan .part temps) with no row. The
// caller holds pc.mu.
func (pc *previewCache) reconcileLocked() error {
	entries, err := pc.db.ListPreviewEntries()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	var firstErr error
	for _, e := range entries {
		known[e.Filename] = true
		// Case-only rename: the manifest spelling and the
		// on-disk spelling may differ in case on a
		// case-insensitive filesystem; both name the known
		// copy, so the walk below must not delete it as an
		// orphan.
		known[strings.ToLower(e.Filename)] = true
		if _, err := os.Stat(filepath.Join(pc.dir, e.Filename)); err != nil {
			if err := pc.db.DeletePreviewEntry(e.Key); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	// Copies live one per <key>/ subdirectory (older builds
	// wrote flat "<key>_<name>" files): anything on disk the
	// manifest does not name — flat leftovers, orphan .part
	// temps, copies under a stale name — is deleted, and
	// directories left empty go too.
	err = filepath.WalkDir(pc.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == pc.dir {
			return nil
		}
		rel, rerr := filepath.Rel(pc.dir, path)
		if rerr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !known[rel] && !known[strings.ToLower(rel)] {
			if rerr := os.Remove(path); rerr != nil && firstErr == nil {
				firstErr = rerr
			}
		}
		return nil
	})
	if err != nil && firstErr == nil {
		firstErr = err
	}
	if dirs, rerr := os.ReadDir(pc.dir); rerr == nil {
		for _, d := range dirs {
			if d.IsDir() {
				_ = os.Remove(filepath.Join(pc.dir, d.Name())) // only succeeds when empty
			}
		}
	}
	return firstErr
}

// trimLocked evicts least-recently-used entries until the total is
// under limitMB, never evicting files accessed within the recent
// guard. The caller holds pc.mu.
func (pc *previewCache) trimLocked(limitMB int) error {
	if limitMB <= 0 {
		return nil
	}
	limit := int64(limitMB) * 1024 * 1024
	entries, err := pc.db.ListPreviewEntries()
	if err != nil {
		return err
	}
	var total int64
	for _, e := range entries {
		total += e.Size
	}
	if total <= limit {
		return nil
	}
	cutoff := time.Now().Add(-previewCacheRecentGuard)
	for _, e := range entries {
		if total <= limit {
			break
		}
		if e.LastAccess.After(cutoff) {
			continue
		}
		full := filepath.Join(pc.dir, e.Filename)
		_ = os.Remove(full)
		if dir := filepath.Dir(full); dir != pc.dir {
			_ = os.Remove(dir) // key dir, when now empty
		}
		if err := pc.db.DeletePreviewEntry(e.Key); err != nil {
			return err
		}
		total -= e.Size
	}
	return nil
}

// ensure returns the cached local path for one remote file,
// downloading it (through the shared limiter, atomically) when
// the cache has no fresh copy. reused reports a cache hit.
func (pc *previewCache) ensure(ctx context.Context, provider storage.Provider, limiter *transfer.Limiter, mountID, ref, displayName string, size int64, mtime time.Time) (path string, reused bool, err error) {
	return pc.ensureWithProgress(ctx, provider, limiter, mountID, ref, displayName, size, mtime, nil)
}

// ensureWithProgress is ensure plus a progress callback
// (bytes downloaded so far; nil = no reporting). The download
// is verified against the expected size before it is renamed
// into the cache: a truncated stream is an error, never a
// "complete" copy the system app then chokes on. size <= 0
// (unknown) skips the check — there is nothing to check
// against.
func (pc *previewCache) ensureWithProgress(ctx context.Context, provider storage.Provider, limiter *transfer.Limiter, mountID, ref, displayName string, size int64, mtime time.Time, onProgress func(done, total int64)) (path string, reused bool, err error) {
	key := previewCacheKey(mountID, ref)
	// Per-file lock first (same file: one download, the second
	// caller reuses the result), then the shared read lock so
	// clear/reconcile/trim wait for us.
	fl := pc.fileLock(key)
	fl.Lock()
	defer fl.Unlock()
	pc.mu.RLock()
	defer pc.mu.RUnlock()
	// The copy carries the file's real name. displayName comes
	// from Stat — for Drive/Box the ref is an opaque ID, and
	// naming the copy after it gave Finder a gibberish,
	// extensionless file. Only a provider that reports no name
	// at all falls back to the ref's last segment.
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = filepath.Base(ref)
	}
	filename := previewCacheFilename(key, name)
	full := filepath.Join(pc.dir, filename)

	var staleFilename string
	if e, err := pc.db.LoadPreviewEntry(key); err == nil && e != nil {
		// A case-only rename ("Foo.txt" -> "foo.txt") is the
		// SAME file on a case-insensitive filesystem: treating
		// the old spelling as a stale copy to delete after the
		// download removed the copy just landed. It is never
		// stale, whatever the filesystem.
		sameFile := strings.EqualFold(e.Filename, filename)
		if e.Filename != filename && !sameFile {
			// Renamed remotely, or a flat "<key>_<name>" copy
			// from an older build: the old copy goes once the
			// new one lands (below), never before.
			staleFilename = e.Filename
		}
		if e.Size == size && e.RemoteMtime.Equal(mtime) {
			// Fresh copy, possibly under the pre-rename name:
			// a pure rename reuses the bytes — rename the copy
			// into place instead of re-downloading it.
			oldFull := filepath.Join(pc.dir, e.Filename)
			if fi, serr := os.Stat(oldFull); serr == nil && fi.Size() == size {
				renamed := e.Filename == filename
				if !renamed {
					if err := os.MkdirAll(filepath.Dir(full), 0o700); err == nil &&
						os.Rename(oldFull, full) == nil {
						renamed = true
						staleFilename = ""
					}
				}
				if renamed {
					e.Filename = filename
					e.LastAccess = time.Now().UTC()
					_ = pc.db.SavePreviewEntry(e)
					return full, true, nil
				}
				// Rename failed (real rename): fall through to
				// the download; the stale copy is removed once
				// the new one lands. A case-only rename whose
				// rename failed still reuses below via the
				// download landing on the same file — and the
				// stale guard there never deletes it.
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		log.Printf("preview: cache write mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", err))
	}

	rc, err := provider.OpenRead(ctx, ref)
	if err != nil {
		log.Printf("preview: cache download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", err))
	}
	defer rc.Close()
	body := io.Reader(rc)
	if limiter != nil {
		body = transfer.NewLimitedReader(rc, limiter)
	}
	if onProgress != nil {
		body = &countingReader{r: body, report: func(done int64) { onProgress(done, size) }}
	}
	var randBytes [3]byte
	_, _ = rand.Read(randBytes[:])
	tmp := full + ".part-" + hex.EncodeToString(randBytes[:])
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		log.Printf("preview: cache write mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", err))
	}
	written, copyErr := io.Copy(f, body)
	closeErr := f.Close()
	if copyErr == nil && size > 0 && written != size {
		_ = os.Remove(tmp)
		log.Printf("preview: cache download mount=%s ref=%s: size mismatch got %d want %d", mountID, logRef(mountID, ref), written, size)
		return "", false, fmt.Errorf("app: 下载到的文件不完整（大小对不上），请重试")
	}
	if copyErr != nil {
		_ = os.Remove(tmp)
		log.Printf("preview: cache download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), copyErr)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", copyErr))
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		log.Printf("preview: cache write mount=%s ref=%s: %v", mountID, logRef(mountID, ref), closeErr)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", closeErr))
	}
	// Read-only after writing: a preview copy must never be
	// edited in place under the impression it syncs back.
	if err := os.Chmod(tmp, 0o444); err != nil {
		_ = os.Remove(tmp)
		log.Printf("preview: cache write mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", err))
	}
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		log.Printf("preview: cache write mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", err))
	}
	now := time.Now().UTC()
	if err := pc.db.SavePreviewEntry(&cache.PreviewEntry{
		Key: key, MountID: mountID, Ref: ref, Filename: filename,
		Size: size, RemoteMtime: mtime, LastAccess: now,
	}); err != nil {
		_ = os.Remove(full)
		log.Printf("preview: cache write mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", false, fmt.Errorf("app: %s", humanCloudError("预览", "", err))
	}
	if staleFilename != "" && !strings.EqualFold(staleFilename, filename) {
		stale := filepath.Join(pc.dir, staleFilename)
		_ = os.Remove(stale)
		if dir := filepath.Dir(stale); dir != pc.dir {
			_ = os.Remove(dir)
		}
	}
	return full, false, nil
}

// infoLocked sums the cache as it stands on disk (manifest rows
// whose file exists). The caller holds pc.mu.
func (pc *previewCache) infoLocked() (sizeBytes int64, count int, err error) {
	entries, err := pc.db.ListPreviewEntries()
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		fi, serr := os.Stat(filepath.Join(pc.dir, e.Filename))
		if serr != nil {
			continue
		}
		sizeBytes += fi.Size()
		count++
	}
	return sizeBytes, count, nil
}

// clearLocked deletes every cached file and the whole manifest.
// The caller holds pc.mu.
func (pc *previewCache) clearLocked() (freedBytes int64, count int, err error) {
	entries, err := pc.db.ListPreviewEntries()
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		full := filepath.Join(pc.dir, e.Filename)
		if fi, serr := os.Stat(full); serr == nil {
			freedBytes += fi.Size()
			count++
		}
		_ = os.Remove(full)
	}
	// Orphans the manifest never knew about (a crash between
	// rename and SavePreviewEntry leaves one) go too — walk
	// the per-key subdirectories, then drop the empty dirs.
	_ = filepath.WalkDir(pc.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, serr := os.Stat(path); serr == nil {
			freedBytes += fi.Size()
		}
		_ = os.Remove(path)
		return nil
	})
	if dirs, rerr := os.ReadDir(pc.dir); rerr == nil {
		for _, d := range dirs {
			if d.IsDir() {
				_ = os.Remove(filepath.Join(pc.dir, d.Name()))
			}
		}
	}
	if err := pc.db.DeleteAllPreviewEntries(); err != nil {
		return freedBytes, count, err
	}
	return freedBytes, count, nil
}

// PreviewCacheInfo is the single return value of
// PreviewCacheInfo: current size + file count + the configured
// limit, for Settings → 缓存.
type PreviewCacheInfo struct {
	SizeBytes int64 `json:"sizeBytes"`
	FileCount int   `json:"fileCount"`
	LimitMB   int   `json:"limitMB"`
}

// PreviewCacheInfo reports the cache as it stands on disk.
func (a *App) PreviewCacheInfo() (*PreviewCacheInfo, error) {
	pc, err := a.previewCacheManager()
	if err != nil {
		return nil, err
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	size, count, err := pc.infoLocked()
	if err != nil {
		return nil, err
	}
	return &PreviewCacheInfo{SizeBytes: size, FileCount: count, LimitMB: a.previewCacheLimitMB()}, nil
}

// PreviewCacheCleared is the single return value of
// ClearPreviewCache: how much "清理缓存" freed.
type PreviewCacheCleared struct {
	FreedBytes int64 `json:"freedBytes"`
	FileCount  int   `json:"fileCount"`
}

// ClearPreviewCache deletes every cached preview copy and the
// manifest. The cloud originals are untouched, so nothing is
// lost — no second confirmation by design.
func (a *App) ClearPreviewCache() (*PreviewCacheCleared, error) {
	pc, err := a.previewCacheManager()
	if err != nil {
		return nil, err
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	freed, count, err := pc.clearLocked()
	if err != nil {
		return nil, err
	}
	return &PreviewCacheCleared{FreedBytes: freed, FileCount: count}, nil
}

// ClearPreviewCacheOnExit clears the cache when the
// "退出时清理缓存" setting is on. Called from main after the
// window loop returns (mygo has no OnExit hook). When the setting
// is off it is a no-op; when the cache is unavailable it is a
// plain error for the caller to log, never fatal.
func (a *App) ClearPreviewCacheOnExit() error {
	s, err := a.GetSettings()
	if err != nil {
		return err
	}
	if !s.PreviewCacheClearOnExit {
		return nil
	}
	_, err = a.ClearPreviewCache()
	return err
}

// previewCacheEnsure resolves a file and returns its cached local
// path, downloading it on a miss. Used by the built-in player's
// subtitle download (small, synchronous is fine there); the
// system-open path uses previewCacheEnsureProgress in the
// background instead.
func (a *App) previewCacheEnsure(ctx context.Context, mountID, ref string) (string, error) {
	return a.previewCacheEnsureProgress(ctx, mountID, ref, nil)
}

// trimPreviewCacheBestEffort trims the cache to its limit when
// no download is in flight. A download may have pushed the
// cache over the limit, but trimming must never stall an open
// behind another file's download — if the write lock is busy,
// skip; the next cache use (or startup) trims again. The file
// just written was accessed just now, so the recent guard
// never evicts it either way.
func (a *App) trimPreviewCacheBestEffort(pc *previewCache) {
	if !pc.mu.TryLock() {
		return
	}
	defer pc.mu.Unlock()
	if err := pc.trimLocked(a.previewCacheLimitMB()); err != nil {
		log.Printf("preview: trim: %v", err)
	}
}

// previewCacheEnsureProgress is previewCacheEnsure with a
// download-progress callback, for the async system-open path.
func (a *App) previewCacheEnsureProgress(ctx context.Context, mountID, ref string, onProgress func(done, total int64)) (string, error) {
	if isVaultMountID(mountID) {
		return "", fmt.Errorf("app: 保险库文件不能用其他应用打开，请用应用内预览，或先下载到本地再打开")
	}
	h, ok := a.Mount(mountID)
	if !ok {
		return "", errUnknownMount
	}
	st, err := h.Provider.Stat(ctx, ref)
	if err != nil {
		log.Printf("preview: stat mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", fmt.Errorf("app: %s", humanCloudError("预览", providerKindOf(a, mountID), err))
	}
	if st.IsDir {
		return "", fmt.Errorf("app: 文件夹不能用其他应用打开")
	}
	pc, err := a.previewCacheManager()
	if err != nil {
		return "", err
	}
	path, _, err := pc.ensureWithProgress(ctx, h.Provider, a.transferLimiter, mountID, ref, st.Name, st.Size, st.ModTime, onProgress)
	if err != nil {
		return "", err
	}
	a.trimPreviewCacheBestEffort(pc)
	return path, nil
}
