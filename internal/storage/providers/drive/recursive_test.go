// SPDX-License-Identifier: MPL-2.0
package drive

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// recursiveFixture is a hand-built Drive backend for
// ListRecursive (v0.72.62): a real root ID behind the "root"
// alias, a photos subtree, an outside subtree, and a trashed
// file inside photos. The global files.list pages in two
// chunks; omitFromGlobal drops one file from the global
// listing only, to prove the direct-children cross-check
// refuses a partial tree.
type recursiveFixture struct {
	files          map[string]map[string]any
	omitFromGlobal string
	globalCalls    int
}

func recFile(id, name, mime, parent string, trashed bool) map[string]any {
	f := map[string]any{
		"id": id, "name": name, "mimeType": mime, "size": "3",
		"modifiedTime": "2026-12-15T00:00:00Z", "trashed": trashed,
	}
	if parent != "" {
		f["parents"] = []string{parent}
	}
	return f
}

func newRecursiveFixture() *recursiveFixture {
	files := map[string]map[string]any{}
	for _, f := range []map[string]any{
		recFile("rootreal", "My Drive", folderMime, "", false),
		recFile("f-photos", "photos", folderMime, "rootreal", false),
		recFile("f-sub", "sub", folderMime, "f-photos", false),
		recFile("f-a", "a.txt", "text/plain", "f-sub", false),
		recFile("f-b", "b.txt", "text/plain", "f-photos", false),
		recFile("f-out", "outside", folderMime, "rootreal", false),
		recFile("f-c", "c.txt", "text/plain", "f-out", false),
		recFile("f-trash", "gone.txt", "text/plain", "f-photos", true),
	} {
		files[f["id"].(string)] = f
	}
	return &recursiveFixture{files: files}
}

func (fx *recursiveFixture) handler(w http.ResponseWriter, r *http.Request) {
	write := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	if strings.HasPrefix(r.URL.Path, "/drive/v3/files/") {
		id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		if id == "root" {
			id = "rootreal" // the alias resolves to the real ID
		}
		f, ok := fx.files[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			write(map[string]any{"error": map[string]any{"message": "not found"}})
			return
		}
		write(f)
		return
	}
	// GET /drive/v3/files?q=...
	q := r.URL.Query().Get("q")
	switch {
	case strings.Contains(q, "name = '"):
		// findChild during resolve: name = 'x' and 'parent' in parents
		name := strings.SplitN(strings.SplitN(q, "name = '", 2)[1], "'", 2)[0]
		parent := strings.SplitN(strings.SplitN(q, "and '", 2)[1], "'", 2)[0]
		if parent == "root" {
			parent = "rootreal"
		}
		var out []map[string]any
		for _, f := range fx.files {
			if f["name"] == name && !f["trashed"].(bool) {
				if ps, ok := f["parents"].([]string); ok && len(ps) > 0 && ps[0] == parent {
					out = append(out, f)
				}
			}
		}
		write(map[string]any{"files": out})
	case q == "trashed = false":
		// The global listing, two pages. pageSize must be the
		// API maximum or deep trees pay needless pages.
		fx.globalCalls++
		if got := r.URL.Query().Get("pageSize"); got != "1000" {
			w.WriteHeader(http.StatusBadRequest)
			write(map[string]any{"error": map[string]any{"message": "pageSize=" + got}})
			return
		}
		var all []map[string]any
		for _, id := range []string{"f-photos", "f-sub", "f-a", "f-b", "f-out", "f-c"} {
			if id != fx.omitFromGlobal {
				all = append(all, fx.files[id])
			}
		}
		if r.URL.Query().Get("pageToken") == "" {
			write(map[string]any{"files": all[:2], "nextPageToken": "tok-2"})
		} else {
			write(map[string]any{"files": all[2:]})
		}
	case strings.Contains(q, "in parents"):
		// listChildren cross-check.
		parent := strings.SplitN(strings.TrimPrefix(q, "'"), "'", 2)[0]
		var out []map[string]any
		for _, f := range fx.files {
			if f["trashed"].(bool) {
				continue
			}
			if ps, ok := f["parents"].([]string); ok && len(ps) > 0 && ps[0] == parent {
				out = append(out, f)
			}
		}
		write(map[string]any{"files": out})
	default:
		w.WriteHeader(http.StatusBadRequest)
		write(map[string]any{"error": map[string]any{"message": "unexpected q: " + q}})
	}
}

func newRecursiveProvider(t *testing.T, fx *recursiveFixture) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fx.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p
}

// TestDriveListRecursiveSubtree: paths rebuild from the parent
// chain, the outside subtree and the trashed file stay out,
// and the global listing really paged.
func TestDriveListRecursiveSubtree(t *testing.T) {
	fx := newRecursiveFixture()
	p := newRecursiveProvider(t, fx)
	if !p.Caps().SupportsRecursiveList {
		t.Fatal("Caps must claim SupportsRecursiveList")
	}
	nodes, err := p.ListRecursive(t.Context(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, n := range nodes {
		paths = append(paths, n.Path)
	}
	want := []string{"/photos/b.txt", "/photos/sub", "/photos/sub/a.txt"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if fx.globalCalls != 2 {
		t.Fatalf("global files.list calls = %d, want 2 pages", fx.globalCalls)
	}
	// idMap is populated like List does, so execution resolves
	// without a name walk.
	if id := p.idMap["/photos/sub/a.txt"]; id != "f-a" {
		t.Fatalf("idMap[/photos/sub/a.txt] = %q, want f-a", id)
	}
}

// TestDriveListRecursiveRoot: the "root" alias canonicalises
// to the real root ID, or the parent chain finds nothing.
func TestDriveListRecursiveRoot(t *testing.T) {
	p := newRecursiveProvider(t, newRecursiveFixture())
	nodes, err := p.ListRecursive(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n.Path] = true
	}
	for _, want := range []string{"/photos", "/photos/sub/a.txt", "/outside", "/outside/c.txt"} {
		if !seen[want] {
			t.Fatalf("missing %q in %v", want, seen)
		}
	}
	if seen["/photos/gone.txt"] {
		t.Fatal("trashed file leaked into recursive listing")
	}
}

// TestDriveListRecursiveMissedChildRefused: when the global
// listing misses a direct child the per-folder listing can
// see, the result would be a partial tree — refuse it so the
// scan falls back to the walk.
func TestDriveListRecursiveMissedChildRefused(t *testing.T) {
	fx := newRecursiveFixture()
	fx.omitFromGlobal = "f-b"
	p := newRecursiveProvider(t, fx)
	if _, err := p.ListRecursive(t.Context(), "photos"); err == nil {
		t.Fatal("ListRecursive succeeded with a child missing from the global listing")
	}
}

// TestDriveListRecursiveFileRootRefused: a file root errors
// (the scan seeds file roots by Stat and never gets here, but
// the interface must not return an empty tree for one).
func TestDriveListRecursiveFileRootRefused(t *testing.T) {
	p := newRecursiveProvider(t, newRecursiveFixture())
	if _, err := p.ListRecursive(t.Context(), "photos/b.txt"); err == nil {
		t.Fatal("ListRecursive on a file root succeeded")
	}
}
