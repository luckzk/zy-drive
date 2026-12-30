// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	stdsync "sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/fileops"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// Download fetches a file to a local path. It writes to
// "<path>.part" first and atomically renames on success, so a
// half-downloaded file never impersonates a complete one.
func (a *App) Download(ctx context.Context, mountID, ref, localPath string) error {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return err
	}
	rc, err := p.OpenRead(ctx, ref)
	if err != nil {
		// Human sentence to the caller; the raw provider error
		// stays in the backend log for diagnosis.
		log.Printf("transfer: download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: %s", humanCloudError("下载", providerKindOf(a, mountID), err))
	}
	defer rc.Close()
	partPath := localPath + ".part"
	f, err := os.Create(partPath)
	if err != nil {
		log.Printf("transfer: download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: %s", humanCloudError("下载", providerKindOf(a, mountID), err))
	}
	_, copyErr := io.Copy(f, rc)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		log.Printf("transfer: download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), copyErr)
		return fmt.Errorf("app: %s", humanCloudError("下载", providerKindOf(a, mountID), copyErr))
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		log.Printf("transfer: download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), closeErr)
		return fmt.Errorf("app: %s", humanCloudError("下载", providerKindOf(a, mountID), closeErr))
	}
	if err := os.Rename(partPath, localPath); err != nil {
		_ = os.Remove(partPath)
		log.Printf("transfer: download mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: %s", humanCloudError("下载", providerKindOf(a, mountID), err))
	}
	return nil
}

// Upload streams a local file to the cloud. The file is streamed, not
// loaded into memory. When the destination implements
// storage.ResumableUploader (Drime, v0.9.1) the upload resumes from
// the next missing part instead of restarting from zero.
func (a *App) Upload(ctx context.Context, mountID, ref, localPath string) (domain.Node, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return domain.Node{}, err
	}
	f, err := os.Open(localPath)
	if err != nil {
		log.Printf("transfer: upload mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return domain.Node{}, fmt.Errorf("app: %s", humanCloudError("上传", providerKindOf(a, mountID), err))
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		log.Printf("transfer: upload mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return domain.Node{}, fmt.Errorf("app: %s", humanCloudError("上传", providerKindOf(a, mountID), err))
	}
	ctx = storage.WithUploadModTime(ctx, st.ModTime())
	if ru, ok := p.(storage.ResumableUploader); ok {
		node, err := ru.UploadResumable(ctx, ref, f, st.Size())
		if err != nil {
			log.Printf("transfer: upload mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			return domain.Node{}, fmt.Errorf("app: %s", humanCloudError("上传", providerKindOf(a, mountID), err))
		}
		a.invalidateContentCache(mountID, ref)
		return node, nil
	}
	node, err := p.Upload(ctx, ref, f, st.Size())
	if err != nil {
		log.Printf("transfer: upload mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return domain.Node{}, fmt.Errorf("app: %s", humanCloudError("上传", providerKindOf(a, mountID), err))
	}
	a.invalidateContentCache(mountID, ref)
	return node, nil
}

// Copy enqueues a cross-cloud copy: source streams into the target
// through io.Pipe, never staged on local disk. The transfer queue owns
// progress, pause, retry and persistence.
func (a *App) Copy(ctx context.Context, srcMount, srcRef, dstMount, dstRef string) (*domain.Transfer, error) {
	if _, err := a.ProviderFor(srcMount); err != nil {
		return nil, err
	}
	if _, err := a.ProviderFor(dstMount); err != nil {
		return nil, err
	}
	t := &domain.Transfer{
		Kind:     domain.TransferCopy,
		SrcMount: srcMount, SrcRef: srcRef,
		DstMount: dstMount, DstRef: dstRef,
	}
	// DisplayName is best-effort (v0.53.0): the source node name
	// for the dock title; a Stat failure leaves it empty and
	// the UI falls back to the ref.
	if src, err := a.ProviderFor(srcMount); err == nil {
		if node, err := src.Stat(ctx, srcRef); err == nil {
			t.DisplayName = node.Name
		}
	}
	if err := a.Queue.Enqueue(t); err != nil {
		return nil, err
	}
	return t, nil
}

// BatchResult is the single return value of BatchDownload/BatchCopy:
// the queued transfers plus the selections that never entered the
// queue, with a human reason each. The RPC layer allows at most one
// value plus an error, so both travel together.
type BatchResult struct {
	Transfers []*domain.Transfer `json:"transfers"`
	Skipped   []UploadSkipped    `json:"skipped"`
}

// batchEntry is one file resolved from the user's selection: the
// provider ref to read, the path relative to the selection root
// (so a folder keeps its structure at the destination), the size
// when the driver knows it (-1 becomes 0 at enqueue time), and
// the file name for the transfer dock title (v0.53.0).
type batchEntry struct {
	srcRef string
	rel    string
	size   int64
	name   string
}

// BatchDownload enqueues one download transfer per selected file
// into destDir (folders keep their structure: downloading folder
// "photos" creates destDir/photos/...). Files already downloaded
// are never re-queued by a retry — only failed/interrupted ones
// are (see Queue.Requeue). A single file still restarts from the
// beginning on retry: the DOWNLOAD side has no ranged reads (only
// Drime UPLOAD resumes mid-file, v0.9.1), so a mid-download resume
// is not possible in this version.
func (a *App) BatchDownload(ctx context.Context, mountID string, refs []string, destDir string) (*BatchResult, error) {
	if len(refs) == 0 {
		return nil, fmt.Errorf("app: 请先选要下载的文件或文件夹")
	}
	if err := checkDownloadDir(destDir); err != nil {
		return nil, err
	}
	src, err := a.ProviderFor(mountID)
	if err != nil {
		return nil, err
	}
	entries, skipped := a.expandBatchRefs(ctx, src, refs, "下载", providerKindOf(a, mountID), "transfer")
	res := &BatchResult{Transfers: []*domain.Transfer{}, Skipped: skipped}
	used := map[string]bool{}
	for _, e := range entries {
		dstPath := filepath.Join(destDir, filepath.FromSlash(e.rel))
		if used[dstPath] {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: e.srcRef, Reason: "这次批量里已有同名目标，会互相覆盖，已跳过"})
			continue
		}
		used[dstPath] = true
		t := &domain.Transfer{
			Kind:     domain.TransferDownload,
			SrcMount: mountID, SrcRef: e.srcRef,
			DstMount: domain.LocalMountID, DstRef: dstPath,
			DisplayName: e.name,
			Size:        max(int64(0), e.size),
		}
		if err := a.Queue.Enqueue(t); err != nil {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: e.srcRef, Reason: queueSkippedReason("transfer", e.srcRef, err)})
			continue
		}
		res.Transfers = append(res.Transfers, t)
	}
	return res, nil
}

// BatchCopy enqueues one cross-cloud copy per selected file into
// dstRef on dstMount (folders keep their structure). Cross-mount
// copies stream through io.Pipe and never touch local disk (see
// executeCopy); same-mount copies on a Copier driver (S3, Dropbox)
// run server-side instead, with no download at all. A selection
// whose destination is the file itself is skipped: copying a file
// onto itself would truncate the source while it is being read.
func (a *App) BatchCopy(ctx context.Context, srcMount string, refs []string, dstMount, dstRef string) (*BatchResult, error) {
	if len(refs) == 0 {
		return nil, fmt.Errorf("app: 请先选要复制的文件或文件夹")
	}
	src, err := a.ProviderFor(srcMount)
	if err != nil {
		return nil, err
	}
	if _, err := a.ProviderFor(dstMount); err != nil {
		return nil, err
	}
	entries, skipped := a.expandBatchRefs(ctx, src, refs, "复制", providerKindOf(a, srcMount), "transfer")
	res := &BatchResult{Transfers: []*domain.Transfer{}, Skipped: skipped}
	used := map[string]bool{}
	for _, e := range entries {
		dst := joinRef(dstRef, e.rel)
		if srcMount == dstMount && dst == e.srcRef {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: e.srcRef, Reason: "源和目标是同一个文件，不能复制到自己身上"})
			continue
		}
		if used[dst] {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: e.srcRef, Reason: "这次批量里已有同名目标，会互相覆盖，已跳过"})
			continue
		}
		used[dst] = true
		t := &domain.Transfer{
			Kind:     domain.TransferCopy,
			SrcMount: srcMount, SrcRef: e.srcRef,
			DstMount: dstMount, DstRef: dst,
			DisplayName: e.name,
			Size:        max(int64(0), e.size),
		}
		if err := a.Queue.Enqueue(t); err != nil {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: e.srcRef, Reason: queueSkippedReason("transfer", e.srcRef, err)})
			continue
		}
		res.Transfers = append(res.Transfers, t)
	}
	return res, nil
}

// CancelTransfer cancels one queued or running transfer (v0.53.0).
// A running (or paused) transfer stops through the worker's
// context — runOne marks it cancelled when the executor returns;
// a queued one is marked cancelled directly so the worker never
// picks it up. Finished transfers (completed / failed / cancelled /
// interrupted) cannot be cancelled.
func (a *App) CancelTransfer(ctx context.Context, id string) (*domain.Transfer, error) {
	t, ok := a.Queue.Get(id)
	if !ok {
		return nil, fmt.Errorf("app: 找不到这个传输任务")
	}
	switch t.Status {
	case domain.TransferRunning, domain.TransferPaused:
		if a.Worker == nil {
			return nil, fmt.Errorf("app: 传输服务未启动，无法取消")
		}
		a.Worker.Cancel(id)
		// The cancellation is asynchronous: runOne marks the
		// transfer cancelled once the executor notices the
		// context. Wait (bounded, 2s) so the returned row
		// reflects the outcome instead of still saying
		// "running" — the dock re-polls anyway, this just
		// makes the first refresh honest.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cur, ok := a.Queue.Get(id); ok && cur.Status != domain.TransferRunning && cur.Status != domain.TransferPaused {
				return cur, nil
			}
			select {
			case <-ctx.Done():
				cur, _ := a.Queue.Get(id)
				return cur, nil
			case <-time.After(25 * time.Millisecond):
			}
		}
	case domain.TransferQueued:
		if err := a.Queue.SetStatus(id, domain.TransferCancelled, "已取消"); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("app: 这个传输已经结束，不能取消")
	}
	t2, _ := a.Queue.Get(id)
	return t2, nil
}

// RetryTransfer re-queues one failed/cancelled/interrupted transfer.
// Completed transfers are never re-run: a batch retry only moves
// what did not finish.
func (a *App) RetryTransfer(ctx context.Context, id string) (*domain.Transfer, error) {
	return a.Queue.Requeue(id)
}

// RetryFailedTransfers re-queues every failed/cancelled/interrupted
// transfer and returns how many were re-queued.
func (a *App) RetryFailedTransfers() (int, error) {
	n := 0
	for _, t := range a.Queue.List() {
		switch t.Status {
		case domain.TransferFailed, domain.TransferCancelled, domain.TransferInterrupted:
			if _, err := a.Queue.Requeue(t.ID); err == nil {
				n++
			}
		}
	}
	return n, nil
}

// skippedReason logs the raw error behind a Skipped/Failed entry
// and returns the human sentence the UI shows. what names the
// action the user attempted ("下载"/"复制"/"移动"/"上传"); tag is
// the log prefix ("transfer" for batch paths, "move" for
// MoveNodes). The raw error never rides along in the reason
// itself — diagnosis stays in the backend log.
func skippedReason(tag, what string, kind domain.ProviderKind, ref string, err error) string {
	log.Printf("%s: %s: %v", tag, what, err)
	return humanCloudError(what, kind, err)
}

// queueSkippedReason is skippedReason for a local queue failure:
// Enqueue only fails on a local persistence error, never on a
// provider error, so there is no provider sentence to map — a
// plain retry prompt, with the raw error in the log.
func queueSkippedReason(tag, ref string, err error) string {
	log.Printf("%s: enqueue: %v", tag, err)
	return "加入传输队列失败，请重试"
}

// expandBatchRefs resolves the user's selection (files and folders)
// into individual files. Folders are walked recursively; a folder
// keeps its name as the top of the relative path, so downloading
// "photos" yields "photos/a.jpg", not a flattened "a.jpg". A ref
// that cannot be read is skipped with a reason instead of failing
// the whole batch. what/kind name the action and provider for the
// human reason (see skippedReason); tag is the log prefix.
//
// Stat/List calls fan out bounded-parallel (4 wide, one mount):
// expanding a big folder selection used to list subfolders one
// round-trip at a time before a single transfer was queued.
// Results keep the old depth-first order via an index-path key
// per node, so queue order and same-name dedupe are unchanged.
const expandBatchConcurrency = 4

func (a *App) expandBatchRefs(ctx context.Context, src storage.Provider, refs []string, what string, kind domain.ProviderKind, tag string) ([]batchEntry, []UploadSkipped) {
	type keyedEntry struct {
		key   []int
		entry batchEntry
	}
	type keyedSkip struct {
		key  []int
		skip UploadSkipped
	}
	var mu stdsync.Mutex
	var keyed []keyedEntry
	var keyedSkips []keyedSkip
	addEntry := func(key []int, e batchEntry) {
		mu.Lock()
		keyed = append(keyed, keyedEntry{key, e})
		mu.Unlock()
	}
	addSkip := func(key []int, sk UploadSkipped) {
		mu.Lock()
		keyedSkips = append(keyedSkips, keyedSkip{key, sk})
		mu.Unlock()
	}
	// One semaphore caps Stat AND List together: the top-level
	// Stat fan-out and the recursive List fan-out used to each
	// run expandBatchConcurrency wide, so a folder selection
	// actually hit the provider 8-wide against the declared 4.
	sem := make(chan struct{}, expandBatchConcurrency)
	var wg stdsync.WaitGroup
	// walk lists one folder; subfolders recurse in parallel
	// under the shared semaphore (held only around the List
	// call itself, never while waiting on children — holding
	// it across the recursion would deadlock at depth > cap).
	var walk func(dir domain.Node, prefix string, key []int)
	walk = func(dir domain.Node, prefix string, key []int) {
		defer wg.Done()
		// walk runs on its own goroutine, outside both the RPC
		// recover and parallelDo's: a panicking List must skip
		// this folder, not crash the core.
		defer func() {
			if r := recover(); r != nil {
				log.Printf("%s: expand list panic: %v", tag, r)
				addSkip(key, UploadSkipped{Path: dir.Ref, Reason: skippedReason(tag, "打开这个文件夹", kind, dir.Ref, fmt.Errorf("expand list panicked: %v", r))})
			}
		}()
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			addSkip(key, UploadSkipped{Path: dir.Ref, Reason: skippedReason(tag, "打开这个文件夹", kind, dir.Ref, ctx.Err())})
			return
		}
		children, err := func() ([]domain.Node, error) {
			defer func() { <-sem }()
			return src.List(ctx, dir.Ref)
		}()
		if err != nil {
			addSkip(key, UploadSkipped{Path: dir.Ref, Reason: skippedReason(tag, "打开这个文件夹", kind, dir.Ref, err)})
			return
		}
		for i, ch := range children {
			rel := ch.Name
			if prefix != "" {
				rel = prefix + "/" + ch.Name
			}
			childKey := append(append([]int{}, key...), i)
			if ch.IsDir {
				wg.Add(1)
				go walk(ch, rel, childKey)
				continue
			}
			addEntry(childKey, batchEntry{srcRef: ch.Ref, rel: rel, size: ch.Size, name: ch.Name})
		}
	}
	panicErrs := parallelDo(ctx, len(refs), expandBatchConcurrency, func(i int) {
		ref := refs[i]
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			addSkip([]int{i}, UploadSkipped{Path: ref, Reason: skippedReason(tag, what, kind, ref, ctx.Err())})
			return
		}
		node, err := func() (domain.Node, error) {
			defer func() { <-sem }()
			return src.Stat(ctx, ref)
		}()
		if err != nil {
			addSkip([]int{i}, UploadSkipped{Path: ref, Reason: skippedReason(tag, what, kind, ref, err)})
			return
		}
		if !node.IsDir {
			addEntry([]int{i}, batchEntry{srcRef: node.Ref, rel: node.Name, size: node.Size, name: node.Name})
			return
		}
		prefix := node.Name
		if ref == "" || ref == "/" {
			prefix = ""
		}
		wg.Add(1)
		go walk(node, prefix, []int{i})
	})
	// A panicking Stat recorded nothing for its ref; surface it
	// as a skip instead of silently dropping the selection.
	for i, err := range panicErrs {
		if err != nil {
			addSkip([]int{i}, UploadSkipped{Path: refs[i], Reason: skippedReason(tag, what, kind, refs[i], err)})
		}
	}
	wg.Wait()
	lessKey := func(a, b []int) bool {
		for i := 0; i < len(a) && i < len(b); i++ {
			if a[i] != b[i] {
				return a[i] < b[i]
			}
		}
		return len(a) < len(b)
	}
	sort.Slice(keyed, func(i, j int) bool { return lessKey(keyed[i].key, keyed[j].key) })
	sort.Slice(keyedSkips, func(i, j int) bool { return lessKey(keyedSkips[i].key, keyedSkips[j].key) })
	entries := make([]batchEntry, 0, len(keyed))
	for _, k := range keyed {
		entries = append(entries, k.entry)
	}
	var skipped []UploadSkipped
	for _, k := range keyedSkips {
		skipped = append(skipped, k.skip)
	}
	return entries, skipped
}

// TransferQueue exposes the queue for the UI (list, pause, cancel).
func (a *App) Transfers() []*domain.Transfer {
	items := a.Queue.List()
	// v0.71.0: while a vault is locked its transfer rows show
	// placeholders, not plaintext names/refs.
	for _, t := range items {
		_, srcLocked, _ := a.vaultLockedState(t.SrcMount)
		_, dstLocked, _ := a.vaultLockedState(t.DstMount)
		if srcLocked {
			t.SrcRef = "<vault>"
		}
		if dstLocked {
			t.DstRef = "<vault>"
		}
		if srcLocked || dstLocked {
			t.DisplayName = "保险库文件"
			t.Error = ""
		}
	}
	return items
}

// UploadSkipped is one dropped path that never entered the transfer
// queue (unreadable, too big, ...), with a human reason. The UI shows
// these inline instead of silently dropping files.
type UploadSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// UploadResult is the single return value of UploadFiles: the RPC layer
// allows at most one value plus an error, so the transfers and the
// skipped list travel together. Transfers are queued, not finished:
// the worker executes them asynchronously and Transfers() shows live
// progress (the dock polls it every 5s).
type UploadResult struct {
	Transfers []*domain.Transfer `json:"transfers"`
	Skipped   []UploadSkipped    `json:"skipped"`
	// Excluded counts files the sync default exclude rules
	// (sync.DefaultExcludeRules: .DS_Store, Thumbs.db, .git/, ...)
	// kept out of the queue (v0.32.0). The UI reports the count
	// instead of listing every skipped junk file.
	Excluded int `json:"excluded"`
}

// UploadFiles enqueues files dropped on the window for upload into
// the given directory ref. Directories are walked recursively and the
// folder itself is recreated on the target, so dropping "照片" keeps
// "照片/a.jpg" instead of flattening it to "a.jpg". Each file is checked against the mount's
// Caps.MaxFileSize (0 = unlimited) before it is queued: oversize
// files land in Skipped with a human reason instead of failing
// halfway through the upload. Unknown mounts fail the whole call;
// unreadable paths only skip themselves.
func (a *App) UploadFiles(ctx context.Context, mountID, ref string, paths []string) (*UploadResult, error) {
	m, err := a.MountByID(mountID)
	if err != nil {
		return nil, err
	}
	if _, err := a.ProviderFor(mountID); err != nil {
		return nil, err
	}
	res := &UploadResult{Transfers: []*domain.Transfer{}, Skipped: []UploadSkipped{}}
	for _, p := range paths {
		a.expandDrop(ctx, m, ref, p, res)
	}
	return res, nil
}

// expandDrop resolves one dropped path (file or directory) into queued
// upload transfers. Directories are walked recursively; the folder
// itself is recreated on the target, so dropping "照片" keeps
// "照片/a.jpg" instead of flattening it to "a.jpg". A directory
// that ends up with no kept file (empty, or everything excluded)
// is created on the target with one Mkdir instead of landing in
// Skipped as "文件夹是空的" (v0.32.0, folder upload): an empty
// folder the user picked is a folder they want, not an error.
//
// Exclusion (v0.32.0): every file is checked against the sync
// default exclude rules (sync.DefaultExcludeRules — .DS_Store,
// Thumbs.db, desktop.ini, ._* , *.tmp, ~$*, .git/, node_modules/,
// *.log) before it is queued. Matches are counted in
// res.Excluded, never uploaded, and never listed one by one in
// Skipped — a node_modules tree would otherwise flood it. The
// match runs on the path relative to the picked root, so a
// ".git" directory excludes its whole subtree (sync.Matches
// matches any path segment for bare names / trailing-slash
// directory rules).
func (a *App) expandDrop(ctx context.Context, m *domain.Mount, dirRef, p string, res *UploadResult) {
	info, err := os.Stat(p)
	if err != nil {
		res.Skipped = append(res.Skipped, UploadSkipped{Path: p, Reason: skippedReason("transfer", "上传", m.Provider, p, err)})
		return
	}
	if !info.IsDir() {
		if sync.Matches(filepath.Base(p), sync.DefaultExcludeRules) {
			res.Excluded++
			return
		}
		a.queueUpload(m, dirRef, p, filepath.Base(p), info.Size(), res)
		return
	}
	base := filepath.Base(p)
	// dirs tracks every directory seen, keyed by its path relative
	// to p ("." = p itself, the key filepath.Rel returns for the
	// walk root), and whether it held a kept file.
	// A directory with no kept file gets one Mkdir after the walk.
	dirs := map[string]bool{".": false}
	_ = filepath.WalkDir(p, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: fp, Reason: skippedReason("transfer", "上传", m.Provider, fp, err)})
			return nil
		}
		rel, rerr := filepath.Rel(p, fp)
		if rerr != nil {
			log.Printf("transfer: upload path=%s: %v", fp, rerr)
			res.Skipped = append(res.Skipped, UploadSkipped{Path: fp, Reason: "算不出相对路径，请重试"})
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			dirs[relSlash] = false
			return nil
		}
		// os.Stat (not the lstat from WalkDir) so a symlink to a file
		// uploads the target's content with the target's size.
		st, err := os.Stat(fp)
		if err != nil {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: fp, Reason: skippedReason("transfer", "上传", m.Provider, fp, err)})
			return nil
		}
		if st.IsDir() {
			// A symlink to a directory: WalkDir does not follow it.
			res.Skipped = append(res.Skipped, UploadSkipped{Path: fp, Reason: "文件夹链接暂不支持上传"})
			return nil
		}
		if sync.Matches(relSlash, sync.DefaultExcludeRules) {
			res.Excluded++
			return nil
		}
		rel = filepath.Join(base, rel)
		// Every ancestor directory of a kept file held a file.
		for dir := filepath.Dir(relSlash); ; dir = filepath.Dir(dir) {
			dirs[dir] = true
			if dir == "." || dir == "" {
				break
			}
		}
		a.queueUpload(m, dirRef, fp, filepath.ToSlash(rel), st.Size(), res)
		return nil
	})
	// Create the directories that held no kept file (empty folders,
	// or folders whose files were all excluded). Best-effort per
	// directory: a failure only fails itself, in Skipped.
	dst, err := a.ProviderFor(m.ID)
	if err != nil {
		return // UploadFiles already proved the provider loads; unreachable.
	}
	// Empty directories are created layer by layer (shallow
	// first, bounded-parallel 4 wide within a layer): Mkdir
	// on most drivers needs the parent to exist, so firing
	// a/b/c and a/b concurrently raced — the deep one failed
	// "parent not found" depending on scheduling, and a
	// retry of the same drop could fail the same way. Each
	// directory also creates its whole ancestor chain under
	// dirRef (an empty folder inside a folder that held files
	// has ancestors nobody else creates synchronously — the
	// file uploads only make them later, in the worker).
	// Results land in indexed slots, so Skipped order is the
	// sorted directory order, not completion order; one
	// failure stays its own.
	type emptyDir struct{ relSlash, target, targetRef string }
	var empties []emptyDir
	for relSlash, hasFile := range dirs {
		if hasFile {
			continue
		}
		// A directory the exclude rules name (.git/,
		// node_modules/) is not created either: an empty .git
		// folder on the target is the same junk as the files
		// inside it. Only genuinely empty user folders are
		// recreated.
		if relSlash != "." && sync.Matches(relSlash, sync.DefaultExcludeRules) {
			continue
		}
		target := base
		if relSlash != "." {
			target = base + "/" + relSlash
		}
		empties = append(empties, emptyDir{relSlash, target, joinRef(dirRef, target)})
	}
	sort.Slice(empties, func(i, j int) bool { return empties[i].relSlash < empties[j].relSlash })
	mkdirErrs := make([]error, len(empties))
	depthOf := func(e emptyDir) int {
		if e.relSlash == "." {
			return 0
		}
		return strings.Count(e.relSlash, "/") + 1
	}
	byDepth := map[int][]int{}
	maxDepth := 0
	for i, e := range empties {
		d := depthOf(e)
		byDepth[d] = append(byDepth[d], i)
		if d > maxDepth {
			maxDepth = d
		}
	}
	for d := 0; d <= maxDepth; d++ {
		layer := byDepth[d]
		if len(layer) == 0 {
			continue
		}
		// Same depth = no ancestor relation within the layer,
		// so parallel creation cannot race a parent; the
		// next layer starts only after this one finished.
		panicErrs := parallelDo(ctx, len(layer), expandBatchConcurrency, func(k int) {
			i := layer[k]
			mkdirErrs[i] = mkdirChain(ctx, dst, dirRef, empties[i].target)
		})
		for k, err := range panicErrs {
			if err != nil && mkdirErrs[layer[k]] == nil {
				mkdirErrs[layer[k]] = err
			}
		}
	}
	for i, e := range empties {
		if mkdirErrs[i] != nil {
			log.Printf("transfer: upload mkdir mount=%s ref=%s: %v", m.ID, logRef(m.ID, e.targetRef), mkdirErrs[i])
			res.Skipped = append(res.Skipped, UploadSkipped{Path: filepath.Join(p, filepath.FromSlash(e.relSlash)), Reason: humanCloudError("新建文件夹", m.Provider, mkdirErrs[i])})
		}
	}
}

// queueUpload checks the size cap and enqueues one file.
func (a *App) queueUpload(m *domain.Mount, dirRef, localPath, rel string, size int64, res *UploadResult) {
	if max := m.Caps.MaxFileSize; max > 0 && size > max {
		res.Skipped = append(res.Skipped, UploadSkipped{
			Path:   localPath,
			Reason: fmt.Sprintf("文件太大（%s），这个网盘单个文件最多 %s", formatBytes(size), formatBytes(max)),
		})
		return
	}
	t := &domain.Transfer{
		Kind:     domain.TransferUpload,
		SrcMount: domain.LocalMountID, SrcRef: localPath,
		DstMount: m.ID, DstRef: joinRef(dirRef, rel),
		DisplayName: filepath.Base(localPath),
		Size:        size,
	}
	if err := a.Queue.Enqueue(t); err != nil {
		res.Skipped = append(res.Skipped, UploadSkipped{Path: localPath, Reason: queueSkippedReason("transfer", localPath, err)})
		return
	}
	res.Transfers = append(res.Transfers, t)
}

// joinRef joins a destination directory ref with a slash-separated
// relative path. Refs are slash paths on every driver (Drive resolves
// them to folder IDs internally), so this is slash joining — but
// path.Join would clean "" to ".", so it is hand-rolled.
func joinRef(dir, rel string) string {
	dir = strings.TrimSuffix(strings.TrimSpace(dir), "/")
	rel = strings.TrimPrefix(rel, "/")
	if dir == "" || dir == "/" {
		return rel
	}
	return dir + "/" + rel
}

// formatBytes renders a byte count for humans ("1.2 GB", "10 B").
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ExecuteTransfer is the transfer.Worker executor: one implementation
// for every queued move, so the desktop entry point and the tests all
// run the same code. Uploads stream the local file through the
// destination driver (never loaded into memory); copies stream source
// into target through io.Pipe (never staged on disk). report gets
// throttled byte progress for the queue / dock.
func (a *App) ExecuteTransfer(ctx context.Context, t *domain.Transfer, report func(done, speedBps int64)) error {
	switch t.Kind {
	case domain.TransferUpload:
		return a.executeUpload(ctx, t, report)
	case domain.TransferCopy:
		return a.executeCopy(ctx, t, report)
	case domain.TransferDownload:
		return a.executeDownload(ctx, t, report)
	default:
		return fmt.Errorf("app: 不支持这个传输类型")
	}
}

// executeDownload streams one file to a local path, through
// "<path>.part" with an atomic rename (same discipline as the
// blocking Download). A retry of an interrupted download removes
// the stale .part and restarts that file: no provider offers ranged
// reads yet, so a mid-file resume is not possible in this version
// — the batch as a whole still never re-downloads files that
// already finished (see Queue.Requeue).
func (a *App) executeDownload(ctx context.Context, t *domain.Transfer, report func(done, speedBps int64)) error {
	if t.DstMount != domain.LocalMountID {
		return fmt.Errorf("app: 下载目标必须是本机文件夹")
	}
	// GPG 解密下载 (v0.69.0): resolve the key/passphrase before
	// opening the stream, so a locked key fails fast with a
	// human sentence instead of after a full ciphertext
	// download. The one-shot in-memory secrets are dropped
	// when this run ends, success or failure.
	isGPG := t.GPGKeyID != "" || a.gpgHasSymPass(t.ID)
	var gpgEntity *openpgp.Entity
	var gpgSymPass string
	if isGPG {
		var cleanup func()
		var humanErr string
		gpgEntity, gpgSymPass, cleanup, humanErr = a.gpgTransferDecryptSetup(t)
		defer cleanup()
		if humanErr != "" {
			return errors.New(humanErr)
		}
	}
	src, err := a.ProviderFor(t.SrcMount)
	if err != nil {
		// ProviderFor failures (unknown mount, expired auth,
		// unloadable mount) land in Transfer.Error verbatim, so
		// they get the human sentence here, not the raw error.
		// Raw error stays in the backend log.
		log.Printf("transfer: download mount=%s ref=%s: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), err)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), err))
	}
	rc, err := src.OpenRead(ctx, t.SrcRef)
	if err != nil {
		// This error lands in Transfer.Error, which the transfer
		// dock renders verbatim (no "app:" stripping, unlike
		// RPC errors) — so no prefix here, just the human
		// sentence. Raw error stays in the backend log.
		log.Printf("transfer: download mount=%s ref=%s: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), err)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), err))
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(t.DstRef), 0o755); err != nil {
		log.Printf("transfer: download dst=%s: %v", logRef(t.SrcMount, t.DstRef), err)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), err))
	}
	partPath := t.DstRef + ".part"
	_ = os.Remove(partPath)
	f, err := os.Create(partPath)
	if err != nil {
		log.Printf("transfer: download dst=%s: %v", logRef(t.SrcMount, partPath), err)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), err))
	}
	var copyErr error
	if isGPG {
		// Progress counts ciphertext bytes off the wire; the
		// plaintext written is smaller, which is fine — the bar
		// tracks the download, not the output file.
		copyErr = decryptGPGStream(f, newProgressReader(rc, report, a.transferLimiter), gpgEntity, gpgSymPass)
	} else {
		_, copyErr = io.Copy(f, newProgressReader(rc, report, a.transferLimiter))
	}
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		if he, ok := copyErr.(*gpgHumanError); ok {
			log.Printf("transfer: gpg decrypt download mount=%s ref=%s: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), he.raw)
			return errors.New(he.msg)
		}
		log.Printf("transfer: download mount=%s ref=%s: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), copyErr)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), copyErr))
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		log.Printf("transfer: download mount=%s ref=%s: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), closeErr)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), closeErr))
	}
	if err := os.Rename(partPath, t.DstRef); err != nil {
		_ = os.Remove(partPath)
		log.Printf("transfer: download dst=%s: %v", logRef(t.SrcMount, t.DstRef), err)
		return errors.New(humanCloudError("下载", providerKindOf(a, t.SrcMount), err))
	}
	report(t.Size, 0)
	if t.GPGKeyID != "" && t.GPGKeyID != gpgSymmetricMarker && a.DB != nil {
		_ = a.DB.TouchGPGKeyLastUsed(t.GPGKeyID, time.Now())
	}
	// v0.32.0 recents: a finished download is a user touch
	// (sync runs never come through here).
	a.recordRecentForPath(ctx, t.SrcMount, t.SrcRef, string(cache.RecentDownload))
	return nil
}

// resumeSnapshot is the start-of-attempt resume bookkeeping for
// one upload: a snapshot of the persisted session as it looked
// when the attempt began. The driver re-verifies the parts
// against the server inside UploadResumable, so the display
// layer accepts this snapshot semantic — it never drives the
// resume itself.
type resumeSnapshot struct {
	sessionID    string
	doneParts    int
	totalParts   int
	partSize     int64
	resumedBytes int64
	resumed      bool
}

// recordResumeSnapshot loads the persisted upload session for
// (t.DstMount, t.DstRef, t.Size) and records its start-of-attempt
// state on the transfer via Queue.RecordResume (persisted, so the
// dock shows it and it survives a restart). Best-effort by
// design: any failure — no DB, no session row, a load error, a
// non-resumable session, or a session owned by another driver —
// leaves the upload itself untouched. But "leaves the upload
// untouched" is not "leaves the display untouched": every skip
// clears the transfer's stale resume fields (see
// clearResumeSnapshot), so a previous attempt's Resumed=true /
// DoneParts / TotalParts can never survive into an attempt that
// has no usable session (or takes the plain path).
// SessionID is the LOCAL session key (e.g. "drime-<sha256>"),
// never s.RemoteID: that is the server-side handle and must
// never enter a Transfer record.
//
// A session only counts when it could actually resume: it must
// not be past ExpiresAt, must carry the server handle (RemoteID),
// must be for this exact file size (TotalSize == t.Size), and
// its PartSize must match the destination driver's current part
// size (Box excepted: Box picks the part size per session
// server-side, so its Caps.MinPartSize is only a typical value,
// not the session's geometry — the driver itself reconciles
// PartSize against the live session instead).
func (a *App) recordResumeSnapshot(t *domain.Transfer, done int64) (resumeSnapshot, bool) {
	if a == nil || a.DB == nil || a.Queue == nil {
		return resumeSnapshot{}, false
	}
	if done < 0 {
		done = 0
	}
	s, err := a.DB.LoadSession(t.DstMount, t.DstRef, t.Size)
	if err != nil || s == nil || s.ID == "" || !s.IsResumable() {
		a.clearResumeSnapshot(t)
		return resumeSnapshot{}, false
	}
	// Only a session owned by this destination's driver may be
	// reported: "" is a pre-v0.23.0 legacy row (Drime) and is
	// accepted, anything else must match the mount's provider.
	kind := providerKindOf(a, t.DstMount)
	if s.Provider != "" && string(kind) != s.Provider {
		a.clearResumeSnapshot(t)
		return resumeSnapshot{}, false
	}
	// A session that could never resume must not seed the
	// display: expired, no server handle, a size that is not
	// this file's, or a part size from another driver/build.
	// Each of these clears the stale fields and returns false.
	if s.ExpiresAt != nil && time.Now().After(*s.ExpiresAt) {
		a.clearResumeSnapshot(t)
		return resumeSnapshot{}, false
	}
	if s.RemoteID == "" {
		a.clearResumeSnapshot(t)
		return resumeSnapshot{}, false
	}
	if s.TotalSize != t.Size {
		a.clearResumeSnapshot(t)
		return resumeSnapshot{}, false
	}
	if s.PartSize <= 0 {
		a.clearResumeSnapshot(t)
		return resumeSnapshot{}, false
	}
	if kind != domain.ProviderBox {
		if m, merr := a.MountByID(t.DstMount); merr == nil && m != nil && m.Caps.MinPartSize > 0 && s.PartSize != m.Caps.MinPartSize {
			a.clearResumeSnapshot(t)
			return resumeSnapshot{}, false
		}
	}
	doneParts := 0
	for _, p := range s.Parts {
		if p.Done {
			doneParts++
		}
	}
	snap := resumeSnapshot{
		sessionID:    s.ID,
		doneParts:    doneParts,
		totalParts:   len(s.Parts),
		partSize:     s.PartSize,
		resumedBytes: done,
		resumed:      done > 0,
	}
	a.Queue.RecordResume(t.ID, snap.sessionID, snap.doneParts, snap.totalParts, snap.partSize, snap.resumedBytes, snap.resumed)
	return snap, true
}

// clearResumeSnapshot zeroes the transfer's resume display
// fields (session, part counts, confirmed bytes, resumed flag)
// and persists the zeroed state, so a stale snapshot from a
// previous attempt never outlives the session it described.
// It is a no-op when the fields are already zero, so a fresh
// first attempt costs no extra write.
func (a *App) clearResumeSnapshot(t *domain.Transfer) {
	if a == nil || a.Queue == nil || t == nil {
		return
	}
	if t.SessionID == "" && t.DoneParts == 0 && t.TotalParts == 0 && t.PartSize == 0 && t.ResumedBytes == 0 && !t.Resumed {
		return
	}
	a.Queue.RecordResume(t.ID, "", 0, 0, 0, 0, false)
}

func (a *App) executeUpload(ctx context.Context, t *domain.Transfer, report func(done, speedBps int64)) error {
	src, err := a.ProviderFor(domain.LocalMountID)
	if err != nil {
		log.Printf("transfer: upload src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("上传", providerKindOf(a, t.DstMount), err))
	}
	dst, err := a.ProviderFor(t.DstMount)
	if err != nil {
		log.Printf("transfer: upload src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("上传", providerKindOf(a, t.DstMount), err))
	}
	// 秒传： the destination already holds the same content
	// at the target path (same size, matching content hash)
	// — complete without moving bytes, counted separately
	// (Transfer.Instant) so the capsule can say 秒传 instead
	// of 已上传. Anything short of proof falls through to
	// the normal upload below, byte for byte as before.
	if a.instantUploadHit(ctx, dst, t) {
		// Cancelled while proving the hit (the local hash of a
		// big file takes a while): a cancelled transfer must
		// end cancelled, never reported completed/instant.
		if err := ctx.Err(); err != nil {
			return err
		}
		t.Instant = true
		if a.Queue != nil {
			a.Queue.RecordInstant(t.ID)
		}
		report(t.Size, 0)
		a.invalidateContentCache(t.DstMount, t.DstRef)
		a.recordRecentForPath(ctx, t.DstMount, t.DstRef, string(cache.RecentUpload))
		return nil
	}
	// Cancelled during the instant check: do not fall through
	// into a real upload the user already cancelled (a driver
	// that ignores ctx could otherwise complete it).
	if err := ctx.Err(); err != nil {
		return err
	}
	if node, serr := src.Stat(ctx, t.SrcRef); serr == nil {
		ctx = storage.WithUploadModTime(ctx, node.ModTime)
	}
	rc, err := src.OpenRead(ctx, t.SrcRef)
	if err != nil {
		log.Printf("transfer: upload src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("上传", providerKindOf(a, t.DstMount), err))
	}
	defer rc.Close()
	// Best-effort parent creation: a dropped folder's parents do not
	// exist on the target yet. Mkdir is idempotent on every driver
	// (Dropbox/Drive treat "already exists" as success); a real
	// failure surfaces from Upload itself, so errors are ignored here.
	if parent := path.Dir(t.DstRef); parent != "" && parent != "." && parent != "/" {
		a.ensureUploadParent(ctx, dst, t.DstMount, parent)
	}
	// Resumable path (Drime, v0.9.1): the source is a local file,
	// so it is seekable, and the destination can continue a
	// persisted multipart session instead of restarting from
	// zero. Progress starts at the bytes already confirmed on the
	// server, so a retry continues the bar instead of jumping
	// back to 0. Cross-cloud copies (executeCopy) keep plain
	// Upload: a pipe cannot re-read the parts it already sent.
	if ru, ok := dst.(storage.ResumableUploader); ok {
		if rs, ok := rc.(storage.SeekableSource); ok {
			done, _ := ru.ResumeState(ctx, t.DstRef, t.Size)
			// v0.23.0: snapshot the persisted session onto the
			// transfer (best-effort — a missing/unusable
			// session leaves the fields at zero and the
			// upload proceeds normally).
			snap, snapOK := a.recordResumeSnapshot(t, done)
			rr := newResumableReader(rs, report, a.transferLimiter, done)
			uctx := ctx
			if sctx, tracker, ok := sentProgressContext(ctx, dst, report, done); ok {
				uctx, rr.tracker, rr.count = sctx, tracker, false
			}
			if _, err := ru.UploadResumable(uctx, t.DstRef, rr, t.Size); err != nil {
				log.Printf("transfer: upload src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
				return errors.New(humanCloudError("上传", providerKindOf(a, t.DstMount), err))
			}
			// The driver deletes the session row on success,
			// so LoadSession can no longer read it: complete
			// the snapshot by success semantics instead.
			if snapOK && snap.totalParts > 0 && a.Queue != nil {
				a.Queue.RecordResume(t.ID, snap.sessionID, snap.totalParts, snap.totalParts, snap.partSize, snap.resumedBytes, snap.resumed)
			}
			report(t.Size, 0)
			// v0.32.0 recents: a finished upload is a user
			// touch (sync runs never come through here).
			a.invalidateContentCache(t.DstMount, t.DstRef)
			a.recordRecentForPath(ctx, t.DstMount, t.DstRef, string(cache.RecentUpload))
			return nil
		}
	}
	pr := newProgressReader(rc, report, a.transferLimiter)
	uctx := ctx
	if sctx, tracker, ok := sentProgressContext(ctx, dst, report, 0); ok {
		uctx, pr.tracker, pr.count = sctx, tracker, false
	}
	if _, err := dst.Upload(uctx, t.DstRef, pr, t.Size); err != nil {
		log.Printf("transfer: upload src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("上传", providerKindOf(a, t.DstMount), err))
	}
	report(t.Size, 0)
	a.invalidateContentCache(t.DstMount, t.DstRef)
	a.recordRecentForPath(ctx, t.DstMount, t.DstRef, string(cache.RecentUpload))
	return nil
}

// instantHashKinds are the destination hash kinds we can
// reproduce locally, so equality is proof of same content:
// OneDrive/Box sha1, Google Drive/天翼 md5, Dropbox
// content_hash. Everything else — S3/R2 ETag (an MD5 only
// for some upload shapes, an opaque token for others),
// pCloud/MEGA/local (no content hash in listings) — never
// 秒传s: no proof, no skip, the file really uploads.
// Drime is excluded by provider below even though it reports
// sha256/md5: its file_hash is client-DECLARED at upload
// (whoever uploaded it could declare any digest; the server
// does not verify it against the stored bytes), so equality
// with a declared hash proves nothing about the content
// actually sitting there.
var instantHashKinds = map[string]bool{
	"sha1": true, "md5": true, "sha256": true, "content_hash": true,
}

// instantUploadHit reports whether the destination already
// holds this exact content at t.DstRef. Proof requires all
// of: a file (not a folder) at the target, size equal to both
// the queued size and the local file's current size, a
// reproducible hash kind, and the local hash equal to the
// destination's. The local file is hashed only after the size
// matches, so the common "not there / different file" paths
// cost one Stat and no local read; a same-size different-
// content file pays one local hash and then uploads normally
// (the existing same-name behaviour — driver overwrite /
// duplicate — is untouched; 秒传 never skips or replaces a
// file it cannot prove identical).
//
// Every failure to prove — Stat error (including 429 after
// the driver's own backoff), unreadable local file, file
// changed under us — returns false and the normal upload
// surfaces whatever the real error is. Vault mounts never
// hit: the stored bytes are ciphertext, their hash proves
// nothing about the plaintext.
func (a *App) instantUploadHit(ctx context.Context, dst storage.Provider, t *domain.Transfer) bool {
	if t.SrcMount != domain.LocalMountID || isVaultMountID(t.DstMount) {
		return false
	}
	// Drime's file_hash is a client declaration, not a
	// server-computed digest — never 秒传 proof (see
	// instantHashKinds). The file really uploads.
	if providerKindOf(a, t.DstMount) == domain.ProviderDrime {
		return false
	}
	node, err := dst.Stat(ctx, t.DstRef)
	if err != nil {
		if !fileops.IsNotFound(err) {
			log.Printf("transfer: upload instant-check mount=%s ref=%s: %v (uploading normally)", t.DstMount, logRef(t.DstMount, t.DstRef), err)
		}
		return false
	}
	if node.IsDir || node.Size != t.Size || node.Hash == "" || !instantHashKinds[strings.ToLower(node.HashKind)] {
		return false
	}
	before, err := os.Stat(t.SrcRef)
	if err != nil || before.IsDir() || before.Size() != t.Size {
		return false
	}
	localHash, err := hashLocalFileCtx(ctx, t.SrcRef, node.HashKind)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("transfer: upload instant-hash mount=%s ref=%s: %v (uploading normally)", t.DstMount, logRef(t.DstMount, t.DstRef), err)
		}
		return false
	}
	// The file must not have changed while hashing: a same-size
	// edit mid-hash would otherwise let the old content's hash
	// vouch for the new file.
	after, err := os.Stat(t.SrcRef)
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return false
	}
	if !strings.EqualFold(localHash, node.Hash) {
		return false
	}
	// Re-verify the target is still the file we proved: the
	// local hash of a big file takes a while, and the target
	// could have been deleted or replaced meanwhile — 秒传
	// must not report completed for a file that is no longer
	// there (or no longer this content). Any change (or a
	// failed recheck) falls through to the real upload.
	again, err := dst.Stat(ctx, t.DstRef)
	if err != nil || again.IsDir || again.Size != node.Size ||
		!strings.EqualFold(again.Hash, node.Hash) ||
		!strings.EqualFold(again.HashKind, node.HashKind) ||
		(node.StableID != "" && again.StableID != node.StableID) {
		log.Printf("transfer: upload instant recheck mount=%s ref=%s changed/gone (err=%v), uploading normally", t.DstMount, logRef(t.DstMount, t.DstRef), err)
		return false
	}
	log.Printf("transfer: upload instant hit （秒传） mount=%s ref=%s size=%d hash=%s", t.DstMount, logRef(t.DstMount, t.DstRef), t.Size, node.HashKind)
	return true
}

// hashLocalFileCtx is fileops.HashFile with cancellation: the
// instant check hashes the whole local file, and a user
// cancelling that transfer must not wait for (or be reported
// completed after) a multi-GB hash. Checks ctx between
// chunks; content_hash follows Dropbox's algorithm (4 MiB
// blocks, SHA-256 per block, SHA-256 of the concatenated
// binary digests).
func hashLocalFileCtx(ctx context.Context, localPath, kind string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if strings.EqualFold(kind, "content_hash") {
		outer := sha256.New()
		buf := make([]byte, 4<<20)
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			n, rerr := io.ReadFull(f, buf)
			if n > 0 {
				block := sha256.Sum256(buf[:n])
				outer.Write(block[:])
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			if rerr != nil {
				return "", rerr
			}
		}
		return hex.EncodeToString(outer.Sum(nil)), nil
	}
	var h hash.Hash
	switch strings.ToLower(kind) {
	case "sha1":
		h = sha1.New()
	case "md5":
		h = md5.New()
	case "sha256":
		h = sha256.New()
	default:
		return "", fmt.Errorf("unsupported hash kind %q", kind)
	}
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// mkdirChain creates rel (slash-separated, relative to the
// existing dirRef) one level at a time, shallow first:
// Mkdir on most drivers fails when the parent does not exist
// yet, so a single Mkdir("a/b/c") is not enough on a fresh
// tree. Mkdir is idempotent on every driver (already-exists
// reads as success), so re-creating an existing level is
// harmless. Stops at the first real failure.
func mkdirChain(ctx context.Context, dst storage.Provider, dirRef, rel string) error {
	rel = strings.Trim(rel, "/")
	if rel == "" || rel == "." {
		return nil
	}
	cur := ""
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		if err := dst.Mkdir(ctx, joinRef(dirRef, cur)); err != nil {
			return err
		}
	}
	return nil
}

// uploadParentCall is one in-flight shared Mkdir (see
// ensureUploadParent). err is written by the leader before
// done closes, so waiters may read it after <-done.
type uploadParentCall struct {
	done chan struct{}
	err  error
}

// ensureUploadParent creates parent (and every ancestor
// above it, shallow first — a deep file's parent chain may
// not exist at all on a fresh tree, and one Mkdir of the
// full path fails on parent-requiring drivers, on every
// retry too) on dst, sharing one in-flight creation between
// concurrent uploads into the same folder. Best-effort like
// the Mkdir it replaces: errors are swallowed here and
// surface from Upload itself — except a waiter whose leader
// failed retries as the new leader, so a cancelled sibling
// cannot take the folder creation down with it. Nothing is
// cached past completion.
func (a *App) ensureUploadParent(ctx context.Context, dst storage.Provider, mountID, parent string) {
	key := mountID + "\x00" + parent
	for {
		a.uploadParentMu.Lock()
		if a.uploadParentInflight == nil {
			a.uploadParentInflight = map[string]*uploadParentCall{}
		}
		if call, ok := a.uploadParentInflight[key]; ok {
			a.uploadParentMu.Unlock()
			select {
			case <-call.done:
				if call.err == nil {
					return
				}
				continue // leader failed: try as leader
			case <-ctx.Done():
				return
			}
		}
		call := &uploadParentCall{done: make(chan struct{})}
		a.uploadParentInflight[key] = call
		a.uploadParentMu.Unlock()
		call.err = mkdirChain(ctx, dst, "", parent)
		a.uploadParentMu.Lock()
		delete(a.uploadParentInflight, key)
		a.uploadParentMu.Unlock()
		close(call.done)
		return
	}
}

func (a *App) executeCopy(ctx context.Context, t *domain.Transfer, report func(done, speedBps int64)) error {
	src, err := a.ProviderFor(t.SrcMount)
	if err != nil {
		log.Printf("transfer: copy src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("复制", providerKindOf(a, t.SrcMount), err))
	}
	dst, err := a.ProviderFor(t.DstMount)
	if err != nil {
		log.Printf("transfer: copy src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("复制", providerKindOf(a, t.DstMount), err))
	}
	// A copied folder's structure lands at deep destination
	// paths whose parents may not exist yet (same as uploads):
	// create the parent chain first, best-effort — a real
	// failure surfaces from the copy/upload itself. Without
	// this, parent-requiring drivers failed every deep file
	// and every retry the same way.
	if parent := path.Dir(t.DstRef); parent != "" && parent != "." && parent != "/" {
		a.ensureUploadParent(ctx, dst, t.DstMount, parent)
	}
	// Same-mount server-side copy (v0.12.0): when source and
	// destination are the same mount and its driver implements
	// storage.Copier (S3 CopyObject, Dropbox copy_v2), the bytes
	// never leave the provider — no download, no re-upload, no
	// local staging. Cross-mount copies, and drivers without a
	// Copier, keep the streaming OpenRead -> Upload fallback below.
	// DeleteSource (moves) still runs after a successful copy,
	// exactly like the streaming path.
	if t.SrcMount == t.DstMount {
		if cp, ok := dst.(storage.Copier); ok {
			if err := cp.Copy(ctx, t.SrcRef, t.DstRef); err != nil {
				log.Printf("transfer: copy mount=%s src=%s dst=%s: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), logRef(t.DstMount, t.DstRef), err)
				return errors.New(humanCloudError("复制", providerKindOf(a, t.DstMount), err))
			}
			if t.DeleteSource {
				if err := src.Delete(ctx, t.SrcRef); err != nil {
					// Copy already landed: keep the existing
					// human sentence (source still there), drop
					// the raw error from the return — it stays
					// in the backend log.
					log.Printf("transfer: move mount=%s ref=%s: delete source failed: %v", t.SrcMount, logRef(t.SrcMount, t.SrcRef), err)
					return errors.New("已复制到目标，但删除源文件失败（源文件还在），请稍后重试")
				}
			}
			a.invalidateContentCache(t.DstMount, t.DstRef)
			if t.DeleteSource {
				a.invalidateContentCache(t.SrcMount, t.SrcRef)
			}
			report(t.Size, 0)
			return nil
		}
	}
	if node, serr := src.Stat(ctx, t.SrcRef); serr == nil {
		ctx = storage.WithUploadModTime(ctx, node.ModTime)
	}
	rc, err := src.OpenRead(ctx, t.SrcRef)
	if err != nil {
		log.Printf("transfer: copy src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("复制", providerKindOf(a, t.SrcMount), err))
	}
	defer rc.Close()
	pr, pw := io.Pipe()
	uctx := ctx
	reader := newProgressReader(rc, report, a.transferLimiter)
	if sctx, tracker, ok := sentProgressContext(ctx, dst, report, 0); ok {
		uctx, reader.tracker, reader.count = sctx, tracker, false
	}
	go func() {
		_, err := io.Copy(pw, reader)
		_ = pw.CloseWithError(err)
	}()
	if _, err := dst.Upload(uctx, t.DstRef, pr, t.Size); err != nil {
		log.Printf("transfer: copy src=%s dst=%s ref=%s: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
		return errors.New(humanCloudError("复制", providerKindOf(a, t.DstMount), err))
	}
	// v0.10.0 move: the copy succeeded, so the source goes now —
	// and only now. A failed copy never reaches this line, so a
	// failed move never deletes its source. If the delete itself
	// fails, the file exists in both places (safe, never lost)
	// and the transfer reports it, so a retry re-copies and then
	// retries the delete.
	if t.DeleteSource {
		if err := src.Delete(ctx, t.SrcRef); err != nil {
			log.Printf("transfer: move src=%s dst=%s ref=%s: delete source failed: %v", t.SrcMount, t.DstMount, logRefForTransfer(t.SrcMount, t.DstMount, t.SrcRef), err)
			return errors.New("已复制到目标，但删除源文件失败（源文件还在），请稍后重试")
		}
	}
	a.invalidateContentCache(t.DstMount, t.DstRef)
	if t.DeleteSource {
		a.invalidateContentCache(t.SrcMount, t.SrcRef)
	}
	report(t.Size, 0)
	return nil
}

// progressTracker is the shared byte counter behind every
// transfer progress display: source-read counting (downloads,
// plain uploads), resumable ReadAt counting, and network-sent
// reporting (drivers implementing storage.SentProgressReporter,
// whose chunk buffering would otherwise make progress jump a
// whole fragment then stall for seconds). Reports are throttled
// to one per 200ms; speed is a ~3s sliding window so it neither
// jumps per chunk nor lags as a since-start average. Goroutine-
// safe: sent-progress callbacks arrive on the HTTP transport
// goroutine while reads happen on the worker goroutine.
type progressTracker struct {
	mu      stdsync.Mutex
	report  func(done, speedBps int64)
	done    int64
	last    time.Time
	samples []progressSample
}

type progressSample struct {
	at   time.Time
	done int64
}

func newProgressTracker(report func(done, speedBps int64), seed int64) *progressTracker {
	now := time.Now()
	return &progressTracker{report: report, done: seed, last: now, samples: []progressSample{{at: now, done: seed}}}
}

// add records an absolute done value (monotonic: a retried chunk
// re-reporting an old range never moves the bar backwards).
func (tr *progressTracker) add(done int64) {
	tr.mu.Lock()
	if done > tr.done {
		tr.done = done
	}
	now := time.Now()
	tr.samples = append(tr.samples, progressSample{at: now, done: tr.done})
	// Keep ~3s of samples (plus the newest older one as anchor).
	cut := now.Add(-3 * time.Second)
	keep := 0
	for keep < len(tr.samples)-1 && tr.samples[keep+1].at.Before(cut) {
		keep++
	}
	tr.samples = tr.samples[keep:]
	if now.Sub(tr.last) < 200*time.Millisecond {
		tr.mu.Unlock()
		return
	}
	tr.last = now
	doneNow := tr.done
	var speed int64
	if first := tr.samples[0]; now.After(first.at) && doneNow > first.done {
		speed = int64(float64(doneNow-first.done) / now.Sub(first.at).Seconds())
	}
	report := tr.report
	tr.mu.Unlock()
	if report != nil {
		report(doneNow, speed)
	}
}

func (tr *progressTracker) addDelta(n int64) {
	tr.mu.Lock()
	done := tr.done + n
	tr.mu.Unlock()
	tr.add(done)
}

// sentProgressContext wires network-sent progress for drivers
// that report it: the returned tracker is fed by the driver via
// ctx, and source readers must then NOT count reads (count=false)
// or progress double-counts. ok=false leaves ctx untouched and
// read counting in charge.
func sentProgressContext(ctx context.Context, dst storage.Provider, report func(done, speedBps int64), seed int64) (context.Context, *progressTracker, bool) {
	sr, ok := dst.(storage.SentProgressReporter)
	if !ok || !sr.ReportsSentProgress() {
		return ctx, nil, false
	}
	tr := newProgressTracker(report, seed)
	return storage.WithSentProgress(ctx, tr.add), tr, true
}

// progressReader counts bytes through to the tracker (200ms
// report throttle there) so the queue is not flooded by 32KB
// reads. When limiter is non-nil it also paces the
// stream: the read already happened at full speed, but the next
// read waits, so the average throughput follows the cap.
type progressReader struct {
	r       io.Reader
	tracker *progressTracker
	limiter *transfer.Limiter
	count   bool // false when the driver reports sent bytes instead
}

func newProgressReader(r io.Reader, report func(done, speedBps int64), limiter *transfer.Limiter) *progressReader {
	return &progressReader{r: r, tracker: newProgressTracker(report, 0), limiter: limiter, count: true}
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		if p.limiter != nil {
			p.limiter.Wait(int64(n))
		}
		if p.count {
			p.tracker.addDelta(int64(n))
		}
	}
	return n, err
}

// resumableReader adapts a seekable source for UploadResumable
// (Drime, v0.9.1). It is a storage.SeekableSource: the driver
// reads parts with io.SectionReader, which needs ReadAt, and
// verifies the already-uploaded parts with Seek+Read. Only ReadAt
// counts toward progress and the limiter — that is the upload
// path. Read is deliberately uncounted: verification reads are
// local disk reads, not uploads, and counting them would push the
// bar past the file size (done already starts at the confirmed
// bytes). Seek passes through to the underlying file, and so does
// Stat: drivers read the file's mtime through it for the resume
// fingerprint, so the queue path (which always wraps the local
// file in this reader) keeps a real mtime instead of the zero
// time.
type resumableReader struct {
	rs      storage.SeekableSource
	tracker *progressTracker
	limiter *transfer.Limiter
	count   bool // false when the driver reports sent bytes instead
}

func newResumableReader(rs storage.SeekableSource, report func(done, speedBps int64), limiter *transfer.Limiter, done int64) *resumableReader {
	return &resumableReader{rs: rs, tracker: newProgressTracker(report, done), limiter: limiter, count: true}
}

func (r *resumableReader) Read(b []byte) (int, error) {
	return r.rs.Read(b)
}

// Stat forwards to the underlying source when it can report
// file info (a *os.File does). Drivers use it for the resume
// fingerprint's mtime: without this, the queue path wrapped
// every local file in a resumableReader that hid the mtime, so
// the fingerprint's mtime component was always the zero time
// and a same-size edit outside the fingerprinted head went
// unnoticed. A source that cannot Stat (e.g. a bytes.Reader in
// tests) reports an error instead of a fake zero time.
func (r *resumableReader) Stat() (os.FileInfo, error) {
	if st, ok := r.rs.(interface{ Stat() (os.FileInfo, error) }); ok {
		return st.Stat()
	}
	return nil, fmt.Errorf("resumableReader: underlying source cannot Stat")
}

func (r *resumableReader) ReadAt(b []byte, off int64) (int, error) {
	n, err := r.rs.ReadAt(b, off)
	if n > 0 {
		if r.limiter != nil {
			r.limiter.Wait(int64(n))
		}
		if r.count {
			r.tracker.addDelta(int64(n))
		}
	}
	return n, err
}

func (r *resumableReader) Seek(offset int64, whence int) (int64, error) {
	return r.rs.Seek(offset, whence)
}
