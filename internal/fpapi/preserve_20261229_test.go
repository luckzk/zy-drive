// SPDX-License-Identifier: MPL-2.0
package fpapi

// Mount data-preservation batch (2026-12-29):
//  6. cloud delete tombstones the row, then a local save
//     must preserve the edit as a conflict copy instead of
//     failing not_found and stranding it in the editor;
//  7. delete takes the per-item upload lock, so a save in
//     flight cannot resurrect the file after the delete.

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

func TestUploadAfterTombstonePreservesConflictCopy(t *testing.T) {
	env := newTestEnv(t)
	items := childrenItems(t, env)
	doc := findItem(items, "报告.docx")
	if doc == nil {
		t.Fatalf("children missing doc: %v", items)
	}
	docID := doc["id"].(string)

	// Cloud copy deleted; the change feed has already
	// tombstoned the row before the editor saves.
	env.mock.mu.Lock()
	delete(env.mock.nodes, "f1")
	delete(env.mock.content, "f1")
	env.mock.mu.Unlock()
	row, err := env.db.FPItemByID("dom-1", docID)
	if err != nil || row == nil {
		t.Fatalf("row: %+v %v", row, err)
	}
	row.Deleted = true
	row.KnownScope = "materialized"
	if err := env.db.UpsertFPItem(row); err != nil {
		t.Fatal(err)
	}

	rel := env.stageUpload(t, []byte("edit after cloud delete"))
	code, out := env.do(t, "POST", "/dom-1/upload", map[string]any{
		"id": docID, "stagingRelPath": rel, "size": 23,
	})
	if code != 200 {
		t.Fatalf("tombstoned save = %d %v, want accepted", code, out)
	}
	done := env.waitTask(t, out["taskId"].(string))
	item, ok := done["item"].(map[string]any)
	if !ok || item["id"] != docID ||
		!strings.Contains(item["name"].(string), "conflict copy") {
		t.Fatalf("result item = %v, want same id, conflict-copy name", done["item"])
	}
	env.mock.mu.Lock()
	defer env.mock.mu.Unlock()
	if _, ok := env.mock.nodes["f1"]; ok {
		t.Fatal("original silently resurrected")
	}
	found := false
	for id, node := range env.mock.nodes {
		if strings.Contains(node.Name, "conflict copy") &&
			string(env.mock.content[id]) == "edit after cloud delete" {
			found = true
		}
		if node.Name == "报告.docx" {
			t.Fatal("original name recreated")
		}
	}
	if !found {
		t.Fatalf("no conflict copy preserved: %v", env.mock.nodes)
	}
	row, _ = env.db.FPItemByID("dom-1", docID)
	if row == nil || row.Deleted || !strings.Contains(row.Name, "conflict copy") {
		t.Fatalf("row after preserve = %+v, want live conflict copy", row)
	}
}

// Unchanged content against a tombstone: the delete
// stands, the row stays deleted, nothing is recreated.
func TestUploadAfterTombstoneUnchangedStaysDeleted(t *testing.T) {
	env := newTestEnv(t)
	items := childrenItems(t, env)
	doc := findItem(items, "报告.docx")
	docID := doc["id"].(string)
	content := []byte("hello")
	sum := sha1.Sum(content)
	row, err := env.db.FPItemByID("dom-1", docID)
	if err != nil || row == nil {
		t.Fatalf("row: %+v %v", row, err)
	}
	row.Deleted = true
	row.KnownScope = "materialized"
	row.BaseHash = hex.EncodeToString(sum[:])
	row.HashKind = "sha1"
	if err := env.db.UpsertFPItem(row); err != nil {
		t.Fatal(err)
	}
	env.mock.mu.Lock()
	delete(env.mock.nodes, "f1")
	delete(env.mock.content, "f1")
	env.mock.mu.Unlock()

	rel := env.stageUpload(t, content)
	code, out := env.do(t, "POST", "/dom-1/upload", map[string]any{
		"id": docID, "stagingRelPath": rel, "size": len(content),
	})
	if code != 200 {
		t.Fatalf("unchanged tombstoned save = %d %v", code, out)
	}
	done := env.waitTask(t, out["taskId"].(string))
	if done["skipped"] != true {
		t.Fatalf("task = %v, want skipped", done)
	}
	row, _ = env.db.FPItemByID("dom-1", docID)
	if row == nil || !row.Deleted {
		t.Fatalf("row resurrected by unchanged save: %+v", row)
	}
	env.mock.mu.Lock()
	defer env.mock.mu.Unlock()
	for _, node := range env.mock.nodes {
		if strings.Contains(node.Name, "conflict copy") || node.Name == "报告.docx" {
			t.Fatalf("unchanged save recreated %q", node.Name)
		}
	}
}

// Delete queues behind an in-flight save of the same item
// instead of racing it (upload landing after the delete
// resurrected the file).
func TestDeleteWaitsForUploadLock(t *testing.T) {
	env := newTestEnv(t)
	items := childrenItems(t, env)
	doc := findItem(items, "报告.docx")
	docID := doc["id"].(string)

	unlock := env.srv.lockUpload(uploadLockKey("dom-1",
		&cache.FPItem{ItemID: docID}, ""))
	done := make(chan int, 1)
	go func() {
		code, _ := env.do(t, "POST", "/dom-1/delete", map[string]any{"id": docID})
		done <- code
	}()
	select {
	case code := <-done:
		unlock()
		t.Fatalf("delete completed (%d) while the upload lock was held", code)
	case <-time.After(300 * time.Millisecond):
	}
	env.mock.mu.Lock()
	_, stillThere := env.mock.nodes["f1"]
	env.mock.mu.Unlock()
	if !stillThere {
		unlock()
		t.Fatal("remote deleted before the save finished")
	}
	unlock()
	select {
	case code := <-done:
		if code != 200 {
			t.Fatalf("delete after lock release = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delete never completed after lock release")
	}
	env.mock.mu.Lock()
	defer env.mock.mu.Unlock()
	if _, ok := env.mock.nodes["f1"]; ok {
		t.Fatal("remote still present after delete")
	}
}
