// SPDX-License-Identifier: MPL-2.0
package drive

import (
	"errors"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// v0.72.71: node() sets Ref=f.ID, so the sync picker hands back
// a bare Drive ID as the selected root and the engine joins
// child names onto it ("<ID>/sub"). resolve only understood
// display paths, looked the ID up as a folder name, and every
// picked Drive folder failed to open with「找不到这个位置」
// while the summary line printed the raw ID. These tests pin
// ID-rooted refs resolving, with display paths rebuilt.

const (
	aptestID = "1gthQM8DGXQnG5R0yrcluDpoKX5XmIXCi" // shape of a real Drive ID
	subID    = "1AbCdEfGhIjKlMnOpQrStUvWxYz012345"
)

func seedIDRefTree(md *mockDrive) {
	md.files[aptestID] = &mockFile{id: aptestID, name: "Aptest", mime: folderMime, parent: "root", modified: "2026-12-17T00:00:00Z"}
	md.files[subID] = &mockFile{id: subID, name: "sub", mime: folderMime, parent: aptestID, modified: "2026-12-17T00:00:00Z"}
	md.files["file-deep"] = &mockFile{id: "file-deep", name: "deep.txt", mime: "text/plain", parent: subID, content: []byte("D"), modified: "2026-12-17T00:00:00Z"}
	md.files["file-top"] = &mockFile{id: "file-top", name: "top.txt", mime: "text/plain", parent: aptestID, content: []byte("T"), modified: "2026-12-17T00:00:00Z"}
}

// List(ID) opens the picked folder; child Paths are display
// paths, never "/<ID>/name", and idMap learns the display path.
func TestListByIDRef(t *testing.T) {
	p, md := newLaggingProvider(t)
	seedIDRefTree(md)

	nodes, err := p.List(t.Context(), aptestID)
	if err != nil {
		t.Fatalf("List(ID): %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("List(ID) = %+v, want sub + top.txt", nodes)
	}
	for _, n := range nodes {
		if strings.Contains(n.Path, aptestID) {
			t.Fatalf("child Path %q leaks the ID", n.Path)
		}
		if !strings.HasPrefix(n.Path, "/Aptest/") {
			t.Fatalf("child Path = %q, want /Aptest/...", n.Path)
		}
	}
	if id := p.idMap["/Aptest"]; id != aptestID {
		t.Fatalf("idMap[/Aptest] = %q, want %s", id, aptestID)
	}
	if id := p.idMap["/Aptest/sub"]; id != subID {
		t.Fatalf("idMap[/Aptest/sub] = %q, want %s", id, subID)
	}
}

// List(ID/name): the sync engine joining names onto an ID root.
func TestListByIDRefNested(t *testing.T) {
	p, md := newLaggingProvider(t)
	seedIDRefTree(md)

	nodes, err := p.List(t.Context(), aptestID+"/sub")
	if err != nil {
		t.Fatalf("List(ID/sub): %v", err)
	}
	if len(nodes) != 1 || nodes[0].Path != "/Aptest/sub/deep.txt" {
		t.Fatalf("List(ID/sub) = %+v, want [/Aptest/sub/deep.txt]", nodes)
	}
}

// Stat(ID) and Stat(ID/name) report display paths.
func TestStatByIDRef(t *testing.T) {
	p, md := newLaggingProvider(t)
	seedIDRefTree(md)

	n, err := p.Stat(t.Context(), aptestID)
	if err != nil {
		t.Fatalf("Stat(ID): %v", err)
	}
	if n.Path != "/Aptest" || n.Name != "Aptest" || !n.IsDir {
		t.Fatalf("Stat(ID) = %+v, want /Aptest folder", n)
	}
	n, err = p.Stat(t.Context(), aptestID+"/top.txt")
	if err != nil {
		t.Fatalf("Stat(ID/top.txt): %v", err)
	}
	if n.Path != "/Aptest/top.txt" {
		t.Fatalf("Stat(ID/top.txt).Path = %q, want /Aptest/top.txt", n.Path)
	}
}

// Mkdir/Upload under an ID root (target folder picked in the
// editor, engine joins names) land in the right folder and
// cache display paths, not "/<ID>/...".
func TestMkdirUploadUnderIDRef(t *testing.T) {
	p, md := newLaggingProvider(t)
	seedIDRefTree(md)

	if err := p.Mkdir(t.Context(), aptestID+"/made"); err != nil {
		t.Fatalf("Mkdir(ID/made): %v", err)
	}
	found := false
	for _, f := range md.files {
		if f.name == "made" && f.parent == aptestID {
			found = true
		}
	}
	if !found {
		t.Fatal("Mkdir(ID/made) did not create the folder under Aptest")
	}
	for display := range p.idMap {
		if strings.Contains(display, aptestID) {
			t.Fatalf("idMap key %q leaks the ID", display)
		}
	}

	node, err := p.Upload(t.Context(), aptestID+"/up.txt", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatalf("Upload(ID/up.txt): %v", err)
	}
	if node.Path != "/Aptest/up.txt" {
		t.Fatalf("Upload node Path = %q, want /Aptest/up.txt", node.Path)
	}
}

// Path refs keep working exactly as before.
func TestPathRefUnchanged(t *testing.T) {
	p, md := newLaggingProvider(t)
	seedIDRefTree(md)

	nodes, err := p.List(t.Context(), "/Aptest/sub")
	if err != nil {
		t.Fatalf("List(/Aptest/sub): %v", err)
	}
	if len(nodes) != 1 || nodes[0].Path != "/Aptest/sub/deep.txt" {
		t.Fatalf("List(/Aptest/sub) = %+v", nodes)
	}
}

// A folder whose NAME merely looks like an ID: the getFile probe
// 404s and resolution falls back to the name walk.
func TestIDShapedNameFallsBackToNameWalk(t *testing.T) {
	p, md := newLaggingProvider(t)
	name := "backup_2026_photos_archive_x"
	md.files["fld-look"] = &mockFile{id: "fld-look", name: name, mime: folderMime, parent: "root", modified: "2026-12-17T00:00:00Z"}
	md.files["file-look"] = &mockFile{id: "file-look", name: "a.txt", mime: "text/plain", parent: "fld-look", content: []byte("A"), modified: "2026-12-17T00:00:00Z"}

	nodes, err := p.List(t.Context(), "/"+name)
	if err != nil {
		t.Fatalf("List(ID-shaped name): %v", err)
	}
	if len(nodes) != 1 || nodes[0].Path != "/"+name+"/a.txt" {
		t.Fatalf("List(ID-shaped name) = %+v", nodes)
	}
}

// A genuinely missing ID-shaped ref still reports ErrNotFound,
// not a probe error.
func TestMissingIDRefNotFound(t *testing.T) {
	p, _ := newLaggingProvider(t)
	_, err := p.List(t.Context(), "1NoSuchFolderIDExistsHere0123456")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("List(missing ID) err = %v, want ErrNotFound", err)
	}
}
