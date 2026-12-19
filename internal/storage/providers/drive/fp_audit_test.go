// SPDX-License-Identifier: MPL-2.0
package drive

// File Provider mount-path audit (2026-12-19): fpapi
// addresses Drive items by bare file ID (Rename src) and
// "<parentID>/name" or bare name (dst). The driver derived
// the source parent from the src ref's path shape, which
// for a bare ID is always the root — moving a file out of
// a folder to the root sent no parent change at all, and
// moving folder-to-folder removed the root instead of the
// real parent (multi-parent in the real API).

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

const (
	fpFolderA = "fpFolderA00000000001"
	fpFolderB = "fpFolderB00000000001"
	fpFile    = "fpFile00000000000001"
)

func seedFPDrive(t *testing.T) (*Provider, *mockDrive) {
	t.Helper()
	md := newMockDrive()
	md.files[fpFolderA] = &mockFile{id: fpFolderA, name: "A", mime: folderMime, parent: "root", modified: "2026-12-19T00:00:00Z"}
	md.files[fpFolderB] = &mockFile{id: fpFolderB, name: "B", mime: folderMime, parent: "root", modified: "2026-12-19T00:00:00Z"}
	md.files[fpFile] = &mockFile{id: fpFile, name: "note.txt", mime: "text/plain", parent: fpFolderA, content: []byte("hi"), modified: "2026-12-19T00:00:00Z"}
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return p, md
}

func TestRenameByIDRefMovesParents(t *testing.T) {
	ctx := t.Context()

	// Folder -> root: dst is a bare name. The parent change
	// must be sent (addParents=root, removeParents=A).
	p, md := seedFPDrive(t)
	if err := p.Rename(ctx, fpFile, "note.txt"); err != nil {
		t.Fatalf("Rename to root: %v", err)
	}
	if md.files[fpFile].parent != "root" {
		t.Fatalf("parent after move to root = %q, want root", md.files[fpFile].parent)
	}
	q, _ := url.ParseQuery(md.lastPatchQuery)
	if q.Get("addParents") != "root" || q.Get("removeParents") != fpFolderA {
		t.Fatalf("move-to-root query = %q, want addParents=root removeParents=%s",
			md.lastPatchQuery, fpFolderA)
	}

	// Folder A -> folder B: removeParents must name A, not
	// the root the bare-ID src shape implies.
	p, md = seedFPDrive(t)
	if err := p.Rename(ctx, fpFile, fpFolderB+"/note.txt"); err != nil {
		t.Fatalf("Rename A->B: %v", err)
	}
	q, _ = url.ParseQuery(md.lastPatchQuery)
	if q.Get("addParents") != fpFolderB || q.Get("removeParents") != fpFolderA {
		t.Fatalf("A->B query = %q, want addParents=%s removeParents=%s",
			md.lastPatchQuery, fpFolderB, fpFolderA)
	}

	// Rename in place: no parent params at all.
	p, md = seedFPDrive(t)
	if err := p.Rename(ctx, fpFile, fpFolderA+"/note2.txt"); err != nil {
		t.Fatalf("Rename in place: %v", err)
	}
	q, _ = url.ParseQuery(md.lastPatchQuery)
	if q.Get("addParents") != "" || q.Get("removeParents") != "" {
		t.Fatalf("in-place rename query = %q, want no parent params", md.lastPatchQuery)
	}
	if md.files[fpFile].name != "note2.txt" || md.files[fpFile].parent != fpFolderA {
		t.Fatalf("after in-place rename: %+v", md.files[fpFile])
	}

	// Display-path src (sync/UI shape) still moves correctly.
	p, md = seedFPDrive(t)
	if err := p.Rename(ctx, "/A/note.txt", "/note.txt"); err != nil {
		t.Fatalf("Rename by path to root: %v", err)
	}
	if md.files[fpFile].parent != "root" {
		t.Fatalf("parent after path move to root = %q, want root", md.files[fpFile].parent)
	}
}

// A trashed item is not-found everywhere, not an internal
// error: FP delete of an already-trashed file is
// result-idempotent, children of a trashed folder are 404,
// and a save over a remotely trashed file takes the
// conflict-copy branch — all keyed on ErrNotFound.
func TestTrashedItemIsNotFound(t *testing.T) {
	p, md := seedFPDrive(t)
	ctx := t.Context()
	md.files[fpFile].trashed = true
	md.files[fpFolderA].trashed = true

	if _, err := p.Stat(ctx, fpFile); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat(trashed) err = %v, want ErrNotFound", err)
	}
	if err := p.Delete(ctx, fpFile); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Delete(trashed) err = %v, want ErrNotFound", err)
	}
	if _, err := p.List(ctx, fpFolderA); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("List(trashed folder) err = %v, want ErrNotFound", err)
	}
	if _, err := p.OpenRead(ctx, fpFile); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("OpenRead(trashed) err = %v, want ErrNotFound", err)
	}
}

// Delta removed/trashed entries purge the display-path
// idMap, so a later path lookup cannot resolve through a
// stale mapping to the gone file.
func TestDeltaRemovedPurgesIDMap(t *testing.T) {
	p, md := seedFPDrive(t)
	ctx := t.Context()
	if _, err := p.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.List(ctx, fpFolderA); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range p.idMap {
		if id == fpFile {
			found = true
		}
	}
	if !found {
		t.Fatalf("idMap has no entry for the file before delta: %v", p.idMap)
	}
	md.changes = []any{
		map[string]any{"fileId": fpFile, "removed": true},
	}
	if _, _, err := p.Delta(ctx, "tok-1"); err != nil {
		t.Fatal(err)
	}
	for display, id := range p.idMap {
		if id == fpFile {
			t.Fatalf("idMap still maps %q -> %s after delta removed", display, id)
		}
	}
}

// Drive allows a file and a folder with the same name in
// one parent. Uploading over the file must overwrite the
// file, not resolve the existing ID to the folder
// (findChild's folder preference is for path navigation).
func TestUploadSameNameFileAndFolder(t *testing.T) {
	p, md := seedFPDrive(t)
	md.files["fpDupFolder000000001"] = &mockFile{id: "fpDupFolder000000001", name: "dup.txt", mime: folderMime, parent: fpFolderA, modified: "2026-12-19T00:00:00Z"}
	md.files["fpDupFile00000000001"] = &mockFile{id: "fpDupFile00000000001", name: "dup.txt", mime: "text/plain", parent: fpFolderA, content: []byte("old"), modified: "2026-12-19T00:00:00Z"}
	node, err := p.Upload(t.Context(), fpFolderA+"/dup.txt", strings.NewReader("new"), 3)
	if err != nil {
		t.Fatal(err)
	}
	if node.StableID != "fpDupFile00000000001" {
		t.Fatalf("upload overwrote %q, want the file fpDupFile00000000001", node.StableID)
	}
	if got := string(md.files["fpDupFile00000000001"].content); got != "new" {
		t.Fatalf("file content = %q, want new", got)
	}
}

// Delta live rename purges the old display path (and
// descendants cached under it), like the removed case.
func TestDeltaRenamePurgesIDMap(t *testing.T) {
	p, md := seedFPDrive(t)
	ctx := t.Context()
	if _, err := p.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.List(ctx, fpFolderA); err != nil {
		t.Fatal(err)
	}
	md.files[fpFolderA].name = "A2"
	md.changes = []any{
		map[string]any{"fileId": fpFolderA, "file": md.fileJSON(md.files[fpFolderA])},
	}
	if _, _, err := p.Delta(ctx, "tok-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.idMap["/A"]; ok {
		t.Fatalf("idMap still maps old folder path: %v", p.idMap)
	}
	if _, ok := p.idMap["/A/note.txt"]; ok {
		t.Fatalf("idMap still maps child under old folder path: %v", p.idMap)
	}
	if p.idMap["/A2"] != fpFolderA {
		t.Fatalf("idMap missing new folder path: %v", p.idMap)
	}
}

// New-file upload returns a node carrying the identity
// fpapi needs to hand the extension its item.
func TestUploadNewFileNodeIdentity(t *testing.T) {
	p, _ := seedFPDrive(t)
	node, err := p.Upload(t.Context(), fpFolderA+"/fresh.txt", strings.NewReader("data"), 4)
	if err != nil {
		t.Fatal(err)
	}
	if node.Ref == "" || node.StableID == "" || node.Name != "fresh.txt" {
		t.Fatalf("upload node = %+v, want Ref/StableID/Name set", node)
	}
	if node.Ref != node.StableID {
		t.Fatalf("upload node Ref %q != StableID %q", node.Ref, node.StableID)
	}
}
