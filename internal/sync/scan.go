// SPDX-License-Identifier: MPL-2.0
// Package sync implements the sync engine: scan → compare → plan →
// confirm → execute. It only understands the unified domain.Node model
// and the storage.Provider interface — vendor names never appear here.
// Deletion is never executed without a confirmed plan.
package sync

import (
	"context"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Snapshot is a full listing of one side at one moment, keyed by display
// path. For bidirectional sync the snapshot is also the baseline: the
// next run compares against it to know who changed or deleted what.
type Snapshot struct {
	Nodes map[string]domain.Node `json:"nodes"`
}

// Scan recursively lists a provider tree into a Snapshot. Depth-first;
// directories are recorded as well as files (empty folders matter for
// Mirror). Errors abort the scan — a partial snapshot must never be
// treated as complete.
// Scan walks a provider tree from rootRef and returns a snapshot
// keyed by display path. Keys are RELATIVE to the scan root, so a
// job syncing /photos -> /backup compares "a.txt" with "a.txt",
// not "/photos/a.txt" with "/backup/a.txt".
//
// Drivers return root-relative paths from List ("/photos/a.txt"
// for a child of /photos), so the scan root is stripped here. The
// old code did the opposite — it PREPENDED the parent path on
// recursion, doubling nested paths ("/sub/sub/b.txt") — because it
// assumed List returned paths relative to the listed folder, which
// no driver does. The execution side re-attaches the root via
// PrefixedProvider in runJob.
//
// A single FILE may be the sync root (the dual-pane UI lets the
// user pick one). Stat the root first: a file seeds the snapshot
// with itself, keyed by basename — the same relative key a folder
// scan would give its child of that name — so compare/plan see
// exactly one file and the rest of the pipeline is unchanged.
// (Without this, List treats a file ref as a folder prefix — S3
// appends "/" — matches nothing and returns an empty list with
// nil error, so a file root silently scanned to an empty plan.)
// Stat errors fall through to the List walk: some drivers cannot
// Stat an empty folder or an empty bucket (S3 HeadObject misses,
// then the List probe finds no children), and those roots must
// still scan to an empty snapshot, not fail.
// ScanProgress reports cumulative counts as a scan discovers
// nodes: directories and files seen so far (v0.72.33, the run
// card's "扫描源端 N 个文件夹 / M 个文件"). Folder is set only
// on the once-per-folder event fired just before that folder is
// listed (v0.72.35, the run log's "扫描文件夹 /a/b" lines — a
// scan stuck on one folder must name it, not just freeze the
// counts); count-only events leave it empty. Called from scan
// goroutines — must be goroutine-safe and cheap.
type ScanProgress func(dirs, files int, folder string)

func Scan(ctx context.Context, p storage.Provider, rootRef string) (*Snapshot, error) {
	return ScanWithProgress(ctx, p, rootRef, nil)
}

func ScanWithProgress(ctx context.Context, p storage.Provider, rootRef string, progress ScanProgress) (*Snapshot, error) {
	return scanWithLimiter(ctx, p, rootRef, progress, nil)
}

// ScanLimiter is a shared List-concurrency budget: pass the same
// limiter to the source and target scans of one job so the two
// sides together never exceed ScanConcurrency() List calls in
// flight (v0.72.34 — 8 per side, 16 total, was enough to trip
// provider 429s on same-drive jobs).
type ScanLimiter chan struct{}

func NewScanLimiter() ScanLimiter { return make(ScanLimiter, ScanConcurrency()) }

// ScanWithSharedLimiter is ScanWithProgress drawing List slots
// from a limiter shared with another scan.
func ScanWithSharedLimiter(ctx context.Context, p storage.Provider, rootRef string, progress ScanProgress, limiter ScanLimiter) (*Snapshot, error) {
	return scanWithLimiter(ctx, p, rootRef, progress, limiter)
}

func scanWithLimiter(ctx context.Context, p storage.Provider, rootRef string, progress ScanProgress, limiter ScanLimiter) (*Snapshot, error) {
	// Panel pause (ctx gate, see WithPauseGate): a scan that
	// starts while paused holds before its first provider
	// call, and every counting loop below re-checks the gate
	// so the reported counts freeze where the pause landed
	// instead of draining the batch already in hand.
	if err := waitGate(ctx); err != nil {
		return nil, err
	}
	snap := &Snapshot{Nodes: map[string]domain.Node{}}
	root := strings.TrimPrefix(rootRef, "local://")
	root = strings.TrimPrefix(root, "local:")
	root = strings.Trim(root, "/")
	if node, err := p.Stat(ctx, rootRef); err == nil && !node.IsDir && node.Name != "" {
		// A Stat that returns a zero node with nil error carries
		// no information (a test mock does this) — it is not
		// evidence of a file, so it falls through to the List
		// walk below. Every real driver names the node it Stats.
		name := path.Base(node.Name)
		if name == "" || name == "." || name == "/" {
			name = path.Base(root)
		}
		if err := waitGate(ctx); err != nil {
			return nil, err
		}
		nn := node
		nn.Path = "/" + name
		snap.Nodes[nn.Path] = nn
		if progress != nil {
			progress(0, 1, "")
		}
		return snap, nil
	}
	// Server-side recursive listing first (v0.72.62): drivers
	// that can return the whole subtree in paginated calls
	// (Google Drive files.list global pagination, Dropbox
	// list_folder recursive) skip the one-List-per-folder
	// walk — a deep tree drops from thousands of round-trips
	// to tens of pages. Any error falls back to the walk
	// below, so a root the recursive call cannot serve (file
	// root Stat could not prove, shared-drive subtree, a
	// provider hiccup) still scans exactly as before. The
	// one exception is caller cancellation: falling back
	// would only re-fail slower and mask the cancel.
	// The paged form is preferred when the provider offers
	// it: the scan passes its ctx pause gate as the page
	// hook, so pausing holds the listing between pages (the
	// app layer's gatedProvider composes its own gate wait
	// into the same hook — waiting twice on one gate is a
	// no-op). A provider with only the plain recursive form
	// still gets the gate check before the call and in the
	// counting loop below.
	var listRecursive func(ctx context.Context) ([]domain.Node, error)
	if pl, ok := p.(storage.PagedRecursiveLister); ok {
		listRecursive = func(ctx context.Context) ([]domain.Node, error) {
			return pl.ListRecursivePaged(ctx, rootRef, func(ctx context.Context) error {
				return waitGate(ctx)
			})
		}
	} else if rl, ok := p.(storage.RecursiveLister); ok {
		listRecursive = func(ctx context.Context) ([]domain.Node, error) {
			return rl.ListRecursive(ctx, rootRef)
		}
	}
	if listRecursive != nil {
		if progress != nil {
			// Name the root in the run log before the paginated
			// call starts: a recursive listing stuck paging
			// must be as identifiable as a stuck folder List
			// (v0.72.35). Counts follow when it returns.
			progress(0, 0, "/")
		}
		nodes, err := listRecursiveWithRetry(ctx, listRecursive, limiter)
		if err == nil {
			dirs, files := 0, 0
			for _, n := range nodes {
				// Pause holds the count where it landed: the
				// listing already returned in full, but the
				// reported counts must not drain it while
				// paused. Resume continues this loop — no
				// rescan. Cancel while paused aborts.
				if err := waitGate(ctx); err != nil {
					return nil, err
				}
				disp := n.Path
				if root != "" {
					rel := strings.Trim(strings.TrimPrefix(strings.Trim(n.Path, "/"), root+"/"), "/")
					disp = "/" + rel
				}
				nn := n
				nn.Path = disp
				snap.Nodes[disp] = nn
				if n.IsDir {
					dirs++
				} else {
					files++
				}
				if progress != nil {
					progress(dirs, files, "")
				}
			}
			return snap, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Fall through to the per-folder walk.
	}
	if err := scanIntoProgress(ctx, p, rootRef, root, snap, 0, progress, limiter); err != nil {
		return nil, err
	}
	return snap, nil
}

// listRecursiveWithRetry runs one recursive listing under the
// shared scan limiter (one slot for the whole paginated call:
// the pages are serial inside the driver, so it is one request
// stream, and the other side keeps the remaining slots).
// Rate-limit errors retry with the same exponential backoff as
// the per-folder List (v0.72.34) before the caller falls back
// to the walk — falling back into thousands of folder Listings
// the moment the provider throttles would make the throttling
// worse, not better. The slot is released while waiting.
func listRecursiveWithRetry(ctx context.Context, list func(ctx context.Context) ([]domain.Node, error), limiter ScanLimiter) ([]domain.Node, error) {
	sem := limiter
	if sem == nil {
		sem = make(ScanLimiter, ScanConcurrency())
	}
	backoff := scanRetryBackoff
	for attempt := 0; ; attempt++ {
		// Hold at the pause gate before taking a limiter
		// slot: a paused side must not starve the other.
		if err := waitGate(ctx); err != nil {
			return nil, err
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		nodes, err := list(ctx)
		<-sem
		if err == nil {
			return nodes, nil
		}
		if attempt >= 3 || !isRateLimitError(err) {
			return nil, err
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		backoff *= 2
	}
}

// scanConcurrency bounds how many folder List calls run at
// once across BOTH sides of a job (they share one limiter).
// The old walk was serial depth-first; v0.72.33 parallelised
// it at 8 per side, which the user judged too aggressive for
// provider rate limits. Since v0.72.34 it is a user setting
// (Settings → 同步默认 → 扫描并行数， 1–8) defaulting to 1 —
// fully serial, the safest against 429s; raise it only on
// drives that tolerate it. The parent-dir creation in run.go
// uses the same bound. The Agent has no settings UI and keeps
// the default 1.
var scanConcurrency atomic.Int32

func init() { scanConcurrency.Store(1) }

// ScanConcurrency is the current List/parent-dir parallelism.
func ScanConcurrency() int {
	n := int(scanConcurrency.Load())
	if n < 1 {
		return 1
	}
	if n > 8 {
		return 8
	}
	return n
}

// SetScanConcurrency applies the user's setting (clamped 1–8).
// Takes effect for the next scan / parent-dir batch.
func SetScanConcurrency(n int) {
	if n < 1 {
		n = 1
	}
	if n > 8 {
		n = 8
	}
	scanConcurrency.Store(int32(n))
}

// scanInto walks ref into snap. Folder listings run
// concurrently (bounded by ScanConcurrency()); the snapshot
// contents and the levels semantics are exactly the serial
// walk's. The first List error cancels the rest and is the
// error returned — a partial snapshot is never handed back as
// complete (Scan drops it on error, as before).
func scanInto(ctx context.Context, p storage.Provider, ref, root string, snap *Snapshot, levels int) error {
	return scanIntoProgress(ctx, p, ref, root, snap, levels, nil, nil)
}

func scanIntoProgress(ctx context.Context, p storage.Provider, ref, root string, snap *Snapshot, levels int, progress ScanProgress, limiter ScanLimiter) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := limiter
	if sem == nil {
		sem = make(ScanLimiter, ScanConcurrency())
	}
	s := &scanner{
		progress: progress,
		p:        p,
		root:     root,
		snap:     snap,
		sem:      sem,
		cancel:   cancel,
	}
	s.walk(ctx, ref, "/", levels)
	s.wg.Wait()
	if s.err == nil {
		// A caller-side cancellation can leave walkers that
		// never listed (blocked on the semaphore): that is a
		// failed scan, not an empty tree.
		s.err = ctx.Err()
	}
	return s.err
}

type scanner struct {
	progress ScanProgress
	dirs     int
	files    int
	p        storage.Provider
	root     string
	snap     *Snapshot
	sem      ScanLimiter
	cancel   context.CancelFunc

	wg  sync.WaitGroup
	mu  sync.Mutex // guards snap.Nodes and err
	err error
}

// walk lists one folder and spawns a goroutine per subfolder.
// The semaphore is held only around the List call itself, never
// while waiting for children, so a deep tree cannot deadlock
// the pool: parents release their slot before their children
// need one.
func (s *scanner) walk(ctx context.Context, ref, disp string, levels int) {
	// Pause holds a spawned walker before it even names its
	// folder in the log; cancel while paused ends it here
	// (scanIntoProgress surfaces ctx.Err()).
	if err := waitGate(ctx); err != nil {
		return
	}
	if s.progress != nil {
		s.mu.Lock()
		dirs, files := s.dirs, s.files
		s.mu.Unlock()
		s.progress(dirs, files, disp)
	}
	children, err := s.listWithRetry(ctx, ref)
	if err != nil {
		if ctx.Err() == nil {
			s.fail(err)
		}
		return
	}
	for _, n := range children {
		// Pause holds the count (and the subfolder spawn
		// below) where it landed: a List that returned just
		// before the pause must not drain its whole batch
		// into the counts while paused. Resume continues
		// this loop — the folder is not re-listed. Cancel
		// while paused ends the walk.
		if err := waitGate(ctx); err != nil {
			return
		}
		// Display path relative to the scan root.
		disp := n.Path
		if s.root != "" {
			rel := strings.Trim(strings.TrimPrefix(strings.Trim(n.Path, "/"), s.root+"/"), "/")
			disp = "/" + rel
		}
		nn := n
		nn.Path = disp
		s.mu.Lock()
		s.snap.Nodes[disp] = nn
		if n.IsDir {
			s.dirs++
		} else {
			s.files++
		}
		dirs, files := s.dirs, s.files
		s.mu.Unlock()
		if s.progress != nil {
			s.progress(dirs, files, "")
		}
		// levels caps how deep the walk goes below ref: 1 lists
		// this level's children only, 2 adds one more level,
		// <= 0 is unlimited (the old recursive Scan).
		if n.IsDir && levels != 1 {
			next := levels
			if next > 0 {
				next--
			}
			s.wg.Add(1)
			go func(ref, disp string, levels int) {
				defer s.wg.Done()
				s.walk(ctx, ref, disp, levels)
			}(n.Ref, disp, next)
		}
	}
}

// scanRetryBackoff is the first wait before retrying a
// rate-limited List; it doubles per retry (v0.72.34). A var so
// tests can shrink it.
var scanRetryBackoff = 2 * time.Second

// isRateLimitError spots provider throttling in a List error.
// Drivers surface it as text ("http: rate limited (429)…",
// "too many requests", Graph's throttling wording); there is no
// typed error to match on.
func isRateLimitError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "rate-limited") ||
		strings.Contains(msg, "too many requests") ||
		strings.Contains(msg, "throttl")
}

// listWithRetry lists one folder, retrying rate-limit errors
// with exponential backoff (up to 3 retries) before giving up.
// The semaphore slot is released while waiting so a throttled
// folder does not block the rest of the scan.
func (s *scanner) listWithRetry(ctx context.Context, ref string) ([]domain.Node, error) {
	backoff := scanRetryBackoff
	for attempt := 0; ; attempt++ {
		// Hold at the pause gate before taking a limiter
		// slot (and before each retry): a paused walker
		// must not consume the shared scan budget.
		if err := waitGate(ctx); err != nil {
			return nil, err
		}
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		children, err := s.p.List(ctx, ref)
		<-s.sem
		if err == nil {
			return children, nil
		}
		if attempt >= 3 || !isRateLimitError(err) {
			return nil, err
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		backoff *= 2
	}
}

// fail records the first error and cancels sibling listings so
// a doomed scan stops paying round-trips.
func (s *scanner) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.cancel()
}

// DefaultExcludeRules is the default exclude list the new-job
// editor prefills (frontend/src/pages/SyncJobs.tsx,
// DEFAULT_EXCLUDE_RULES) and the upload path reuses (v0.32.0):
// one source of truth, so a file the sync engine skips is never
// uploaded by drag-drop or the folder picker either.
var DefaultExcludeRules = []string{
	".DS_Store",
	"Thumbs.db",
	"desktop.ini",
	"._*",
	"*.tmp",
	"~$*",
	".git/",
	"node_modules/",
	"*.log",
}

// Patterns are matched against the base name and the full path.
// Two pattern shapes get directory semantics, because that is what
// users mean when they write them:
//
//   - A trailing slash (".git/", "node_modules/") names a
//     directory: the directory itself and everything under it,
//     at any depth, is excluded. (Before v0.8.3 the trailing
//     slash never matched anything: path.Match needs a full-string
//     match, and neither the base name nor the full path ends in
//     "/".)
//   - A bare name with no glob characters and no slash
//     ("node_modules", ".DS_Store") matches when ANY path segment
//     equals it, so a directory named that way excludes its whole
//     subtree too — not just a file of that name.
//
// Glob patterns ("*.tmp", "._*", "~$*") keep the old behavior:
// path.Match against the base name and the full path.
func Matches(pathStr string, patterns []string) bool {
	base := path.Base(pathStr)
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		// Directory pattern: trailing "/" names a directory and
		// everything under it, at any depth.
		if strings.HasSuffix(pat, "/") {
			if dirNameMatches(pathStr, strings.TrimSuffix(pat, "/")) {
				return true
			}
			continue
		}
		// Bare name (no glob meta, no "/"): matches when any path
		// segment equals it — a directory of that name excludes
		// its whole subtree.
		if !strings.ContainsAny(pat, "*?[\\") && !strings.Contains(pat, "/") {
			if dirNameMatches(pathStr, pat) {
				return true
			}
			continue
		}
		if ok, _ := path.Match(pat, base); ok {
			return true
		}
		if ok, _ := path.Match(pat, pathStr); ok {
			return true
		}
	}
	return false
}

// dirNameMatches reports whether any segment of pathStr equals name
// (so "node_modules" matches "node_modules", "a/node_modules/b.js"
// and "a/node_modules" alike). The base name alone is not enough:
// a file deep under an excluded directory must match too.
func dirNameMatches(pathStr, name string) bool {
	if name == "" {
		return false
	}
	for _, seg := range strings.Split(pathStr, "/") {
		if seg == name {
			return true
		}
	}
	return false
}
