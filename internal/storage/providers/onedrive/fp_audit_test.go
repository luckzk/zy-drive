// SPDX-License-Identifier: MPL-2.0
package onedrive

// File Provider mount-path audit (2026-12-19): the
// driver's path->ID cache must follow remote renames and
// deletes arriving through delta, or a stale path resolves
// to the moved/trashed item — FP delete of an
// already-gone file could then hit the recycle-bin item
// by ID instead of answering not-found idempotently, and
// Stat could report a deleted item as live.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

func seedFPOneDrive(t *testing.T) (*Provider, *mockGraph, string, string) {
	t.Helper()
	var dirID, noteID string
	p, m := newTestProvider(t, func(m *mockGraph) {
		dir := m.addItem("资料", "root", true, nil)
		dirID = dir.id
		note := m.addItem("笔记.txt", dir.id, false, []byte("hello"))
		noteID = note.id
	})
	ctx := context.Background()
	if _, err := p.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.List(ctx, "资料"); err != nil {
		t.Fatal(err)
	}
	if p.idMap["/资料"] != dirID || p.idMap["/资料/笔记.txt"] != noteID {
		t.Fatalf("idMap not populated by listing: %v", p.idMap)
	}
	return p, m, dirID, noteID
}

func TestDeltaRenamePurgesStaleIDMap(t *testing.T) {
	p, m, dirID, _ := seedFPOneDrive(t)
	ctx := context.Background()
	_, cursor, err := p.Delta(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	// Remote folder rename; Graph delta reports the folder.
	m.mu.Lock()
	m.items[dirID].name = "资料2"
	m.mu.Unlock()
	m.deltaChanged = []string{dirID}
	if _, _, err := p.Delta(ctx, cursor); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.idMap["/资料"]; ok {
		t.Fatalf("idMap still maps old folder path: %v", p.idMap)
	}
	if _, ok := p.idMap["/资料/笔记.txt"]; ok {
		t.Fatalf("idMap still maps child under old folder path: %v", p.idMap)
	}
	if p.idMap["/资料2"] != dirID {
		t.Fatalf("idMap missing new folder path: %v", p.idMap)
	}
}

func TestDeltaDeletedPurgesIDMapAndStatNotFound(t *testing.T) {
	p, m, _, noteID := seedFPOneDrive(t)
	ctx := context.Background()
	_, cursor, err := p.Delta(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.items[noteID].deleted = true
	m.mu.Unlock()
	m.deltaDeleted = []string{noteID}
	if _, _, err := p.Delta(ctx, cursor); err != nil {
		t.Fatal(err)
	}
	for path, id := range p.idMap {
		if id == noteID {
			t.Fatalf("idMap still maps %q -> deleted item %s", path, id)
		}
	}
	if _, err := p.Stat(ctx, "资料/笔记.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat(deleted) err = %v, want ErrNotFound", err)
	}
	if err := p.Delete(ctx, "资料/笔记.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Delete(already gone) err = %v, want ErrNotFound", err)
	}
}

// The conditional-write precondition target vanishing
// remotely surfaces as ErrNotFound (fileops turns that
// into a conflict copy, never a silent resurrection).
func TestConditionalUploadRemoteDeletedShape(t *testing.T) {
	p, m, _, noteID := seedFPOneDrive(t)
	m.mu.Lock()
	m.items[noteID].deleted = true
	m.mu.Unlock()
	// Drop the cached path mapping as a fresh daemon would
	// see it: resolve must go to Graph and 404.
	p.invalidate("资料/笔记.txt")
	_, err := p.UploadConditional(context.Background(), "资料/笔记.txt",
		strings.NewReader("edit"), 4, "etag-base")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("UploadConditional(remote deleted) err = %v, want ErrNotFound", err)
	}
}

func TestUploadNewFileNodeIdentity(t *testing.T) {
	p, _, _, _ := seedFPOneDrive(t)
	node, err := p.Upload(context.Background(), "资料/fresh.txt",
		strings.NewReader("data"), 4)
	if err != nil {
		t.Fatal(err)
	}
	if node.Ref != "资料/fresh.txt" || node.StableID == "" || node.Name != "fresh.txt" {
		t.Fatalf("upload node = %+v, want Ref path + StableID + Name", node)
	}
}
