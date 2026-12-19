// SPDX-License-Identifier: MPL-2.0
package dropbox

// File Provider contract tests (v0.73.0 P1): Dropbox as the
// third Finder-mount drive. Pins Caps, rev-as-Version,
// conditional write (WriteMode.update + autorename:false +
// strict_conflict) on both upload paths, and deleted-entry
// tombstones from the delta feed.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

func newFPTestProvider(t *testing.T) (*Provider, *mockFS) {
	t.Helper()
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, fs
}

func TestFPCapsAndVersion(t *testing.T) {
	p, _ := newFPTestProvider(t)
	caps := p.Caps()
	if !caps.SupportsFileProvider || !caps.SupportsConditionalWrite {
		t.Fatalf("caps FP=%v conditional=%v, want both true",
			caps.SupportsFileProvider, caps.SupportsConditionalWrite)
	}
	if caps.IDBased {
		t.Fatal("Dropbox is path-based; IDBased must stay false")
	}
	if !strings.Contains(caps.IllegalChars, `\`) {
		t.Fatalf("IllegalChars = %q, want backslash (always disallowed in Dropbox names)", caps.IllegalChars)
	}
	ctx := context.Background()
	node, err := p.Upload(ctx, "dir/a.txt", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatal(err)
	}
	if node.Version == "" || node.StableID == "" || node.HashKind != "content_hash" {
		t.Fatalf("upload node version=%q stable=%q hashKind=%q", node.Version, node.StableID, node.HashKind)
	}
	st, err := p.Stat(ctx, "dir/a.txt")
	if err != nil || st.Version != node.Version {
		t.Fatalf("stat version=%q err=%v, want %q", st.Version, err, node.Version)
	}
	kids, err := p.List(ctx, "dir")
	if err != nil || len(kids) != 1 || kids[0].Version != node.Version {
		t.Fatalf("list kids=%v err=%v", kids, err)
	}
}

func TestFPConditionalWrite(t *testing.T) {
	p, fs := newFPTestProvider(t)
	ctx := context.Background()
	node, err := p.Upload(ctx, "a.txt", strings.NewReader("v1"), 2)
	if err != nil {
		t.Fatal(err)
	}
	// Matching rev: writes, new rev returned.
	node2, err := p.UploadConditional(ctx, "a.txt", strings.NewReader("v2!"), 3, node.Version)
	if err != nil {
		t.Fatalf("conditional match: %v", err)
	}
	if node2.Version == node.Version {
		t.Fatal("rev did not advance after conditional write")
	}
	mode, _ := fs.lastUploadArg["mode"].(map[string]any)
	if mode[".tag"] != "update" || mode["update"] != node.Version ||
		fs.lastUploadArg["autorename"] != false ||
		fs.lastUploadArg["strict_conflict"] != true {
		t.Fatalf("upload arg = %v", fs.lastUploadArg)
	}
	// Stale rev: ErrConflict, remote untouched (no
	// conflicted copy, no overwrite).
	if _, err := p.UploadConditional(ctx, "a.txt", strings.NewReader("v3"), 2, node.Version); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale rev err = %v, want ErrConflict", err)
	}
	if got := string(fs.files["/a.txt"]); got != "v2!" {
		t.Fatalf("remote = %q, want untouched v2!", got)
	}
	// Deleted meanwhile + strict_conflict: also conflict.
	if err := p.Delete(ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UploadConditional(ctx, "a.txt", strings.NewReader("v4"), 2, node2.Version); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("deleted rev err = %v, want ErrConflict", err)
	}
	// Empty base version: not implemented, caller falls back.
	if _, err := p.UploadConditional(ctx, "a.txt", strings.NewReader("v4"), 2, ""); !errors.Is(err, storage.ErrNotImplemented) {
		t.Fatalf("empty rev err = %v, want ErrNotImplemented", err)
	}
}

func TestFPConditionalWriteSession(t *testing.T) {
	p, fs := newFPTestProvider(t)
	ctx := context.Background()
	node, err := p.Upload(ctx, "big.bin", strings.NewReader("seed"), 4)
	if err != nil {
		t.Fatal(err)
	}
	// size -1 forces the upload-session path; the mode must
	// ride the finish commit.
	data := bytes.Repeat([]byte("x"), 1024)
	node2, err := p.UploadConditional(ctx, "big.bin", bytes.NewReader(data), -1, node.Version)
	if err != nil {
		t.Fatalf("session conditional: %v", err)
	}
	if node2.Version == node.Version {
		t.Fatal("rev did not advance")
	}
	mode, _ := fs.lastCommitArg["mode"].(map[string]any)
	if mode[".tag"] != "update" || fs.lastCommitArg["strict_conflict"] != true ||
		fs.lastCommitArg["autorename"] != false {
		t.Fatalf("commit arg = %v", fs.lastCommitArg)
	}
	if _, err := p.UploadConditional(ctx, "big.bin", bytes.NewReader(data), -1, node.Version); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("session stale rev err = %v, want ErrConflict", err)
	}
}

func TestFPDeltaDeletedTombstone(t *testing.T) {
	p, fs := newFPTestProvider(t)
	fs.deltaPages = map[string]map[string]any{
		"cur-1": {
			"entries": []map[string]any{
				{".tag": "deleted", "name": "gone.txt",
					"path_display": "/dir/gone.txt", "path_lower": "/dir/gone.txt"},
				{".tag": "file", "name": "new.txt",
					"path_display": "/dir/new.txt", "path_lower": "/dir/new.txt",
					"id": "id:/dir/new.txt", "rev": "rev-9", "size": 3,
					"content_hash": "abc", "server_modified": "2026-12-18T00:00:00Z"},
			},
			"cursor": "cur-2", "has_more": false,
		},
	}
	changes, next, done, err := p.DeltaPage(context.Background(), "cur-1")
	if err != nil || !done || next != "cur-2" || len(changes) != 2 {
		t.Fatalf("changes=%v next=%q done=%v err=%v", changes, next, done, err)
	}
	if changes[0].Extra["removed"] != "true" || changes[0].Ref != "dir/gone.txt" {
		t.Fatalf("tombstone = %+v", changes[0])
	}
	if changes[1].Version != "rev-9" || changes[1].StableID != "id:/dir/new.txt" {
		t.Fatalf("upsert = %+v", changes[1])
	}
}
