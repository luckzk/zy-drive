// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"fmt"
	"path"
	"strconv"

	"github.com/luckzk/zy-drive/internal/storage"
)

// copy.go — same-mount server-side copy (plan §2.8): one COPY
// batch task. The batch copy keeps the source name in the
// destination folder, so when the destination name differs the
// copy is renamed afterwards (the same renameFile/renameFolder
// calls Rename uses).

var _ storage.Copier = (*Provider)(nil)

// boolInt renders a bool as the 0/1 the batch-task API wants
// for isFolder.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// batchTargetName returns the destination folder's name for the
// batch task's targetFileName field (the reference always sends
// it; the root folder's name is "").
func batchTargetName(dstParentRef string) string {
	if cleanRef(dstParentRef) == "/" {
		return ""
	}
	return path.Base(cleanRef(dstParentRef))
}

// findChildID lists a folder and returns the id + isDir of the
// child with the given name (ErrNotFound when absent). The List
// also fills the idMap for every child it returns.
func (p *Provider) findChildID(ctx context.Context, parentRef, name string) (string, bool, error) {
	nodes, err := p.List(ctx, parentRef)
	if err != nil {
		return "", false, err
	}
	for _, n := range nodes {
		if n.Name == name {
			return n.StableID, n.IsDir, nil
		}
	}
	return "", false, &storage.ProviderError{Op: "Copy", Provider: "cloud189", Err: fmt.Errorf("cloud189: 找不到 %q", joinLogicalPath(parentRef, name))}
}

// findChildIDExcept is findChildID skipping one id: a copy lands
// under the source name in the destination folder, and when the
// source lives in that same folder the listing holds two entries
// with that name — the source and the copy. Skipping the source
// id leaves the copy.
func (p *Provider) findChildIDExcept(ctx context.Context, parentRef, name, exceptID string) (string, bool, error) {
	nodes, err := p.List(ctx, parentRef)
	if err != nil {
		return "", false, err
	}
	for _, n := range nodes {
		if n.Name == name && n.StableID != exceptID {
			return n.StableID, n.IsDir, nil
		}
	}
	return "", false, &storage.ProviderError{Op: "Copy", Provider: "cloud189", Err: fmt.Errorf("cloud189: 找不到 %q", joinLogicalPath(parentRef, name))}
}

// Copy copies src to dst inside this mount without downloading
// (plan §2.8). A same-name copy is one batch task; a different
// destination name needs a rename afterwards, because the batch
// copy keeps the source name.
//
// The copy's id comes from the finished task's
// successedFileIdList — the listing alone cannot tell the copy
// from the source when both share a name and a folder (the
// same-folder conflict-copy case). When the server leaves the
// list empty, the fallback lists the destination folder and
// takes the same-named child that is not the source.
func (p *Provider) Copy(ctx context.Context, src, dst string) error {
	srcID, srcNode, err := p.resolveNode(ctx, "Copy", src)
	if err != nil {
		return p.wrap("Copy", err)
	}
	if srcNode == nil {
		n, err := p.Stat(ctx, src)
		if err != nil {
			return p.wrap("Copy", err)
		}
		srcNode = &n
	}
	_, srcName := splitParentRef(src)
	dstParentRef, dstName := splitParentRef(dst)
	if dstName == "" || dstName == "/" || dstName == "." {
		return p.wrap("Copy", fmt.Errorf("cloud189: 目标文件名无效：%q", dst))
	}
	dstParentID, err := p.resolve(ctx, "Copy", dstParentRef)
	if err != nil {
		return p.wrap("Copy", err)
	}
	taskID, err := p.createBatchTask(ctx, batchTaskCopy, dstParentID, []BatchTaskInfo{{
		FileID:   srcID,
		FileName: srcName,
		IsFolder: boolInt(srcNode.IsDir),
	}}, map[string]string{"targetFileName": batchTargetName(dstParentRef)})
	if err != nil {
		return err
	}
	st, err := p.waitBatchTask(ctx, batchTaskCopy, taskID)
	if err != nil {
		return err
	}
	copyID := ""
	if len(st.SuccessedFileIDList) > 0 {
		copyID = strconv.FormatInt(st.SuccessedFileIDList[0], 10)
	}
	if copyID == "" {
		id, _, err := p.findChildIDExcept(ctx, dstParentRef, srcName, srcID)
		if err != nil {
			return p.wrap("Copy", err)
		}
		copyID = id
	}
	if dstName == srcName {
		p.cacheID(cleanRef(dst), copyID)
		return nil
	}
	return p.renameSameDir(ctx, joinLogicalPath(dstParentRef, srcName), dst, copyID, srcNode.IsDir, dstName)
}
