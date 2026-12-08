// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// trash.go — the recycle-bin page (v0.32.0): list / restore /
// permanently delete. Only mounts whose driver implements
// storage.TrashLister offer this (Caps.SupportsTrashList —
// Google Drive, OneDrive, Box, pCloud and MEGA); anything else
// gets a plain-language "not supported" instead of a
// half-built list.
// The backend re-checks the interface here — a mount whose
// driver lost the implementation reports "not supported"
// instead of failing halfway through.
//
// Failures are reported in plain language only: the raw provider
// error is logged (log.Printf) and the UI gets
// humanCloudError's wording, never the raw English text with its
// operation names and HTTP codes.

// TrashItem is one trashed file for the trash page: the
// driver-native ref (a Drive file ID / OneDrive item ID, for
// RestoreTrash / DeleteTrashForever), the name, where it lived
// before deletion ("" when the provider cannot tell), when it
// was deleted ("" when the provider reports none), and whether
// it is a folder.
type TrashItem struct {
	Ref          string `json:"ref"`
	Name         string `json:"name"`
	OriginalPath string `json:"originalPath,omitempty"`
	DeletedAt    string `json:"deletedAt,omitempty"` // RFC3339, "" = not reported
	Size         int64  `json:"size"`
	IsDir        bool   `json:"isDir"`
}

// RestoreResult is the single return value of RestoreTrash:
// whether the item came back to its original location or to
// the drive root (its original parent is gone). The UI toasts
// a different sentence for each.
type RestoreResult struct {
	RestoredToRoot bool `json:"restoredToRoot"`
}

// ListTrash lists every trashed item on one mount.
func (a *App) ListTrash(ctx context.Context, mountID string) ([]TrashItem, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("trash: ListTrash mount=%s: %v", mountID, err)
		return nil, fmt.Errorf("app: %s", humanCloudError("列出回收站", providerKindOf(a, mountID), err))
	}
	l, ok := p.(storage.TrashLister)
	if !ok {
		return nil, fmt.Errorf("app: 这个网盘不支持查看回收站")
	}
	items, err := l.ListTrash(ctx)
	if err != nil {
		log.Printf("trash: ListTrash mount=%s: %v", mountID, err)
		return nil, fmt.Errorf("app: %s", humanCloudError("列出回收站", providerKindOf(a, mountID), err))
	}
	out := make([]TrashItem, 0, len(items))
	for _, it := range items {
		ti := TrashItem{Ref: it.Ref, Name: it.Name, OriginalPath: it.OriginalPath, Size: it.Size, IsDir: it.IsDir}
		if !it.DeletedAt.IsZero() {
			ti.DeletedAt = it.DeletedAt.Format(time.RFC3339)
		}
		out = append(out, ti)
	}
	return out, nil
}

// RestoreTrash restores one trashed item. RestoredToRoot tells
// the UI whether it came back to its original location (false)
// or to the drive root because its original parent is gone
// (true).
func (a *App) RestoreTrash(ctx context.Context, mountID, ref string) (RestoreResult, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("trash: RestoreTrash mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return RestoreResult{}, fmt.Errorf("app: %s", humanCloudError("恢复文件", providerKindOf(a, mountID), err))
	}
	l, ok := p.(storage.TrashLister)
	if !ok {
		return RestoreResult{}, fmt.Errorf("app: 这个网盘不支持查看回收站")
	}
	toRoot, err := l.RestoreTrash(ctx, ref)
	if err != nil {
		log.Printf("trash: RestoreTrash mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return RestoreResult{}, fmt.Errorf("app: %s", humanCloudError("恢复文件", providerKindOf(a, mountID), err))
	}
	// The restored node is indexed again when its parent is next
	// listed; nothing to invalidate here (the trash listing is
	// never cached).
	return RestoreResult{RestoredToRoot: toRoot}, nil
}

// EmptyTrash permanently deletes every trashed item on one mount
// (v0.53.0). Items are deleted one at a time — no provider
// offers a bulk empty — and the count of deleted items is
// returned; a failure stops the loop and reports how many went
// through, so a partial empty is visible instead of silent.
// Irreversible; the UI asks the user to confirm first, with
// the count.
func (a *App) EmptyTrash(ctx context.Context, mountID string) (int, error) {
	items, err := a.ListTrash(ctx, mountID)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, it := range items {
		if err := a.DeleteTrashForever(ctx, mountID, it.Ref); err != nil {
			return deleted, fmt.Errorf("app: 已清空 %d 条，还有 %d 条没清掉，请重试", deleted, len(items)-deleted)
		}
		deleted++
	}
	return deleted, nil
}

// DeleteTrashForever permanently deletes one trashed item.
// Irreversible; the UI asks the user to confirm first.
func (a *App) DeleteTrashForever(ctx context.Context, mountID, ref string) error {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("trash: DeleteTrashForever mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: %s", humanCloudError("永久删除", providerKindOf(a, mountID), err))
	}
	l, ok := p.(storage.TrashLister)
	if !ok {
		return fmt.Errorf("app: 这个网盘不支持查看回收站")
	}
	if err := l.DeleteTrashForever(ctx, ref); err != nil {
		log.Printf("trash: DeleteTrashForever mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: %s", humanCloudError("永久删除", providerKindOf(a, mountID), err))
	}
	return nil
}
