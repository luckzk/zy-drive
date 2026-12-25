// SPDX-License-Identifier: MPL-2.0
package fpapi

// Adjacent-surface audit 2026-12-25: changes paging past
// one page, pathUnknown parent preservation, task-slot
// cap, terminal task failure not retryable at poll level.

import (
	"fmt"
	"testing"

	"github.com/luckzk/zy-drive/internal/cache"
)

func TestChangesPagingBeyondOnePage(t *testing.T) {
	env := newTestEnv(t)
	items := childrenItems(t, env)
	doc := findItem(items, "报告.docx")
	if doc == nil {
		t.Fatal("doc missing")
	}
	// 501 changes for a known item: the first page must
	// anchor at entry 500 with a nextPageToken, not jump
	// to the tail and drop entry 501.
	var entries []cache.ChangeEntry
	for i := 0; i < 501; i++ {
		entries = append(entries, cache.ChangeEntry{
			Kind: "upsert", Ref: "f1", StableID: "f1",
			Name: "报告.docx", Size: int64(i), Version: fmt.Sprintf("v%d", i),
		})
	}
	if _, err := env.db.AppendChanges("mnt-1", entries); err != nil {
		t.Fatal(err)
	}
	code, out := env.do(t, "GET", "/dom-1/changes?anchor=0", nil)
	if code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	if out["newAnchor"] != "500" {
		t.Fatalf("newAnchor = %v, want 500 (not tail 501)", out["newAnchor"])
	}
	if out["nextPageToken"] == nil || out["nextPageToken"] == "" {
		t.Fatalf("nextPageToken missing on full page: %v", out)
	}
	code, out = env.do(t, "GET", "/dom-1/changes?anchor=500", nil)
	if code != 200 || out["newAnchor"] != "501" {
		t.Fatalf("second page: %d %v", code, out)
	}
	if out["nextPageToken"] != nil {
		t.Fatalf("nextPageToken on short page: %v", out)
	}
}

func TestChangesPathUnknownKeepsParent(t *testing.T) {
	env := newTestEnv(t)
	// Known item inside a folder.
	it := &cache.FPItem{
		DomainID: "dom-1", ItemID: "item-x", ParentID: "dir-item",
		StableID: "f1", Ref: "docs/报告.docx", ParentRef: "docs",
		Name: "报告.docx", Size: 5, KnownScope: "materialized",
	}
	if err := env.db.UpsertFPItem(it); err != nil {
		t.Fatal(err)
	}
	// pathUnknown upsert: degraded ref (bare name), sentinel
	// parent. Must not re-parent to root or clobber ref.
	_, err := env.db.AppendChanges("mnt-1", []cache.ChangeEntry{{
		Kind: "upsert", Ref: "报告.docx", StableID: "f1",
		ParentRef: cache.ParentRefUnknown,
		Name:      "报告.docx", Size: 9, Version: "v9",
	}})
	if err != nil {
		t.Fatal(err)
	}
	code, out := env.do(t, "GET", "/dom-1/changes?anchor=0", nil)
	if code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	got, err := env.db.FPItemByID("dom-1", "item-x")
	if err != nil || got == nil {
		t.Fatalf("item: %v %v", got, err)
	}
	if got.ParentID != "dir-item" || got.ParentRef != "docs" ||
		got.Ref != "docs/报告.docx" {
		t.Fatalf("pathUnknown clobbered placement: %+v", got)
	}
	if got.Size != 9 || got.Version != "v9" {
		t.Fatalf("content fields not updated: %+v", got)
	}
}

func TestTaskSlotCapBusy(t *testing.T) {
	env := newTestEnv(t)
	r1 := env.srv.acquireTaskSlot("dom-1", "download")
	r2 := env.srv.acquireTaskSlot("dom-1", "download")
	if r1 == nil || r2 == nil {
		t.Fatal("first two slots must acquire")
	}
	if r := env.srv.acquireTaskSlot("dom-1", "download"); r != nil {
		t.Fatal("third download slot must be busy (cap 2)")
	}
	// Upload slots are independent.
	if r := env.srv.acquireTaskSlot("dom-1", "upload"); r == nil {
		t.Fatal("upload slot must not be blocked by downloads")
	} else {
		r()
	}
	r1()
	if r := env.srv.acquireTaskSlot("dom-1", "download"); r == nil {
		t.Fatal("released slot must be re-acquirable")
	} else {
		r()
	}
	r2()
}

func TestFailedTaskPollNotRetryable(t *testing.T) {
	env := newTestEnv(t)
	task := &cache.FPStagingTask{
		TaskID: "task-failed", DomainID: "dom-1", Direction: "download",
		State: "failed", ErrorCode: "internal",
		ErrorMessage: "下载长时间无进展，已中断，请重试",
	}
	if err := env.db.InsertFPStagingTask(task); err != nil {
		t.Fatal(err)
	}
	code, out := env.do(t, "GET", "/dom-1/tasks/task-failed", nil)
	if code != 500 {
		t.Fatalf("code = %d %v", code, out)
	}
	errBody, _ := out["error"].(map[string]any)
	if errBody["retryable"] != false {
		t.Fatalf("terminal task failure must not be poll-retryable: %v", errBody)
	}
}
