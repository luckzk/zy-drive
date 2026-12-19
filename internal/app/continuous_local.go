// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	syncengine "github.com/luckzk/zy-drive/internal/sync"
)

// Local-source continuous sync: the source is a folder on this
// machine (the "local" pseudo-mount or a provider=local mount),
// watched recursively with fsnotify. Events are only a trigger
// signal — what runs is the same incremental round a manual
// 增量同步 click produces (source rescan vs baseline; a local
// source has no change cursor, so no 免重扫). Semantics mirror
// the three big drives: quiet-window batching
// (continuousDebounce), schedule mutual exclusion (the job's
// Continuous switch, handled by the editor/scheduler), pending
// batches kept across trigger failures, and watcher errors
// shown on the panel instead of pretending to watch.
//
// Two differences are inherent to fsnotify: there is no cursor
// to replay what changed while the app was closed, so every
// watcher start runs one catch-up incremental round after the
// watches are established (events arriving during that round
// are collected and batch into the next one); and macOS
// kqueue holds one fd per watched directory, so the tree is
// capped (localWatchMaxDirs) — past the cap the watcher
// degrades to an honest panel error suggesting 定时 instead of
// exhausting the process fd table. Only directories are
// watched, never files, so the cap counts folders, not files.

var (
	// localWatchMaxDirs caps watched directories per job.
	// A var so tests can inject a small cap.
	localWatchMaxDirs = 8192
	// errLocalWatchTooManyDirs marks the fd-cap degradation.
	errLocalWatchTooManyDirs = errors.New("local watch: too many directories")
)

// localSidePath resolves one job side (mount + ref) to an
// absolute filesystem path when that side is a local folder.
// ok=false means the side is not local (or the mount is
// unknown); err is set when it is local but unresolvable.
func (a *App) localSidePath(mountID, ref string) (string, bool, error) {
	ref = strings.TrimSpace(ref)
	if mountID == domain.LocalMountID {
		p := strings.TrimPrefix(ref, "local://")
		p = strings.TrimPrefix(p, "local:")
		if p == "" {
			p = "/"
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", true, fmt.Errorf("本地源路径无效：%s", ref)
		}
		return abs, true, nil
	}
	m, err := a.MountByID(mountID)
	if err != nil || m == nil || m.Provider != domain.ProviderLocal {
		return "", false, nil
	}
	root := strings.TrimSpace(m.RootRef)
	if root == "" {
		// Mount metadata without a root (older rows): fall
		// back to the live provider's root when it exposes one.
		if p, perr := a.ProviderFor(mountID); perr == nil {
			if rp, ok := p.(interface{ Root() string }); ok {
				root = rp.Root()
			}
		}
	}
	if root == "" {
		return "", true, fmt.Errorf("本地挂载 %q 没有根路径，无法监听", m.DisplayName)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", true, fmt.Errorf("本地挂载根路径无效：%s", root)
	}
	// Mirror the local provider's resolve(): an absolute ref
	// under the root is literal; any other ref is relative to
	// the root (display paths like "/photos" mean root/photos).
	p := strings.TrimPrefix(ref, "local://")
	p = strings.TrimPrefix(p, "local:")
	if p == "" {
		return rootAbs, true, nil
	}
	if filepath.IsAbs(p) {
		clean := filepath.Clean(p)
		if clean == rootAbs || strings.HasPrefix(clean, rootAbs+string(os.PathSeparator)) {
			return clean, true, nil
		}
		p = strings.TrimPrefix(clean, string(os.PathSeparator))
	}
	full := filepath.Join(rootAbs, filepath.FromSlash(strings.Trim(p, "/")))
	if rel, rerr := filepath.Rel(rootAbs, full); rerr != nil || strings.HasPrefix(rel, "..") {
		return "", true, fmt.Errorf("本地源路径超出挂载根目录：%s", ref)
	}
	return full, true, nil
}

// localSourcePath is localSidePath for the job's source.
func (a *App) localSourcePath(job *domain.SyncJob) (string, bool, error) {
	if job == nil {
		return "", false, nil
	}
	return a.localSidePath(job.SrcMount, job.SrcRef)
}

// watchLocal runs the fsnotify watcher loop for one job until
// ctx is cancelled. pending/runFirst carry the persisted batch
// semantics from watch(); the catch-up round on start covers
// both, so they only seed the pending count.
func (w *ContinuousWatcher) watchLocal(ctx context.Context, job *domain.SyncJob, e *watchEntry, state *cache.SyncWatchState, pending int) {
	needCatchUp := true
	for {
		if ctx.Err() != nil {
			return
		}
		root, ok, err := w.app.localSourcePath(job)
		if err == nil && !ok {
			return // source stopped being local; Reconcile owns the switch
		}
		var lw *localTreeWatcher
		if err == nil {
			lw, err = newLocalTreeWatcher(job, root, w.app.localDstInsideSrc(job, root))
		}
		if err != nil {
			// Directory deleted, permission denied, fd cap:
			// say so on the panel and back off — never claim
			// to be watching. Retrying also picks the folder
			// back up when it reappears (volume remounted).
			w.setWatchActive(e, false)
			w.noteError(state, e, pending, err)
			if !sleepCtx(ctx, continuousRetryDelay) {
				return
			}
			continue
		}
		// Remember which tree this state belongs to (the
		// cursor field is otherwise unused for local jobs):
		// a source-path change across restarts is visible in
		// the persisted state instead of silently reusing it.
		state.Cursor = "local:" + root
		w.setWatchActive(e, true)
		w.noteCheck(state, e, pending, "")
		if needCatchUp {
			// fsnotify cannot replay changes made while the
			// app was closed; one incremental round (full
			// when no baseline, via runBatch) catches up.
			// Watches are already established, so changes
			// during the round land in the event channel and
			// batch into the next round instead of being lost.
			batch := pending
			if batch < 1 {
				batch = 1
			}
			if !w.runBatch(ctx, job, e, state, batch, true) {
				lw.close()
				return
			}
			pending = lw.drain()
			w.noteCheck(state, e, pending, "")
		}
		alive, batch := lw.collect(ctx, w, job, e, state, pending)
		pending = batch
		lw.close()
		if !alive {
			return // ctx cancelled
		}
		// collect returned because the tree broke (root gone,
		// watcher error, fd cap hit while adding a new
		// subtree): pending is kept, the error is already on
		// the panel, and re-establishing runs a catch-up
		// round so nothing that changed meanwhile is missed.
		needCatchUp = true
		if !sleepCtx(ctx, continuousRetryDelay) {
			return
		}
	}
}

// localDstInsideSrc returns the local target path when it sits
// strictly inside the source tree: its subtree is neither
// watched nor counted, or every round's own writes would
// retrigger the next round forever (local→local nested).
func (a *App) localDstInsideSrc(job *domain.SyncJob, srcRoot string) string {
	dst, ok, err := a.localSidePath(job.DstMount, EffectiveDstRef(job))
	if err != nil || !ok || dst == srcRoot {
		return ""
	}
	if strings.HasPrefix(dst, srcRoot+string(os.PathSeparator)) {
		return dst
	}
	return ""
}

// localTreeWatcher is one established fsnotify watch over a
// source tree.
type localTreeWatcher struct {
	fw      *fsnotify.Watcher
	root    string
	skipDst string
	exclude []string
	watched map[string]bool
	// pendingErr is a watch-maintenance failure (new subtree
	// over the fd cap) surfaced by collect.
	pendingErr error
}

func newLocalTreeWatcher(job *domain.SyncJob, root, skipDst string) (*localTreeWatcher, error) {
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("本地源文件夹不存在（可能已被删除或移动）：%s", root)
		}
		return nil, fmt.Errorf("本地源文件夹无法访问：%s（%v）", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("本地源不是文件夹，持续同步需要监听文件夹：%s", root)
	}
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("无法启动本地监听：%w", err)
	}
	lw := &localTreeWatcher{
		fw: fw, root: root, skipDst: skipDst,
		exclude: job.Exclude, watched: map[string]bool{},
	}
	if err := lw.addTree(root); err != nil {
		_ = fw.Close()
		return nil, err
	}
	return lw, nil
}

func (lw *localTreeWatcher) close() { _ = lw.fw.Close() }

// relSlash is path relative to the root in slash form, the
// shape sync.Matches expects.
func (lw *localTreeWatcher) relSlash(p string) string {
	rel, err := filepath.Rel(lw.root, p)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

func (lw *localTreeWatcher) excluded(p string) bool {
	if lw.skipDst != "" && (p == lw.skipDst || strings.HasPrefix(p, lw.skipDst+string(os.PathSeparator))) {
		return true
	}
	rel := lw.relSlash(p)
	return rel != "" && rel != "." && syncengine.Matches(rel, lw.exclude)
}

// addTree recursively watches dir and its subdirectories,
// skipping excluded subtrees (node_modules/.git by default —
// they would burn the fd budget for changes sync ignores).
func (lw *localTreeWatcher) addTree(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			// A subdir vanished mid-walk or is unreadable:
			// skip it; its parent watch still reports it
			// coming back, and the round's scan is the truth.
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil // symlinks included: never follow them
		}
		if p != lw.root && lw.excluded(p) {
			return fs.SkipDir
		}
		return lw.add(p)
	})
}

func (lw *localTreeWatcher) add(dir string) error {
	if lw.watched[dir] {
		return nil
	}
	if len(lw.watched) >= localWatchMaxDirs {
		return fmt.Errorf("%w：源文件夹子目录超过 %d 个，监听会耗尽系统文件描述符，已暂停持续同步；请改用定时同步，或缩小源文件夹范围", errLocalWatchTooManyDirs, localWatchMaxDirs)
	}
	if err := lw.fw.Add(dir); err != nil {
		if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOSPC) || strings.Contains(err.Error(), "too many open files") {
			return fmt.Errorf("%w：系统文件描述符不足（%v），已暂停持续同步；请改用定时同步，或缩小源文件夹范围", errLocalWatchTooManyDirs, err)
		}
		return fmt.Errorf("监听文件夹失败：%s（%v）", dir, err)
	}
	lw.watched[dir] = true
	return nil
}

func (lw *localTreeWatcher) removeTree(dir string) {
	for p := range lw.watched {
		if p == dir || strings.HasPrefix(p, dir+string(os.PathSeparator)) {
			_ = lw.fw.Remove(p) // may already be gone; inotify auto-removes
			delete(lw.watched, p)
		}
	}
}

// drain counts events already queued (e.g. during the catch-up
// round) without blocking, applying watch maintenance.
func (lw *localTreeWatcher) drain() int {
	n := 0
	for {
		select {
		case ev, ok := <-lw.fw.Events:
			if !ok {
				return n
			}
			if lw.handleEvent(ev) {
				n++
			}
		default:
			return n
		}
	}
}

// handleEvent maintains watches for one event and reports
// whether it counts as a change worth a round. Errors from
// adding a new subtree are returned via collect's error path
// by recording them on the watcher.
func (lw *localTreeWatcher) handleEvent(ev fsnotify.Event) bool {
	p := filepath.Clean(ev.Name)
	if lw.excluded(p) {
		return false
	}
	if ev.Has(fsnotify.Create) {
		if info, err := os.Lstat(p); err == nil && info.IsDir() {
			// New subdirectory (possibly a moved-in tree):
			// watch it recursively or changes inside it
			// would be invisible.
			if err := lw.addTree(p); err != nil {
				lw.pendingErr = err
			}
		}
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		lw.removeTree(p)
	}
	// Chmod-only noise (metadata touches, our own Chtimes on
	// a local target inside the tree is already excluded)
	// does not change content; the scan would find nothing.
	if ev.Op == fsnotify.Chmod {
		return false
	}
	return true
}

// collect waits for changes, batches them over the quiet
// window, and triggers incremental rounds until ctx ends
// (alive=false) or the tree breaks (alive=true, pending kept,
// error already noted). pending seeds the batch count.
func (lw *localTreeWatcher) collect(ctx context.Context, w *ContinuousWatcher, job *domain.SyncJob, e *watchEntry, state *cache.SyncWatchState, pending int) (bool, int) {
	for {
		if pending == 0 {
			// Idle: block for the first event or error.
			select {
			case <-ctx.Done():
				return false, pending
			case err, ok := <-lw.fw.Errors:
				if !ok {
					return true, pending
				}
				return lw.broke(w, e, state, pending, err)
			case ev, ok := <-lw.fw.Events:
				if !ok {
					return true, pending
				}
				if lw.handleEvent(ev) {
					pending++
				}
				if lw.pendingErr != nil {
					return lw.broke(w, e, state, pending, lw.pendingErr)
				}
				if err := lw.rootGone(); err != nil {
					return lw.broke(w, e, state, pending, err)
				}
				w.noteCheck(state, e, pending, "")
				continue
			}
		}
		// Quiet window: keep collecting until no event for
		// continuousDebounce, so a burst (unpacking an
		// archive, a build) is one round, not hundreds.
		timer := time.NewTimer(continuousDebounce)
		quiet := false
		for !quiet {
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, pending
			case err, ok := <-lw.fw.Errors:
				timer.Stop()
				if !ok {
					return true, pending
				}
				return lw.broke(w, e, state, pending, err)
			case ev, ok := <-lw.fw.Events:
				if !ok {
					timer.Stop()
					return true, pending
				}
				if lw.handleEvent(ev) {
					pending++
					w.noteCheck(state, e, pending, "")
				}
				if lw.pendingErr != nil {
					timer.Stop()
					return lw.broke(w, e, state, pending, lw.pendingErr)
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(continuousDebounce)
			case <-timer.C:
				quiet = true
			}
		}
		if err := lw.rootGone(); err != nil {
			return lw.broke(w, e, state, pending, err)
		}
		if !w.runBatch(ctx, job, e, state, pending, true) {
			return false, pending
		}
		// Events that arrived during the round batch into
		// the next one; the loop's quiet window applies.
		pending = lw.drain()
		if lw.pendingErr != nil {
			return lw.broke(w, e, state, pending, lw.pendingErr)
		}
		w.noteCheck(state, e, pending, "")
	}
}

// broke records the watcher failure honestly (panel shows
// 未监听 + the error) and keeps the pending batch for the
// catch-up round after re-establishing.
func (lw *localTreeWatcher) broke(w *ContinuousWatcher, e *watchEntry, state *cache.SyncWatchState, pending int, err error) (bool, int) {
	if pending < 1 {
		pending = 1 // something changed/broke; the catch-up round must run
	}
	w.setWatchActive(e, false)
	w.noteError(state, e, pending, err)
	return true, pending
}

func (lw *localTreeWatcher) rootGone() error {
	if _, err := os.Stat(lw.root); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("本地源文件夹不存在（可能已被删除或移动）：%s", lw.root)
		}
		return fmt.Errorf("本地源文件夹无法访问：%s（%v）", lw.root, err)
	}
	return nil
}
