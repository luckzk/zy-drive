// SPDX-License-Identifier: MPL-2.0
package drive

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// laggingIndexDrive wraps mockDrive but hides chosen names from
// name-equality queries, simulating Drive's search-index eventual
// consistency: a folder created moments ago (in the web UI, or
// before a desktop restart emptied idMap) is visible in a plain
// children listing but not yet in `name = 'X' and 'parent' in
// parents` queries. v0.72.69 regression: opening such a folder
// in the sync-task picker failed with「找不到这个位置」.
type laggingIndexDrive struct {
	*mockDrive
	hiddenFromNameQuery map[string]bool
}

func (m *laggingIndexDrive) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/drive/v3/files" && r.Method == http.MethodGet {
		q := r.URL.Query().Get("q")
		for name := range m.hiddenFromNameQuery {
			if strings.Contains(q, "name = '"+name+"'") {
				writeJSON(w, map[string]any{"files": []any{}})
				return
			}
		}
	}
	m.mockDrive.handler(w, r)
}

func newLaggingProvider(t *testing.T, hidden ...string) (*Provider, *mockDrive) {
	t.Helper()
	md := newMockDrive()
	lag := &laggingIndexDrive{mockDrive: md, hiddenFromNameQuery: map[string]bool{}}
	for _, n := range hidden {
		lag.hiddenFromNameQuery[n] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(lag.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, md
}

// TestResolveFallsBackToChildrenListing: name query misses a
// just-created folder, children listing sees it — List must open
// it instead of reporting not-found.
func TestResolveFallsBackToChildrenListing(t *testing.T) {
	p, md := newLaggingProvider(t, "Sp test")
	md.files["fld-sp"] = &mockFile{id: "fld-sp", name: "Sp test", mime: folderMime, parent: "root", modified: "2026-12-17T00:00:00Z"}
	md.files["file-in"] = &mockFile{id: "file-in", name: "a.txt", mime: "text/plain", parent: "fld-sp", content: []byte("A"), modified: "2026-12-17T00:00:00Z"}

	nodes, err := p.List(t.Context(), "/Sp test")
	if err != nil {
		t.Fatalf("List /Sp test: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "a.txt" {
		t.Fatalf("List /Sp test = %+v, want [a.txt]", nodes)
	}
	// The fallback hit is cached: idMap now knows the folder.
	if id := p.idMap["/Sp test"]; id != "fld-sp" {
		t.Fatalf("idMap[/Sp test] = %q, want fld-sp", id)
	}
}

// TestResolveFallbackPrefersFolderOverSameNameFile: a file and a
// folder share the name; resolving the path must land on the
// folder (the picker navigates into it), not the file.
func TestResolveFallbackPrefersFolderOverSameNameFile(t *testing.T) {
	p, md := newLaggingProvider(t, "dup")
	md.files["file-dup"] = &mockFile{id: "file-dup", name: "dup", mime: "text/plain", parent: "root", content: []byte("x"), modified: "2026-12-17T00:00:00Z"}
	md.files["fld-dup"] = &mockFile{id: "fld-dup", name: "dup", mime: folderMime, parent: "root", modified: "2026-12-17T00:00:00Z"}

	id, err := p.resolve(t.Context(), "/dup")
	if err != nil {
		t.Fatalf("resolve /dup: %v", err)
	}
	if id != "fld-dup" {
		t.Fatalf("resolve /dup = %q, want fld-dup (folder wins over same-name file)", id)
	}
}

// TestResolveStillNotFound: neither the name query nor the
// children listing has it — still ErrNotFound.
func TestResolveStillNotFound(t *testing.T) {
	p, _ := newLaggingProvider(t)
	_, err := p.List(t.Context(), "/no-such-folder")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("List /no-such-folder err = %v, want ErrNotFound", err)
	}
}
