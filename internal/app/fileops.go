// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"path"
	"strings"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// fileops.go — the file operations behind the browse page's
// right-click menu (v0.10.0): delete, rename, move. The driver
// interface already had Rename/Delete since V0.1; this file is the
// first app-layer wiring that exposes them to the UI. Nothing here
// invents data: every result names the refs that were actually
// handled, and failures carry the reason instead of failing the
// whole batch.

// FileOpResult is the per-item outcome of DeleteNodes/MoveNodes:
// refs finished synchronously (Done), refs that failed with a
// human reason (Failed), and copy transfers still running in the
// queue (Transfers — cross-cloud moves only; the worker deletes
// each source file after its own copy succeeds, see
// Transfer.DeleteSource). mygo.Bind allows at most one value plus
// an error, so all three travel together.
type FileOpResult struct {
	Done      []string           `json:"done"`
	Failed    []UploadSkipped    `json:"failed"`
	Transfers []*domain.Transfer `json:"transfers"`
}

func newFileOpResult() *FileOpResult {
	return &FileOpResult{Done: []string{}, Failed: []UploadSkipped{}, Transfers: []*domain.Transfer{}}
}

// DeleteNodes deletes each ref on a mount, one by one. A ref that
// fails only fails itself: the rest still run, and the failure
// carries its reason. Whether the provider moves the node to trash
// or deletes it permanently is the provider's Caps.DeleteToTrash —
// the UI says which before asking.
func (a *App) DeleteNodes(ctx context.Context, mountID string, refs []string) (*FileOpResult, error) {
	if len(refs) == 0 {
		return nil, fmt.Errorf("app: 请先选要删除的文件或文件夹")
	}
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return nil, err
	}
	if !p.Caps().CanDelete {
		return nil, fmt.Errorf("app: 这个网盘不支持删除")
	}
	res := newFileOpResult()
	for _, ref := range refs {
		if err := p.Delete(ctx, ref); err != nil {
			log.Printf("delete: mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: humanCloudError("删除", providerKindOf(a, mountID), err)})
			continue
		}
		// S8: drop the deleted node (and, for a folder, its
		// indexed children) from the local search index at once
		// — otherwise it keeps matching until its old parent
		// happens to be re-browsed. Best-effort: the delete
		// itself already succeeded.
		if a.DB != nil {
			if err := a.DB.DeleteIndexedNode(mountID, ref); err != nil {
				log.Printf("delete: mount=%s ref=%s: clear search index: %v", mountID, logRef(mountID, ref), err)
			}
		}
		res.Done = append(res.Done, ref)
	}
	return res, nil
}

// RenameNode renames one node in place: newName is a bare file name
// (no slashes), the destination is the same directory with the new
// name. Every driver takes path-style refs and resolves them to
// IDs internally, so the same join works for Drive/OneDrive/Box
// as for path-based clouds. It returns the new ref.
func (a *App) RenameNode(ctx context.Context, mountID, srcRef, newName string) (string, error) {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return "", fmt.Errorf("app: 新名字不能为空")
	}
	if strings.ContainsAny(newName, `/\`) || newName == "." || newName == ".." {
		return "", fmt.Errorf("app: 新名字不能是 . 或 ..，也不能含斜杠")
	}
	srcRef = strings.TrimSuffix(strings.TrimSpace(srcRef), "/")
	if srcRef == "" {
		return "", fmt.Errorf("app: 不能重命名根目录")
	}
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return "", err
	}
	if !p.Caps().CanRename {
		return "", fmt.Errorf("app: 这个网盘不支持重命名")
	}
	if path.Base(srcRef) == newName {
		return srcRef, nil
	}
	dst := newName
	if parent := parentDirRef(srcRef); parent != "" {
		dst = parent + "/" + newName
	}
	if err := p.Rename(ctx, srcRef, dst); err != nil {
		// Human sentence to the frontend (mygo Bind error);
		// raw error stays in the backend log.
		log.Printf("rename: mount=%s src=%s dst=%s: %v", mountID, logRef(mountID, srcRef), logRef(mountID, dst), err)
		return "", fmt.Errorf("app: %s", humanCloudError("重命名", providerKindOf(a, mountID), err))
	}
	// S8: the old path must stop matching local search at once
	// (the new path is indexed when its parent is next listed).
	// Best-effort: the rename itself already succeeded.
	if a.DB != nil {
		if err := a.DB.DeleteIndexedNode(mountID, srcRef); err != nil {
			log.Printf("rename: mount=%s src=%s: clear search index: %v", mountID, logRef(mountID, srcRef), err)
		}
	}
	// v0.32.0 recents: a rename is a user touch. Best-effort:
	// the rename itself already succeeded.
	a.recordRecentForPath(ctx, mountID, dst, string(cache.RecentRename))
	return dst, nil
}

// MoveNodes moves refs to dstRef on dstMount.
//
// Same mount: a straight Rename per ref (server-side, no data
// moves). Moving a node onto itself is skipped, and a folder can
// never be moved into itself or one of its own subfolders.
//
// Cross-mount: the refs expand to files (folders keep their
// structure, like BatchCopy) and each file is enqueued as a copy
// transfer with DeleteSource set — the worker deletes the source
// file only after its own copy succeeded (see executeCopy), so a
// failed copy never deletes its source. The files' parent folders
// are left behind empty: the UI polls the queued transfers and
// deletes a folder once every file under it has completed (see
// FileBrowser's move cleanup poll). The returned Transfers are
// queued, not finished; Done stays empty on this path.
func (a *App) MoveNodes(ctx context.Context, srcMount string, refs []string, dstMount, dstRef string) (*FileOpResult, error) {
	if len(refs) == 0 {
		return nil, fmt.Errorf("app: 请先选要移动的文件或文件夹")
	}
	src, err := a.ProviderFor(srcMount)
	if err != nil {
		return nil, err
	}
	dst, err := a.ProviderFor(dstMount)
	if err != nil {
		return nil, err
	}
	if srcMount == dstMount {
		if !src.Caps().CanRename {
			return nil, fmt.Errorf("app: 这个网盘不支持移动")
		}
		res := newFileOpResult()
		for _, ref := range refs {
			node, err := src.Stat(ctx, ref)
			if err != nil {
				res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: skippedReason("move", "移动", providerKindOf(a, srcMount), ref, err)})
				continue
			}
			dst := joinRef(dstRef, node.Name)
			if dst == ref {
				res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: "已经在这个文件夹里了"})
				continue
			}
			if node.IsDir && strings.HasPrefix(dst, ref+"/") {
				res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: "不能把文件夹移到自己里面"})
				continue
			}
			if err := src.Rename(ctx, ref, dst); err != nil {
				log.Printf("move: mount=%s src=%s dst=%s: %v", srcMount, logRef(srcMount, ref), logRef(dstMount, dst), err)
				res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: humanCloudError("移动", providerKindOf(a, srcMount), err)})
				continue
			}
			// S8: the old path must stop matching local search
			// at once (the new path is indexed when its parent
			// is next listed). Best-effort: the move itself
			// already succeeded.
			if a.DB != nil {
				if err := a.DB.DeleteIndexedNode(srcMount, ref); err != nil {
					log.Printf("move: mount=%s src=%s: clear search index: %v", srcMount, logRef(srcMount, ref), err)
				}
			}
			res.Done = append(res.Done, ref)
		}
		return res, nil
	}
	// Cross-mount: copy first, then delete only what copied.
	// Empty folders have no files to copy: create the folder at
	// the target and delete the source right away (both
	// synchronous), so moving an empty folder is not a silent
	// no-op. Non-empty folders go through the queue below.
	var copyRefs []string
	res := newFileOpResult()
	for _, ref := range refs {
		node, err := src.Stat(ctx, ref)
		if err != nil {
			res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: skippedReason("move", "移动", providerKindOf(a, srcMount), ref, err)})
			continue
		}
		if !node.IsDir {
			copyRefs = append(copyRefs, ref)
			continue
		}
		children, err := src.List(ctx, ref)
		if err != nil {
			res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: skippedReason("move", "打开这个文件夹", providerKindOf(a, srcMount), ref, err)})
			continue
		}
		if len(children) > 0 {
			copyRefs = append(copyRefs, ref)
			continue
		}
		dstDir := joinRef(dstRef, node.Name)
		if err := dst.Mkdir(ctx, dstDir); err != nil {
			log.Printf("move: mount=%s ref=%s: %v", dstMount, logRef(dstMount, dstDir), err)
			res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: humanCloudError("移动", providerKindOf(a, dstMount), err)})
			continue
		}
		if err := src.Delete(ctx, ref); err != nil {
			// The human sentence already says the source is
			// still there; the raw error stays in the log.
			log.Printf("move: mount=%s ref=%s: delete source failed: %v", srcMount, logRef(srcMount, ref), err)
			res.Failed = append(res.Failed, UploadSkipped{Path: ref, Reason: "目标文件夹已建好，但删除源文件夹失败（源文件夹还在），请稍后重试"})
			continue
		}
		// S8: the moved-away empty folder stops matching local
		// search at once. (Non-empty cross-mount moves go
		// through the queue below; their source rows are only
		// cleared when the old parent is re-browsed — the
		// transfer worker deletes the source after the copy,
		// and that path has no index hook yet.)
		if a.DB != nil {
			if err := a.DB.DeleteIndexedNode(srcMount, ref); err != nil {
				log.Printf("move: mount=%s src=%s: clear search index: %v", srcMount, logRef(srcMount, ref), err)
			}
		}
		res.Done = append(res.Done, ref)
	}

	entries, skipped := a.expandBatchRefs(ctx, src, copyRefs, "移动", providerKindOf(a, srcMount), "move")
	res.Failed = append(res.Failed, skipped...)
	used := map[string]bool{}
	for _, e := range entries {
		dst := joinRef(dstRef, e.rel)
		if used[dst] {
			res.Failed = append(res.Failed, UploadSkipped{Path: e.srcRef, Reason: "这次批量里已有同名目标，会互相覆盖，已跳过"})
			continue
		}
		used[dst] = true
		t := &domain.Transfer{
			Kind:         domain.TransferCopy,
			SrcMount:     srcMount,
			SrcRef:       e.srcRef,
			DstMount:     dstMount,
			DstRef:       dst,
			DisplayName:  e.name,
			Size:         max(int64(0), e.size),
			DeleteSource: true,
		}
		if err := a.Queue.Enqueue(t); err != nil {
			res.Failed = append(res.Failed, UploadSkipped{Path: e.srcRef, Reason: queueSkippedReason("move", e.srcRef, err)})
			continue
		}
		res.Transfers = append(res.Transfers, t)
	}
	return res, nil
}

// parentDirRef is path.Dir with "." normalized to "" (the mount
// root): renaming "a.txt" stays at the root instead of moving
// into a literal "." folder.
func parentDirRef(ref string) string {
	d := path.Dir(ref)
	if d == "." {
		return ""
	}
	return d
}
