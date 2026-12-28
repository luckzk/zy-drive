// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// external_player_test.go — external player detection, launch
// command assembly, the Infuse handoff (subtitle + breakpoint),
// vault refusal, the external token's sliding renewal, suffix
// Range, filename URLs, preview-cache size verification and
// per-file locking, and the async system-open dedupe/events.
// No real player process is ever started: detection and launch
// are injected fakes.

// listProvider is a memProvider that can also List (for the
// Infuse sidecar-subtitle lookup) and reports a lying
// octet-stream MIME (the external link must force the type
// from the extension instead).
type listProvider struct {
	*memProvider
}

func (p *listProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	n, err := p.memProvider.Stat(ctx, ref)
	if err != nil {
		return n, err
	}
	n.Name = path.Base(ref)
	n.Mime = "application/octet-stream"
	return n, nil
}

func (p *listProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	var out []domain.Node
	for r, data := range p.files {
		out = append(out, domain.Node{Ref: r, Name: path.Base(r), Size: int64(len(data)), ModTime: p.mtime[r]})
	}
	return out, nil
}

func TestDetectExternalPlayers(t *testing.T) {
	installed := map[string]bool{
		"/Applications/Movist Pro.app":              true,
		"/Applications/Movist.app":                  true, // App Store edition: must NOT be detected
		"/Users/x/Applications/Infuse.app":          true,
		"/System/Applications/QuickTime Player.app": true,
	}
	got := detectExternalPlayersIn("darwin",
		[]string{"/Applications", "/System/Applications", "/Users/x/Applications"},
		func(p string) bool { return installed[p] },
		func(string) (string, error) { return "", fmt.Errorf("no") })
	var ids []string
	for _, p := range got {
		ids = append(ids, p.ID)
	}
	want := []string{"movist-pro", "infuse", "quicktime"}
	if fmt.Sprint(ids) != fmt.Sprint(want) {
		t.Fatalf("darwin detection = %v, want %v (App Store Movist excluded)", ids, want)
	}
	// Non-macOS: vlc on PATH only.
	got = detectExternalPlayersIn("linux", nil,
		func(string) bool { return false },
		func(name string) (string, error) {
			if name == "vlc" {
				return "/usr/bin/vlc", nil
			}
			return "", fmt.Errorf("no")
		})
	if len(got) != 1 || got[0].ID != "vlc" {
		t.Fatalf("linux detection = %+v, want [vlc]", got)
	}
	got = detectExternalPlayersIn("linux", nil,
		func(string) bool { return false },
		func(string) (string, error) { return "", fmt.Errorf("no") })
	if len(got) != 0 {
		t.Fatalf("linux without vlc = %+v, want empty", got)
	}
}

func TestLaunchCommandAssembly(t *testing.T) {
	cases := []struct {
		goos, id, target string
		name             string
		args             []string
		wait             bool
	}{
		{"darwin", "movist-pro", "http://127.0.0.1:9/preview/t/movie.mkv", "open", []string{"-a", "Movist Pro", "http://127.0.0.1:9/preview/t/movie.mkv"}, true},
		{"darwin", "infuse", "infuse://x-callback-url/play?url=x", "open", []string{"infuse://x-callback-url/play?url=x"}, true},
		{"darwin", "quicktime", "http://127.0.0.1:9/preview/t/movie.mov", "open", []string{"-a", "QuickTime Player", "http://127.0.0.1:9/preview/t/movie.mov"}, true},
		{"linux", "vlc", "http://127.0.0.1:9/preview/t/movie.mkv", "vlc", []string{"http://127.0.0.1:9/preview/t/movie.mkv"}, false},
	}
	for _, c := range cases {
		name, args, wait := launchCommand(c.goos, c.id, c.target)
		if name != c.name || fmt.Sprint(args) != fmt.Sprint(c.args) || wait != c.wait {
			t.Fatalf("launchCommand(%s,%s) = %s %v wait=%v, want %s %v wait=%v",
				c.goos, c.id, name, args, wait, c.name, c.args, c.wait)
		}
	}
}

// externalTestApp builds an App with one mount "m1" (display
// name 我的OneDrive), all players "installed", and a recording
// launcher.
func externalTestApp(t *testing.T) (*App, *listProvider, *[]string) {
	t.Helper()
	a := newTestApp(t)
	prov := &listProvider{memProvider: newMemProvider()}
	a.mounts["m1"] = MountHandle{
		Mount:    &domain.Mount{ID: "m1", Provider: domain.ProviderOneDrive, DisplayName: "我的OneDrive"},
		Provider: prov,
	}
	a.extPlayersDetect = func() []ExternalPlayer {
		return []ExternalPlayer{
			{ID: "movist-pro", Name: "Movist Pro"},
			{ID: "infuse", Name: "Infuse"},
			{ID: "quicktime", Name: "QuickTime Player"},
		}
	}
	var launched []string
	a.extPlayerLaunch = func(playerID, target string) error {
		launched = append(launched, playerID+" "+target)
		return nil
	}
	return a, prov, &launched
}

func TestOpenInExternalPlayerMovist(t *testing.T) {
	a, prov, launched := externalTestApp(t)
	prov.put("movie.mkv", []byte("0123456789"), time.Now())
	name, err := a.OpenInExternalPlayer(context.Background(), "m1", "movie.mkv", "", "movist-pro")
	if err != nil {
		t.Fatalf("OpenInExternalPlayer: %v", err)
	}
	if name != "Movist Pro" {
		t.Fatalf("returned name = %q", name)
	}
	if len(*launched) != 1 || !strings.HasPrefix((*launched)[0], "movist-pro http://127.0.0.1:") {
		t.Fatalf("launched = %v, want one loopback URL", *launched)
	}
	target := strings.TrimPrefix((*launched)[0], "movist-pro ")
	if !strings.HasSuffix(target, "/movie.mkv") {
		t.Fatalf("stream URL = %q, want the filename as last segment", target)
	}
	// The link serves bytes with the extension-forced MIME even
	// though the drive reported octet-stream, and suffix Range
	// (moov-at-tail probe) works through it.
	req, _ := http.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Range", "bytes=-4")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "6789" {
		t.Fatalf("suffix range: status %d body %q, want 206 \"6789\"", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/x-matroska" {
		t.Fatalf("Content-Type = %q, want video/x-matroska (forced from extension)", ct)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 6-9/10" {
		t.Fatalf("Content-Range = %q, want bytes 6-9/10", cr)
	}
}

func TestOpenInExternalPlayerInfuseSubtitleAndPosition(t *testing.T) {
	a, prov, launched := externalTestApp(t)
	mod := time.Now().UTC().Truncate(time.Second)
	prov.put("movie.mkv", []byte("0123456789"), mod)
	prov.put("movie.srt", []byte("subtitle-bytes"), mod)
	prov.put("other.srt", []byte("nope"), mod)
	// Saved breakpoint: write through the player progress table
	// shape the ResumeInfo reader expects. The player service
	// creates the table lazily; Play is not needed — insert via
	// a first ResumeInfo call to create it, then raw-insert.
	if _, err := a.player().ResumeInfo(context.Background(), "m1", "movie.mkv"); err != nil {
		t.Fatalf("ResumeInfo (table create): %v", err)
	}
	if _, err := a.DB.SQL.Exec(`INSERT INTO playback_progress
		(mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at)
		VALUES ('m1', 'movie.mkv', 123456, 3600000, 10, ?, '', ?)`,
		mod.UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert progress: %v", err)
	}
	if _, err := a.OpenInExternalPlayer(context.Background(), "m1", "movie.mkv", "", "infuse"); err != nil {
		t.Fatalf("OpenInExternalPlayer infuse: %v", err)
	}
	if len(*launched) != 1 {
		t.Fatalf("launched = %v", *launched)
	}
	target := strings.TrimPrefix((*launched)[0], "infuse ")
	u, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parse infuse URL: %v", err)
	}
	if u.Scheme != "infuse" || u.Host != "x-callback-url" || u.Path != "/play" {
		t.Fatalf("infuse URL = %q", target)
	}
	q := u.Query()
	if !strings.HasSuffix(q.Get("url"), "/movie.mkv") {
		t.Fatalf("url param = %q", q.Get("url"))
	}
	if q.Get("filename") != "movie.mkv" {
		t.Fatalf("filename param = %q", q.Get("filename"))
	}
	if !strings.HasSuffix(q.Get("sub"), "/movie.srt") {
		t.Fatalf("sub param = %q, want the same-stem subtitle link", q.Get("sub"))
	}
	if q.Get("position") != "123" {
		t.Fatalf("position param = %q, want 123 (integer seconds, Infuse docs)", q.Get("position"))
	}
}

func TestOpenInExternalPlayerRefusals(t *testing.T) {
	a, prov, launched := externalTestApp(t)
	prov.put("movie.mkv", []byte("0123456789"), time.Now())
	ctx := context.Background()
	// Vault: refused in plain language, nothing launched.
	if _, err := a.OpenInExternalPlayer(ctx, "vault:abc", "movie.mkv", "", "infuse"); err == nil ||
		!strings.Contains(err.Error(), "保险库文件不能用外部播放器打开") {
		t.Fatalf("vault err = %v", err)
	}
	// QuickTime + mkv: refused with the reason.
	if _, err := a.OpenInExternalPlayer(ctx, "m1", "movie.mkv", "", "quicktime"); err == nil ||
		!strings.Contains(err.Error(), "QuickTime Player 打不开这种格式") {
		t.Fatalf("quicktime mkv err = %v", err)
	}
	// Not installed.
	a.extPlayersDetect = func() []ExternalPlayer { return nil }
	if _, err := a.OpenInExternalPlayer(ctx, "m1", "movie.mkv", "", "infuse"); err == nil ||
		!strings.Contains(err.Error(), "没有找到 Infuse") {
		t.Fatalf("not-installed err = %v", err)
	}
	// Unknown player ID.
	if _, err := a.OpenInExternalPlayer(ctx, "m1", "movie.mkv", "", "nope"); err == nil {
		t.Fatal("unknown player must error")
	}
	if len(*launched) != 0 {
		t.Fatalf("refusals must not launch anything, launched %v", *launched)
	}
}

func TestExternalTokenSlidingRenewal(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("movie.mkv", []byte("0123456789"), time.Now())
	tok, err := p.mintExternal(prov, nil, "movie.mkv", 10, "video/x-matroska")
	if err != nil {
		t.Fatalf("mintExternal: %v", err)
	}
	p.mu.Lock()
	got := p.tokens[tok]
	p.mu.Unlock()
	if got.kind != "external" {
		t.Fatalf("kind = %q, want external", got.kind)
	}
	if ttl := time.Until(got.expires); ttl < 23*time.Hour {
		t.Fatalf("external TTL = %v, want ~24h", ttl)
	}
	// A lookup 1 minute before expiry slides it hours forward —
	// the paused-over-lunch case.
	p.mu.Lock()
	p.tokens[tok].expires = time.Now().Add(time.Minute)
	p.mu.Unlock()
	if _, ok := p.lookup(tok); !ok {
		t.Fatal("lookup of live external token failed")
	}
	p.mu.Lock()
	left := time.Until(p.tokens[tok].expires)
	p.mu.Unlock()
	if left < 5*time.Hour || left > 6*time.Hour {
		t.Fatalf("after lookup external token lives %v, want ~6h", left)
	}
	// Filename URL path serves; old bare path still serves.
	srv := httptest.NewServer(p)
	defer srv.Close()
	for _, suffix := range []string{"/preview/" + tok, "/preview/" + tok + "/movie.mkv"} {
		resp, err := http.Get(srv.URL + suffix)
		if err != nil {
			t.Fatalf("GET %s: %v", suffix, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", suffix, resp.StatusCode)
		}
	}
}

func TestProxySuffixRangeAnd416(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("a.bin", []byte("0123456789"), time.Now())
	tok, err := p.mint(prov, nil, "a.bin", 10, "application/octet-stream")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	get := func(method, rangeHdr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/preview/"+tok+"/a.bin", nil)
		if rangeHdr != "" {
			req.Header.Set("Range", rangeHdr)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(http.MethodGet, "bytes=-3"); rec.Code != 206 || rec.Body.String() != "789" ||
		rec.Header().Get("Content-Range") != "bytes 7-9/10" {
		t.Fatalf("suffix -3: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}
	if rec := get(http.MethodGet, "bytes=-50"); rec.Code != 206 || rec.Body.String() != "0123456789" {
		t.Fatalf("suffix -50: %d %q, want whole file as 206", rec.Code, rec.Body.String())
	}
	for _, h := range []string{"bytes=-0", "bytes=10-", "bytes=99-100"} {
		rec := get(http.MethodGet, h)
		if rec.Code != http.StatusRequestedRangeNotSatisfiable ||
			rec.Header().Get("Content-Range") != "bytes */10" {
			t.Fatalf("%s: %d %q, want 416 bytes */10", h, rec.Code, rec.Header().Get("Content-Range"))
		}
	}
	// HEAD with a suffix range: headers only, provider untouched.
	opensBefore := prov.opens
	rec := get(http.MethodHead, "bytes=-3")
	if rec.Code != 206 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "3" {
		t.Fatalf("HEAD suffix: %d len=%d cl=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
	}
	if prov.opens != opensBefore {
		t.Fatalf("HEAD opened the provider stream (%d -> %d)", opensBefore, prov.opens)
	}
}

// slowProvider blocks OpenRead until released, per ref.
type slowProvider struct {
	*memProvider
	gate map[string]chan struct{}
	mu   sync.Mutex
}

func (p *slowProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	p.mu.Lock()
	ch := p.gate[ref]
	p.mu.Unlock()
	if ch != nil {
		<-ch
	}
	return p.memProvider.OpenRead(ctx, ref)
}

func TestPreviewCachePerFileLockAndSizeVerify(t *testing.T) {
	a := newTestApp(t)
	pc := &previewCache{dir: t.TempDir(), db: a.DB}
	ctx := context.Background()
	mod := time.Now().UTC()
	prov := &slowProvider{memProvider: newMemProvider(), gate: map[string]chan struct{}{}}
	prov.put("big.bin", []byte("0123456789"), mod)
	prov.put("sub.srt", []byte("hello"), mod)
	prov.gate["big.bin"] = make(chan struct{})

	done := make(chan error, 1)
	go func() {
		_, _, err := pc.ensure(ctx, prov, nil, "m1", "big.bin", "big.bin", 10, mod)
		done <- err
	}()
	// While big.bin is stuck downloading, another file's ensure
	// must complete — the old global lock blocked it.
	finished := make(chan error, 1)
	go func() {
		_, _, err := pc.ensure(ctx, prov, nil, "m1", "sub.srt", "sub.srt", 5, mod)
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("parallel ensure: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second file blocked behind the first download (global lock still in effect)")
	}
	close(prov.gate["big.bin"])
	if err := <-done; err != nil {
		t.Fatalf("big ensure: %v", err)
	}
	// Size mismatch: a truncated stream must not enter the cache.
	prov.put("trunc.bin", []byte("short"), mod)
	if _, _, err := pc.ensure(ctx, prov, nil, "m1", "trunc.bin", "trunc.bin", 999, mod); err == nil ||
		!strings.Contains(err.Error(), "不完整") {
		t.Fatalf("truncated ensure err = %v, want size-mismatch refusal", err)
	}
	if e, _ := a.DB.LoadPreviewEntry(previewCacheKey("m1", "trunc.bin")); e != nil {
		t.Fatal("truncated file must not get a manifest row")
	}
	entries, _ := os.ReadDir(pc.dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "trunc") {
			t.Fatalf("truncated temp left in cache dir: %s", e.Name())
		}
	}
}

func TestSystemOpenAsyncDedupeAndEvents(t *testing.T) {
	a := newTestApp(t)
	prov := &slowProvider{memProvider: newMemProvider(), gate: map[string]chan struct{}{}}
	mod := time.Now().UTC()
	prov.put("doc.pdf", []byte("pdf-bytes-here"), mod)
	prov.gate["doc.pdf"] = make(chan struct{})
	a.mounts["m1"] = MountHandle{
		Mount:    &domain.Mount{ID: "m1", Provider: domain.ProviderLocal, DisplayName: "本地"},
		Provider: prov,
	}
	// Preview cache dir is platform-global; point the manager at
	// a temp dir so the test never touches the real cache.
	a.pcache = &previewCache{dir: t.TempDir(), db: a.DB}
	var opened []string
	var mu sync.Mutex
	a.openWithAppFn = func(path, appPath string) error {
		mu.Lock()
		opened = append(opened, path+"|"+appPath)
		mu.Unlock()
		return nil
	}
	events := a.Events().Subscribe()
	defer a.Events().Unsubscribe(events)
	ctx := context.Background()
	res, err := a.OpenWithApp(ctx, "m1", "doc.pdf", "doc.pdf", "/Applications/Preview.app", "Preview")
	if err != nil || !res.Started || res.Already {
		t.Fatalf("first open = %+v, %v; want started", res, err)
	}
	// Second click joins the in-flight download.
	res2, err := a.OpenWithApp(ctx, "m1", "doc.pdf", "doc.pdf", "/Applications/Preview.app", "Preview")
	if err != nil || res2.Started || !res2.Already {
		t.Fatalf("second open = %+v, %v; want already", res2, err)
	}
	close(prov.gate["doc.pdf"])
	deadline := time.After(10 * time.Second)
	var sawDone bool
	for !sawDone {
		select {
		case ev := <-events:
			if ev.Type == EventSystemOpenDone {
				if !strings.Contains(ev.Message, "已用 Preview 打开") {
					t.Fatalf("done message = %q", ev.Message)
				}
				sawDone = true
			}
			if ev.Type == EventSystemOpenFailed {
				t.Fatalf("unexpected failure event: %q", ev.Message)
			}
		case <-deadline:
			t.Fatal("no system-open done event")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 1 {
		t.Fatalf("opened %v, want exactly one open", opened)
	}
	// Vault refusal is synchronous.
	if _, err := a.OpenWithApp(ctx, "vault:abc", "doc.pdf", "doc.pdf", "", ""); err == nil ||
		!strings.Contains(err.Error(), "保险库文件不能用其他应用打开") {
		t.Fatalf("vault open err = %v", err)
	}
}

func TestDefaultPlayerSettingRoundTrip(t *testing.T) {
	a := newTestApp(t)
	s, err := a.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if s.DefaultPlayer != "" {
		t.Fatalf("default DefaultPlayer = %q, want empty (built-in)", s.DefaultPlayer)
	}
	s.DefaultPlayer = "infuse"
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	s2, _ := a.GetSettings()
	if s2.DefaultPlayer != "infuse" {
		t.Fatalf("after save DefaultPlayer = %q", s2.DefaultPlayer)
	}
	s.DefaultPlayer = "nope"
	if err := a.SaveSettings(s); err == nil {
		t.Fatal("unknown default player must be refused")
	}
}
