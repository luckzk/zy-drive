// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
)

// seed189FS fills the mock with the standard read-path fixture:
// a root with three folders (photos / many / empty) and four
// files, a photo with all three thumbnail tiers, and a 1005-file
// folder for pagination. Ids are deliberately mixed string /
// number form; one name carries the server's \' escaping; one
// file has no md5 (G11: Hash must stay empty, never invented).
func seed189FS(m *mock189) {
	m.fs = map[string][]mock189Entry{
		"-11": {
			{id: "1001", name: "photos", isDir: true, lastOpTime: "2026-08-11 10:37:18", createDate: "Aug 11, 2026, 10:37:18 PM"},
			{id: "1002", name: "many", isDir: true, lastOpTime: "2026-08-11 10:37:18", createDate: "2026-08-11 10:37:18"},
			{id: "1003", name: "empty", isDir: true, lastOpTime: "2026-08-11 10:37:18", createDate: "2026-08-11 10:37:18"},
			{id: "9999", name: "gone", isDir: true, lastOpTime: "2026-08-11 10:37:18", createDate: "2026-08-11 10:37:18"},
			{id: "2001", idNumeric: true, name: "readme.txt", size: 11, md5: "5d41402abc4b2a76b9719d911017c592", lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16", content: "hello 189\n"},
			{id: "2002", name: `quote\'file.txt`, size: 5, md5: "", lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16", content: "quote"},
			{id: "2003", name: "no-md5.bin", size: 7, md5: "", lastOpTime: "Aug 11, 2026,\u202f10:37:18 PM", createDate: "Aug 11, 2026, 10:37:18 PM", content: "nomd5!!"},
			{id: "2005", name: "large-only.png", size: 3, md5: "aabbcc", lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16", largeURL: "http://cdn.example.com/large/2005", content: "PNG"},
		},
		"1001": {
			{id: "2004", idNumeric: true, name: "img.jpg", size: 4, md5: "abcd1234", lastOpTime: "2026-08-11 10:37:18", createDate: "2026-08-11 10:37:18",
				smallURL: "http://cdn.example.com/small/2004", largeURL: "http://cdn.example.com/large/2004", max600: "http://cdn.example.com/max600/2004", content: "JPEG"},
		},
		"1002": {},
		"1003": {},
		"9999": {},
	}
	for i := 0; i < 1005; i++ {
		m.fs["1002"] = append(m.fs["1002"], mock189Entry{
			id: fmt.Sprintf("3%04d", i), name: fmt.Sprintf("f%04d.txt", i),
			size: 1, lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16",
			content: "x",
		})
	}
}

// newReadProvider builds a provider against the mock (session
// keys present, so New only probes getUserInfo).
func newReadProvider(t *testing.T, mock *mock189) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-9",
		"cloud189_user_finger":    "1234567890",
	})
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv
}

func TestCloud189ListRoot(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(nodes) != 8 {
		t.Fatalf("root nodes = %d, want 8 (4 folders + 4 files)", len(nodes))
	}
	// Folders first, then files, each group in server order.
	wantOrder := []string{"photos", "many", "empty", "gone", "readme.txt", `quote'file.txt`, "no-md5.bin", "large-only.png"}
	for i, want := range wantOrder {
		if nodes[i].Name != want {
			t.Fatalf("nodes[%d].Name = %q, want %q", i, nodes[i].Name, want)
		}
	}
	photos := nodes[0]
	if photos.Ref != "/photos" || photos.Path != "/photos" || !photos.IsDir ||
		photos.Size != -1 || photos.StableID != "1001" {
		t.Fatalf("photos node wrong: %+v", photos)
	}
	if got := photos.ModTime.Format("2006-01-02T15:04:05-07:00"); got != "2026-08-11T10:37:18+08:00" {
		t.Fatalf("photos ModTime = %s", got)
	}
	readme := nodes[4]
	if readme.Ref != "/readme.txt" || readme.StableID != "2001" || readme.Size != 11 ||
		readme.Hash != "5d41402abc4b2a76b9719d911017c592" || readme.HashKind != "md5" {
		t.Fatalf("readme node wrong: %+v", readme)
	}
	if got := readme.CreatedAt; got != "2026-12-02T14:15:16+08:00" {
		t.Fatalf("readme CreatedAt = %q", got)
	}
	// The server-escaped name is unescaped; the md5-less file
	// carries no hash at all.
	if nodes[5].Name != "quote'file.txt" {
		t.Fatalf("escaped name not restored: %q", nodes[5].Name)
	}
	if nodes[6].Hash != "" || nodes[6].HashKind != "" {
		t.Fatalf("empty md5 must leave Hash empty, got %+v", nodes[6])
	}
	// The narrow no-break space time parses.
	if got := nodes[6].ModTime.Format("2006-01-02T15:04:05-07:00"); got != "2026-08-11T22:37:18+08:00" {
		t.Fatalf("no-md5 ModTime = %s", got)
	}
	// List fills the idMap.
	if id, ok := p.cachedID("/photos"); !ok || id != "1001" {
		t.Fatalf("idMap[/photos] = %q/%v", id, ok)
	}
	if id, ok := p.cachedID("/readme.txt"); !ok || id != "2001" {
		t.Fatalf("idMap[/readme.txt] = %q/%v", id, ok)
	}
	mock.mu.Lock()
	sigErr := mock.signatureError
	mock.mu.Unlock()
	if sigErr != "" {
		t.Fatalf("signed list failed verification: %s", sigErr)
	}
}

func TestCloud189ListPagination(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)

	nodes, err := p.List(context.Background(), "many")
	if err != nil {
		t.Fatalf("List many: %v", err)
	}
	if len(nodes) != 1005 {
		t.Fatalf("many nodes = %d, want 1005 (two pages)", len(nodes))
	}
	if nodes[0].Name != "f0000.txt" || nodes[1004].Name != "f1004.txt" {
		t.Fatalf("pagination order wrong: first %q last %q", nodes[0].Name, nodes[1004].Name)
	}
	mock.mu.Lock()
	calls := mock.listCalls
	mock.mu.Unlock()
	// 1 resolve walk (root listing to find "many") + 2 pages.
	if calls != 3 {
		t.Fatalf("listFiles calls = %d, want 3 (walk + 1000 + 5)", calls)
	}
}

func TestCloud189ListEmptyFolder(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)

	nodes, err := p.List(context.Background(), "empty")
	if err != nil {
		t.Fatalf("List empty: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("empty folder must list empty, got %d", len(nodes))
	}
}

func TestCloud189Stat(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// Root is a synthetic folder node.
	root, err := p.Stat(ctx, "")
	if err != nil {
		t.Fatalf("Stat root: %v", err)
	}
	if !root.IsDir || root.Size != -1 || root.StableID != "-11" || root.Path != "/" {
		t.Fatalf("root Stat wrong: %+v", root)
	}
	// First Stat walks (photo carries the icon tiers).
	img, err := p.Stat(ctx, "photos/img.jpg")
	if err != nil {
		t.Fatalf("Stat img: %v", err)
	}
	if img.Name != "img.jpg" || img.StableID != "2004" || img.Size != 4 ||
		img.ThumbURL != "http://cdn.example.com/small/2004" ||
		img.Extra["icon_max600"] != "http://cdn.example.com/max600/2004" ||
		img.Extra["icon_large"] != "http://cdn.example.com/large/2004" {
		t.Fatalf("img Stat wrong: %+v", img)
	}
	// Second Stat takes the cache-hit path (parent list, id match).
	img2, err := p.Stat(ctx, "photos/img.jpg")
	if err != nil {
		t.Fatalf("Stat img (cached): %v", err)
	}
	if img2.StableID != "2004" || img2.ThumbURL != img.ThumbURL {
		t.Fatalf("cached Stat wrong: %+v", img2)
	}
	// Folders stat too.
	photos, err := p.Stat(ctx, "photos")
	if err != nil || !photos.IsDir || photos.StableID != "1001" {
		t.Fatalf("Stat photos = %+v, err %v", photos, err)
	}
	// Missing names are ErrNotFound, at any depth.
	for _, ref := range []string{"nope", "photos/nope.jpg", "nope/deep.txt"} {
		if _, err := p.Stat(ctx, ref); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("Stat(%q) = %v, want ErrNotFound", ref, err)
		}
	}
}

func TestCloud189OpenRead(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	rc, err := p.OpenRead(ctx, "readme.txt")
	if err != nil {
		t.Fatalf("OpenRead readme: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "hello 189\n" {
		t.Fatalf("readme content = %q, err %v", data, err)
	}
	rc, err = p.OpenRead(ctx, "photos/img.jpg")
	if err != nil {
		t.Fatalf("OpenRead img: %v", err)
	}
	data, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "JPEG" {
		t.Fatalf("img content = %q", data)
	}
	// A folder has no download link: the body GET 404s.
	if _, err := p.OpenRead(ctx, "photos"); err == nil {
		t.Fatal("OpenRead of a folder must fail")
	}
	if _, err := p.OpenRead(ctx, "nope.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("OpenRead missing = %v, want ErrNotFound", err)
	}
}

func TestCloud189OpenReadRedirect(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	mock.downloadRedirect = true
	p, _ := newReadProvider(t, mock)

	rc, err := p.OpenRead(context.Background(), "readme.txt")
	if err != nil {
		t.Fatalf("OpenRead with 302 link: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello 189\n" {
		t.Fatalf("redirected content = %q", data)
	}
}

// TestCloud189OpenReadRange (Phase 3): the Range header must go
// on the final body GET only (never on the getFileDownloadUrl
// API call), the upstream must answer 206 with exactly that
// slice, and a 200 (Range ignored) must be rejected instead of
// streaming byte 0 as the offset.
func TestCloud189OpenReadRange(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	// A 100-byte file with a known pattern; size and content agree.
	content := strings.Repeat("0123456789", 10)
	mock.fs["-11"] = append(mock.fs["-11"], mock189Entry{
		id: "2006", name: "range.bin", size: 100,
		lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16",
		content: content,
	})
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()
	readAll := func(rc io.ReadCloser) string {
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return string(data)
	}
	seenRange := func() string {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return mock.seenRange
	}
	// Middle segment: the header must name the exact byte range.
	rc, err := p.OpenReadRange(ctx, "range.bin", 10, 20)
	if err != nil {
		t.Fatalf("OpenReadRange middle: %v", err)
	}
	if got := seenRange(); got != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q", got, "bytes=10-29")
	}
	if got := readAll(rc); got != content[10:30] {
		t.Fatalf("middle: got %q, want %q", got, content[10:30])
	}
	// Tail truncation: a range running past EOF is cut to the
	// end of the file, and the header is clamped to match.
	rc, err = p.OpenReadRange(ctx, "range.bin", 95, 100)
	if err != nil {
		t.Fatalf("OpenReadRange tail: %v", err)
	}
	if got := seenRange(); got != "bytes=95-99" {
		t.Fatalf("Range header (tail): got %q, want %q", got, "bytes=95-99")
	}
	if got := readAll(rc); got != content[95:] {
		t.Fatalf("tail: got %q, want %q", got, content[95:])
	}
	// Out-of-range offsets are errors, not empty streams.
	for _, off := range []int64{100, 200, -1} {
		if _, err := p.OpenReadRange(ctx, "range.bin", off, 1); err == nil {
			t.Fatalf("OpenReadRange offset %d must error", off)
		}
	}
	// A folder has no bytes to range over.
	if _, err := p.OpenReadRange(ctx, "photos", 0, 1); err == nil {
		t.Fatal("OpenReadRange of a folder must error")
	}
	// Upstream ignores Range (200 with the whole file): the
	// driver must error, not stream byte 0 as if it were
	// offset 10.
	mock.mu.Lock()
	mock.ignoreRange = true
	mock.mu.Unlock()
	if _, err := p.OpenReadRange(ctx, "range.bin", 10, 20); err == nil {
		t.Fatal("OpenReadRange with a 200 (Range ignored) must error")
	}
	if got := seenRange(); got != "bytes=10-29" {
		t.Fatalf("Range header (ignored): got %q, want %q", got, "bytes=10-29")
	}
	// A 302 direct link still ranges: the probe resolves the hop
	// and the Range lands on the final GET.
	mock.mu.Lock()
	mock.ignoreRange = false
	mock.downloadRedirect = true
	mock.mu.Unlock()
	rc, err = p.OpenReadRange(ctx, "range.bin", 40, 10)
	if err != nil {
		t.Fatalf("OpenReadRange with 302 link: %v", err)
	}
	if got := seenRange(); got != "bytes=40-49" {
		t.Fatalf("Range header (redirect): got %q, want %q", got, "bytes=40-49")
	}
	if got := readAll(rc); got != content[40:50] {
		t.Fatalf("redirect range: got %q, want %q", got, content[40:50])
	}
}

func TestCloud189DirectURL(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, srv := newReadProvider(t, mock)
	ctx := context.Background()

	u, err := p.DirectURL(ctx, "readme.txt")
	if err != nil {
		t.Fatalf("DirectURL: %v", err)
	}
	if u != srv.URL+"/file/2001" {
		t.Fatalf("DirectURL = %q, want %q", u, srv.URL+"/file/2001")
	}
	// A 302 link resolves to the final URL.
	mock.mu.Lock()
	mock.downloadRedirect = true
	mock.mu.Unlock()
	u, err = p.DirectURL(ctx, "photos/img.jpg")
	if err != nil {
		t.Fatalf("DirectURL redirect: %v", err)
	}
	if u != srv.URL+"/file/2004" {
		t.Fatalf("redirected DirectURL = %q, want %q", u, srv.URL+"/file/2004")
	}
	// &amp; in the issued URL is unescaped.
	mock.mu.Lock()
	mock.downloadRedirect = false
	mock.downloadURLFor = map[string]string{"2002": srv.URL + "/file/2002?a=1&amp;b=2"}
	mock.mu.Unlock()
	u, err = p.DirectURL(ctx, `quote'file.txt`)
	if err != nil {
		t.Fatalf("DirectURL amp: %v", err)
	}
	if u != srv.URL+"/file/2002?a=1&b=2" {
		t.Fatalf("amp DirectURL = %q", u)
	}
	if _, err := p.DirectURL(ctx, "nope.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("DirectURL missing = %v, want ErrNotFound", err)
	}
}

func TestCloud189Quota(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	mock.quotaUsed = 10 << 30
	mock.quotaTotal = 100 << 30
	p, _ := newReadProvider(t, mock)

	used, total, err := p.Quota(context.Background())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 10<<30 || total != 100<<30 {
		t.Fatalf("Quota = %d/%d, want %d/%d", used, total, 10<<30, 100<<30)
	}
}

func TestCloud189Thumbnail(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// max600 wins when present.
	u, err := p.Thumbnail(ctx, "photos/img.jpg")
	if err != nil || u != "http://cdn.example.com/max600/2004" {
		t.Fatalf("Thumbnail img = %q, err %v", u, err)
	}
	// Only largeUrl: falls through to it.
	u, err = p.Thumbnail(ctx, "large-only.png")
	if err != nil || u != "http://cdn.example.com/large/2005" {
		t.Fatalf("Thumbnail large-only = %q, err %v", u, err)
	}
	// No icon at all: an error, not an empty URL.
	if _, err := p.Thumbnail(ctx, "readme.txt"); err == nil {
		t.Fatal("Thumbnail without any tier must fail")
	}
	// Folders have no thumbnail.
	if _, err := p.Thumbnail(ctx, "photos"); err == nil {
		t.Fatal("Thumbnail of a folder must fail")
	}
}

func TestCloud189ListSessionInvalidRefresh(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	mock.listFirstInvalid = true
	p, _ := newReadProvider(t, mock)

	nodes, err := p.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List after session-invalid: %v", err)
	}
	if len(nodes) != 8 {
		t.Fatalf("nodes = %d, want 8", len(nodes))
	}
	mock.mu.Lock()
	calls, sigErr := mock.listCalls, mock.signatureError
	mock.mu.Unlock()
	if calls != 2 {
		t.Fatalf("listFiles calls = %d, want 2 (invalid + replay)", calls)
	}
	if sigErr != "" {
		t.Fatalf("replay failed verification: %s", sigErr)
	}
	sess, err := p.ExportCloud189Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.SessionKey != "SK-2" {
		t.Fatalf("session key after refresh = %q, want SK-2", sess.SessionKey)
	}
}

// Same as TestCloud189ListSessionInvalidRefresh, but the first
// listFiles call answers the real error envelope: the driver
// must still refresh once and replay, not fail the List.
func TestCloud189ListSessionInvalidEnvelopeRefresh(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	mock.listFirstInvalid = true
	mock.listFirstInvalidBody = invalidSessionEnvelope
	p, _ := newReadProvider(t, mock)

	nodes, err := p.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List after session-invalid envelope: %v", err)
	}
	if len(nodes) != 8 {
		t.Fatalf("nodes = %d, want 8", len(nodes))
	}
	mock.mu.Lock()
	calls, sigErr := mock.listCalls, mock.signatureError
	mock.mu.Unlock()
	if calls != 2 {
		t.Fatalf("listFiles calls = %d, want 2 (invalid + replay)", calls)
	}
	if sigErr != "" {
		t.Fatalf("replay failed verification: %s", sigErr)
	}
	sess, err := p.ExportCloud189Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.SessionKey != "SK-2" {
		t.Fatalf("session key after refresh = %q, want SK-2", sess.SessionKey)
	}
}

// listing goes stale when the server-side tree changes — the
// driver drops the entry, re-walks once, and reports the fresh
// truth instead of the cached id's error.
func TestCloud189StaleCacheRewalk(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// Warm the cache: /gone -> 9999.
	if _, err := p.List(ctx, "gone"); err != nil {
		t.Fatalf("List gone (warm): %v", err)
	}
	// Server-side: the folder is deleted, and its id now errors.
	mock.mu.Lock()
	root := mock.fs["-11"]
	kept := root[:0]
	for _, e := range root {
		if e.name != "gone" {
			kept = append(kept, e)
		}
	}
	mock.fs["-11"] = kept
	mock.listErrIDs = map[string]string{"9999": "folder not found"}
	mock.mu.Unlock()
	if _, err := p.List(ctx, "gone"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("List of a deleted folder = %v, want ErrNotFound", err)
	}

	// Stat stale path: the photo moves out of /photos to the root.
	if _, err := p.Stat(ctx, "photos/img.jpg"); err != nil {
		t.Fatalf("Stat img (warm): %v", err)
	}
	mock.mu.Lock()
	photos := mock.fs["1001"]
	mock.fs["1001"] = photos[:0]
	img := mock189Entry{id: "2004", idNumeric: true, name: "img.jpg", size: 4, md5: "abcd1234",
		lastOpTime: "2026-08-11 10:37:18", createDate: "2026-08-11 10:37:18", content: "JPEG"}
	mock.fs["-11"] = append(mock.fs["-11"], img)
	mock.mu.Unlock()
	if _, err := p.Stat(ctx, "photos/img.jpg"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat of a moved-away file = %v, want ErrNotFound", err)
	}
	if n, err := p.Stat(ctx, "img.jpg"); err != nil || n.StableID != "2004" {
		t.Fatalf("Stat of the moved file = %+v, err %v", n, err)
	}
}

func TestNormalizeDownloadURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://cdn.example.com/f/1?x=1&amp;y=2", "https://cdn.example.com/f/1?x=1&y=2"},
		{"https://cdn.example.com/f/1", "https://cdn.example.com/f/1"},
		{"http://127.0.0.1:8080/f/1", "http://127.0.0.1:8080/f/1"},
		{"http://[::1]:8080/f/1", "http://[::1]:8080/f/1"},
		{"http://localhost:8080/f/1", "http://localhost:8080/f/1"},
		{"", ""},
	}
	for _, c := range cases {
		if got := normalizeDownloadURL(c.in); got != c.want {
			t.Fatalf("normalizeDownloadURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestCloud189ContractReadPath is the read-path half of the
// driver contract (contracttest.Run needs the Phase 3 write
// path): empty root, seeded listing, Stat/OpenRead round-trip,
// Caps sanity, and the optional interfaces the Caps claim.
func TestCloud189ContractReadPath(t *testing.T) {
	mock := newMock189(t)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// 1. Empty directory lists empty.
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("contract: List root: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("contract: expected empty root, got %d nodes", len(nodes))
	}
	// 2. Seeded listing, Stat, OpenRead round-trip.
	seed189FS(mock)
	nodes, err = p.List(ctx, "")
	if err != nil {
		t.Fatalf("contract: List seeded root: %v", err)
	}
	if len(nodes) != 8 {
		t.Fatalf("contract: seeded root = %d nodes, want 8", len(nodes))
	}
	n, err := p.Stat(ctx, "readme.txt")
	if err != nil {
		t.Fatalf("contract: Stat: %v", err)
	}
	if n.Size != 11 {
		t.Fatalf("contract: Stat size = %d, want 11", n.Size)
	}
	rc, err := p.OpenRead(ctx, "readme.txt")
	if err != nil {
		t.Fatalf("contract: OpenRead: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "hello 189\n" {
		t.Fatalf("contract: round-trip content = %q, err %v", data, err)
	}
	// 3. Caps sanity: chunk size positive when resumable.
	caps := p.Caps()
	if caps.SupportsResumableUpload && caps.MinPartSize <= 0 {
		t.Fatal("contract: resumable upload declared but MinPartSize <= 0")
	}
	// 4. Caps match the optional interfaces actually implemented.
	contracttest.AssertCapsMatchInterfaces(t, p)
	if _, ok := any(p).(storage.QuotaSource); !ok {
		t.Fatal("contract: Caps-adjacent QuotaSource missing")
	}
	if _, ok := any(p).(storage.Thumber); !ok {
		t.Fatal("contract: Caps-adjacent Thumber missing")
	}
	if _, ok := any(p).(storage.DirectURLer); !ok {
		t.Fatal("contract: Caps-adjacent DirectURLer missing")
	}
}
