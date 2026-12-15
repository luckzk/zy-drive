// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// TestDropboxListRecursive (v0.72.62): list_folder goes out
// with recursive=true and the maximum page limit, cursor
// pagination is consumed, deleted entries never leak, and
// node paths are the full path_display values.
func TestDropboxListRecursive(t *testing.T) {
	var listArgs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var arg map[string]any
		_ = json.NewDecoder(r.Body).Decode(&arg)
		write := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
		switch r.URL.Path {
		case "/2/files/list_folder":
			listArgs = append(listArgs, arg)
			write(map[string]any{
				"entries": []map[string]any{
					{".tag": "folder", "name": "sub", "path_display": "/photos/sub", "id": "id:sub"},
					{".tag": "file", "name": "a.txt", "path_display": "/photos/a.txt", "id": "id:a", "size": 1,
						"client_modified": "2026-12-15T00:00:00Z", "content_hash": "hash-a"},
				},
				"cursor": "cur-1", "has_more": true,
			})
		case "/2/files/list_folder/continue":
			if arg["cursor"] != "cur-1" {
				w.WriteHeader(http.StatusBadRequest)
				write(map[string]any{"error_summary": "bad cursor"})
				return
			}
			write(map[string]any{
				"entries": []map[string]any{
					{".tag": "file", "name": "b.txt", "path_display": "/photos/sub/b.txt", "id": "id:b", "size": 2,
						"client_modified": "2026-12-15T00:00:00Z", "content_hash": "hash-b"},
					{".tag": "deleted", "name": "gone.txt", "path_display": "/photos/gone.txt"},
				},
				"cursor": "cur-2", "has_more": false,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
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
	want := "/photos/sub,/photos/a.txt,/photos/sub/b.txt"
	if strings.Join(paths, ",") != want {
		t.Fatalf("paths = %v, want %s", paths, want)
	}
	if len(listArgs) != 1 {
		t.Fatalf("list_folder calls = %d, want 1 (+1 continue)", len(listArgs))
	}
	arg := listArgs[0]
	if arg["recursive"] != true {
		t.Fatalf("recursive = %v, want true", arg["recursive"])
	}
	if arg["path"] != "/photos" {
		t.Fatalf("path = %v, want /photos", arg["path"])
	}
	if arg["limit"] != float64(2000) {
		t.Fatalf("limit = %v, want 2000", arg["limit"])
	}
	if arg["include_deleted"] != false {
		t.Fatalf("include_deleted = %v, want false", arg["include_deleted"])
	}
}

// TestDropboxListRecursiveAgainstMock: the shared mock now
// honours recursive=true, so a tree seeded through the driver
// lists whole — this is the shape the sync scan consumes.
func TestDropboxListRecursiveAgainstMock(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if err := p.Mkdir(ctx, "photos"); err != nil {
		t.Fatal(err)
	}
	if err := p.Mkdir(ctx, "photos/sub"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Upload(ctx, "photos/sub/b.txt", strings.NewReader("B"), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Upload(ctx, "top.txt", strings.NewReader("T"), 1); err != nil {
		t.Fatal(err)
	}
	nodes, err := p.ListRecursive(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n.Path] = true
	}
	if !seen["/photos/sub"] || !seen["/photos/sub/b.txt"] {
		t.Fatalf("recursive listing missing subtree entries: %v", seen)
	}
	if seen["/top.txt"] || seen["/photos"] {
		t.Fatalf("recursive listing leaked outside/root entries: %v", seen)
	}
}
