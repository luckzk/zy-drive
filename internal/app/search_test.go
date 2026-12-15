// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// fakeBaseProvider is a test-only Provider WITHOUT Search (S3 /
// local-folder shape): SearchAll must never offer it live search.
// It never touches the network and never appears in user-visible
// data: it exists only in this test file. list maps a ref to its
// children.
type fakeBaseProvider struct {
	mu   sync.Mutex
	list map[string][]domain.Node
}

func (f *fakeBaseProvider) List(_ context.Context, ref string) ([]domain.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.list[ref], nil
}

func (f *fakeBaseProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	return domain.Node{Path: ref, Ref: ref, Name: ref, IsDir: true}, nil
}

func (f *fakeBaseProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("fake: no download")
}

func (f *fakeBaseProvider) Upload(_ context.Context, ref string, _ io.Reader, _ int64) (domain.Node, error) {
	return domain.Node{Path: ref, Ref: ref}, nil
}

func (f *fakeBaseProvider) Mkdir(context.Context, string) error { return nil }

func (f *fakeBaseProvider) Rename(context.Context, string, string) error { return nil }

func (f *fakeBaseProvider) Delete(context.Context, string) error { return nil }

func (f *fakeBaseProvider) Caps() domain.Caps {
	return domain.Caps{SupportsSearch: false}
}

// fakeSearchProvider is a test-only Provider WITH Search. It never
// touches the network and never appears in user-visible data: it
// exists only in this test file. search answers Search with
// searchResults/searchErr, optionally after searchDelay (to prove
// in-flight behaviour).
type fakeSearchProvider struct {
	fakeBaseProvider
	searchResults []domain.Node
	searchErr     error
	searchDelay   time.Duration
	searchCalls   int
	searchQueries []string
	curConcurrent int32
	maxConcurrent int32
	release       chan struct{} // when non-nil, Search blocks until closed
}

func (f *fakeSearchProvider) Caps() domain.Caps {
	return domain.Caps{SupportsSearch: true}
}

func (f *fakeSearchProvider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	f.mu.Lock()
	f.searchCalls++
	f.searchQueries = append(f.searchQueries, query)
	f.mu.Unlock()
	cur := atomic.AddInt32(&f.curConcurrent, 1)
	defer atomic.AddInt32(&f.curConcurrent, -1)
	for {
		old := atomic.LoadInt32(&f.maxConcurrent)
		if cur <= old || atomic.CompareAndSwapInt32(&f.maxConcurrent, old, cur) {
			break
		}
	}
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.searchDelay > 0 {
		select {
		case <-time.After(f.searchDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searchResults, f.searchErr
}

func (f *fakeSearchProvider) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searchCalls
}

// addTestMount registers a mount backed by fake providers.
func addTestMount(t *testing.T, a *App, id, name string, kind domain.ProviderKind, p storage.Provider) {
	t.Helper()
	m := &domain.Mount{
		ID: id, DisplayName: name, Provider: kind,
		Status: domain.MountOK, Verified: true,
		Caps: p.Caps(),
	}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatalf("SaveMount %s: %v", id, err)
	}
	a.setHandle(id, MountHandle{Mount: m, Provider: p})
}

func searchGroup(t *testing.T, res *SearchAllResult, mountID string) SearchGroup {
	t.Helper()
	for _, g := range res.Groups {
		if g.MountID == mountID {
			return g
		}
	}
	t.Fatalf("no group for mount %s in %+v", mountID, res.Groups)
	return SearchGroup{}
}

func nodeNames(nodes []domain.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}

func TestSearchAllMergesLiveAndLocal(t *testing.T) {
	a := newTestApp(t)
	live := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/live-report.pdf", Ref: "/live-report.pdf", Name: "live-report.pdf"},
	}}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, live)
	plain := &fakeBaseProvider{}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, plain)
	// Local index for the S3 mount: one browsed directory.
	if err := a.DB.UpsertNodes("m-s3", "", []domain.Node{
		{Path: "/local-report.pdf", Ref: "/local-report.pdf", Name: "local-report.pdf"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	res, err := a.SearchAll(context.Background(), "report")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if !res.MasterLiveEnabled {
		t.Fatalf("master switch should default on")
	}
	if len(res.Groups) != 2 {
		t.Fatalf("want 2 groups, got %d", len(res.Groups))
	}
	g := searchGroup(t, res, "m-drive")
	if g.Source != "live" || !g.LiveSupported || !g.LiveEnabled {
		t.Fatalf("drive group: %+v", g)
	}
	if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "live-report.pdf" {
		t.Fatalf("drive nodes: %v", got)
	}
	if live.calls() != 1 {
		t.Fatalf("live Search should run once, ran %d times", live.calls())
	}
	g = searchGroup(t, res, "m-s3")
	if g.Source != "local" || g.LiveSupported || g.LiveEnabled {
		t.Fatalf("s3 group: %+v", g)
	}
	if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "local-report.pdf" {
		t.Fatalf("s3 nodes: %v", got)
	}
}

func TestSearchAllMasterSwitchOff(t *testing.T) {
	a := newTestApp(t)
	live := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/x.pdf", Ref: "/x.pdf", Name: "x.pdf"},
	}}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, live)
	s := DefaultSettings()
	s.SearchCrossMountLive = false
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	if got, _ := a.GetSettings(); got.SearchCrossMountLive {
		t.Fatalf("master switch should persist off")
	}

	res, err := a.SearchAll(context.Background(), "x")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if res.MasterLiveEnabled {
		t.Fatalf("master should report off")
	}
	if live.calls() != 0 {
		t.Fatalf("master off must not call live search, called %d times", live.calls())
	}
	g := searchGroup(t, res, "m-drive")
	if g.Source != "local" || g.LiveEnabled {
		t.Fatalf("drive group with master off: %+v", g)
	}
}

func TestSearchAllPerMountSwitchOff(t *testing.T) {
	a := newTestApp(t)
	live1 := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/a.pdf", Ref: "/a.pdf", Name: "a.pdf"},
	}}
	live2 := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/b.pdf", Ref: "/b.pdf", Name: "b.pdf"},
	}}
	addTestMount(t, a, "m1", "盘一", domain.ProviderDrive, live1)
	addTestMount(t, a, "m2", "盘二", domain.ProviderDropbox, live2)

	// Round-trip: the switch persists in the config map.
	if on, err := a.mountSearchLive("m1"); err != nil || !on {
		t.Fatalf("fresh mount switch should default on, on=%v err=%v", on, err)
	}
	svc := a.BindService()
	if err := svc.SetMountSearchLive(context.Background(), "m1", false); err != nil {
		t.Fatalf("SetMountSearchLive: %v", err)
	}
	if on, err := a.mountSearchLive("m1"); err != nil || on {
		t.Fatalf("switch should persist off, on=%v err=%v", on, err)
	}
	if err := svc.SetMountSearchLive(context.Background(), "m1", true); err != nil {
		t.Fatalf("SetMountSearchLive(true): %v", err)
	}
	if on, err := a.mountSearchLive("m1"); err != nil || !on {
		t.Fatalf("switch should persist on, on=%v err=%v", on, err)
	}
	if err := svc.SetMountSearchLive(context.Background(), "nope", false); err == nil {
		t.Fatalf("unknown mount must error")
	}
	// Back off for the search half of the test.
	if err := svc.SetMountSearchLive(context.Background(), "m1", false); err != nil {
		t.Fatalf("SetMountSearchLive(false): %v", err)
	}

	res, err := a.SearchAll(context.Background(), "pdf")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if live1.calls() != 0 {
		t.Fatalf("switched-off mount must not be searched live")
	}
	if live2.calls() != 1 {
		t.Fatalf("switched-on mount must be searched live once, got %d", live2.calls())
	}
	if g := searchGroup(t, res, "m1"); g.Source != "local" || g.LiveEnabled {
		t.Fatalf("m1 group: %+v", g)
	}
	if g := searchGroup(t, res, "m2"); g.Source != "live" || !g.LiveEnabled {
		t.Fatalf("m2 group: %+v", g)
	}
}

func TestSearchAllLocalOnlyProviders(t *testing.T) {
	a := newTestApp(t)
	// MEGA implements Search (tree walk) but must be local-only.
	mega := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/m.pdf", Ref: "/m.pdf", Name: "m.pdf"},
	}}
	addTestMount(t, a, "m-mega", "MEGA 盘", domain.ProviderMega, mega)
	plain := &fakeBaseProvider{}
	addTestMount(t, a, "m-local", "本地文件夹", domain.ProviderLocal, plain)
	if err := a.DB.UpsertNodes("m-mega", "", []domain.Node{
		{Path: "/m-local.pdf", Ref: "/m-local.pdf", Name: "m-local.pdf"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	res, err := a.SearchAll(context.Background(), "m")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if mega.calls() != 0 {
		t.Fatalf("MEGA tree walk must never run in SearchAll")
	}
	g := searchGroup(t, res, "m-mega")
	if g.LiveSupported || g.LiveEnabled || g.Source != "local" {
		t.Fatalf("mega group: %+v", g)
	}
	if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "m-local.pdf" {
		t.Fatalf("mega nodes (local index): %v", got)
	}
	g = searchGroup(t, res, "m-local")
	if g.LiveSupported || g.Source != "local" {
		t.Fatalf("local group: %+v", g)
	}
}

func TestSearchAllEmptyQueryCallsNothing(t *testing.T) {
	a := newTestApp(t)
	live := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/x.pdf", Ref: "/x.pdf", Name: "x.pdf"},
	}}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, live)

	for _, q := range []string{"", "   ", "\t\n"} {
		res, err := a.SearchAll(context.Background(), q)
		if err != nil {
			t.Fatalf("SearchAll(%q): %v", q, err)
		}
		if len(res.Groups) != 1 || len(res.Groups[0].Nodes) != 0 {
			t.Fatalf("empty query %q must return empty groups, got %+v", q, res.Groups)
		}
	}
	if live.calls() != 0 {
		t.Fatalf("empty query must not call any provider")
	}
}

func TestSearchAllRateLimitedDisablesMountForSession(t *testing.T) {
	a := newTestApp(t)
	limited := &fakeSearchProvider{searchErr: errors.New("http: rate limited (429), giving up after 1 retry")}
	addTestMount(t, a, "m-drime", "Drime 盘", domain.ProviderDrime, limited)
	other := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/ok.pdf", Ref: "/ok.pdf", Name: "ok.pdf"},
	}}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, other)
	if err := a.DB.UpsertNodes("m-drime", "", []domain.Node{
		{Path: "/cached.pdf", Ref: "/cached.pdf", Name: "cached.pdf"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	res, err := a.SearchAll(context.Background(), "pdf")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	g := searchGroup(t, res, "m-drime")
	if g.Source != "local" || !g.RateLimited {
		t.Fatalf("429 mount should fall back local + rate-limited: %+v", g)
	}
	if g.Error != "" {
		t.Fatalf("429 must be signalled by RateLimited, not an error string: %q", g.Error)
	}
	if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "cached.pdf" {
		t.Fatalf("429 mount nodes (local index): %v", got)
	}
	if got := searchGroup(t, res, "m-drive"); got.Source != "live" {
		t.Fatalf("other mount must be unaffected: %+v", got)
	}
	// Second search this session: the throttled mount is not
	// queried again (no loop, no retry).
	if _, err := a.SearchAll(context.Background(), "pdf"); err != nil {
		t.Fatalf("SearchAll #2: %v", err)
	}
	if limited.calls() != 1 {
		t.Fatalf("429 mount must be queried exactly once per session, got %d", limited.calls())
	}
}

func TestSearchAllLiveFailureFallsBackWithHumanError(t *testing.T) {
	a := newTestApp(t)
	broken := &fakeSearchProvider{searchErr: errors.New("upstream exploded (503)")}
	addTestMount(t, a, "m-box", "Box 盘", domain.ProviderBox, broken)
	if err := a.DB.UpsertNodes("m-box", "", []domain.Node{
		{Path: "/cached.pdf", Ref: "/cached.pdf", Name: "cached.pdf"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	res, err := a.SearchAll(context.Background(), "pdf")
	if err != nil {
		t.Fatalf("SearchAll must not fail for one mount's error: %v", err)
	}
	g := searchGroup(t, res, "m-box")
	if g.Source != "local" || g.RateLimited {
		t.Fatalf("failed mount: %+v", g)
	}
	if g.Error == "" {
		t.Fatalf("failed mount must carry a human reason")
	}
	if strings.Contains(g.Error, "503") || strings.Contains(g.Error, "upstream") {
		t.Fatalf("error must be human words, no raw status/detail: %q", g.Error)
	}
	if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "cached.pdf" {
		t.Fatalf("failed mount nodes (local index): %v", got)
	}
}

func TestSearchAllSingleflightSameQuery(t *testing.T) {
	a := newTestApp(t)
	slow := &fakeSearchProvider{
		searchResults: []domain.Node{{Path: "/s.pdf", Ref: "/s.pdf", Name: "s.pdf"}},
		release:       make(chan struct{}),
	}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, slow)

	// Two concurrent SearchAll calls for the same query must
	// issue exactly one live query and both get its result.
	errs := make(chan error, 2)
	results := make(chan *SearchAllResult, 2)
	for i := 0; i < 2; i++ {
		go func() {
			res, err := a.SearchAll(context.Background(), "s")
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}()
	}
	// Wait until the single live query is in flight, then prove
	// no second one starts.
	deadline := time.Now().Add(2 * time.Second)
	for slow.calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if slow.calls() != 1 {
		t.Fatalf("live query should have started once, calls=%d", slow.calls())
	}
	time.Sleep(100 * time.Millisecond)
	if slow.calls() != 1 {
		t.Fatalf("concurrent same-query search must not duplicate the query, calls=%d", slow.calls())
	}
	close(slow.release)
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			if g := searchGroup(t, res, "m-drive"); g.Source != "live" || len(g.Nodes) != 1 {
				t.Fatalf("joined result: %+v", g)
			}
		case err := <-errs:
			t.Fatalf("SearchAll: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for joined searches")
		}
	}
}

func TestSearchAllSerializesDifferentQueriesPerMount(t *testing.T) {
	a := newTestApp(t)
	slow := &fakeSearchProvider{
		searchResults: []domain.Node{{Path: "/s.pdf", Ref: "/s.pdf", Name: "s.pdf"}},
		searchDelay:   200 * time.Millisecond,
	}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, slow)

	// Two different queries at once on the same mount must run
	// one after the other, never concurrently.
	start := time.Now()
	var wg sync.WaitGroup
	for _, q := range []string{"one", "two"} {
		wg.Add(1)
		go func(q string) {
			defer wg.Done()
			if _, err := a.SearchAll(context.Background(), q); err != nil {
				t.Errorf("SearchAll(%q): %v", q, err)
			}
		}(q)
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 350*time.Millisecond {
		t.Fatalf("different queries must serialize (2x200ms), took %v", elapsed)
	}
	if got := atomic.LoadInt32(&slow.maxConcurrent); got != 1 {
		t.Fatalf("max concurrent live queries per mount must be 1, got %d", got)
	}
	if slow.calls() != 2 {
		t.Fatalf("both queries must eventually run, calls=%d", slow.calls())
	}
}

func TestSearchAllPerMountCap(t *testing.T) {
	a := newTestApp(t)
	many := make([]domain.Node, 0, 60)
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("f%02d.pdf", i)
		many = append(many, domain.Node{Path: "/" + name, Ref: "/" + name, Name: name})
	}
	live := &fakeSearchProvider{searchResults: many}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, live)

	res, err := a.SearchAll(context.Background(), "f")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if got := len(searchGroup(t, res, "m-drive").Nodes); got != 50 {
		t.Fatalf("per-mount cap must be 50, got %d", got)
	}
}

func TestSearchIndexPopulationFromScan(t *testing.T) {
	// A file deep in a tree the user never browsed must become
	// searchable after a sync preview scans it — and must NOT
	// when the desktop index hook is off (Agent behaviour).
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("indexEnabled=%v", enabled), func(t *testing.T) {
			a := newTestApp(t)
			a.SetSearchIndexEnabled(enabled)
			src := &fakeSearchProvider{fakeBaseProvider: fakeBaseProvider{list: map[string][]domain.Node{
				"/photos": {
					{Path: "/photos/sub", Ref: "/photos/sub", Name: "sub", IsDir: true},
					{Path: "/photos/top.pdf", Ref: "/photos/top.pdf", Name: "top.pdf"},
				},
				"/photos/sub": {
					{Path: "/photos/sub/needle.pdf", Ref: "/photos/sub/needle.pdf", Name: "needle.pdf"},
				},
			}}}
			dst := &fakeSearchProvider{fakeBaseProvider: fakeBaseProvider{list: map[string][]domain.Node{}}}
			addTestMount(t, a, "m-src", "源盘", domain.ProviderDrive, src)
			addTestMount(t, a, "m-dst", "目标盘", domain.ProviderDropbox, dst)
			job := &domain.SyncJob{
				ID: "j1", Name: "photos", SrcMount: "m-src", SrcRef: "/photos",
				DstMount: "m-dst", DstRef: "/backup",
				Direction: domain.DirectionCopy, RunOn: domain.RunOnLocal,
				Compare: domain.CompareSizeTime,
			}
			if _, err := a.PreviewJob(context.Background(), job); err != nil {
				t.Fatalf("PreviewJob: %v", err)
			}
			found, err := a.DB.SearchLocal("m-src", "needle", 50)
			if err != nil {
				t.Fatalf("SearchLocal: %v", err)
			}
			if enabled && len(found) != 1 {
				t.Fatalf("scan should index the deep file, found %v", nodeNames(found))
			}
			if !enabled && len(found) != 0 {
				t.Fatalf("index hook off must not populate the index, found %v", nodeNames(found))
			}
		})
	}
}

func TestSearchMasterSwitchDefault(t *testing.T) {
	a := newTestApp(t)
	if got, _ := a.GetSettings(); !got.SearchCrossMountLive {
		t.Fatalf("fresh install: master live search should default on")
	}
}

// TestSearchLiveSwitchPersistsAndAgreesWithSearch is the
// regression test for the §21 gap-1 fix: the per-mount switch
// lives in the mount config map ("search_live"), but the
// Settings page reads it off Mount.SearchLive — so the field,
// the DB row and the search behaviour must agree, with no
// restart and no "toggle once to fix it" in between.
func TestSearchLiveSwitchPersistsAndAgreesWithSearch(t *testing.T) {
	a := newTestApp(t)
	live := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/a.pdf", Ref: "/a.pdf", Name: "a.pdf"},
	}}
	addTestMount(t, a, "m1", "盘一", domain.ProviderDrive, live)
	svc := a.BindService()

	// Fresh mount: no "search_live" key in the config map means
	// on — the DB load path must say so (this is what a restart
	// reads).
	persisted, err := a.DB.ListMounts()
	if err != nil {
		t.Fatalf("ListMounts: %v", err)
	}
	if len(persisted) != 1 || !persisted[0].Mount.SearchLive {
		t.Fatalf("fresh mount must load SearchLive=true, got %+v", persisted)
	}

	// Flip off: the DB row AND the live in-memory handle must
	// agree at once — the Settings page reads the handle, and
	// must not need a restart to show the saved value.
	if err := svc.SetMountSearchLive(context.Background(), "m1", false); err != nil {
		t.Fatalf("SetMountSearchLive(false): %v", err)
	}
	if persisted, err = a.DB.ListMounts(); err != nil || len(persisted) != 1 || persisted[0].Mount.SearchLive {
		t.Fatalf("switch off must persist, persisted=%+v err=%v", persisted, err)
	}
	if handles := a.ListMounts(); len(handles) != 1 || handles[0].SearchLive {
		t.Fatalf("switch off must show on the live handle at once, got %+v", handles)
	}
	res, err := a.SearchAll(context.Background(), "a")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if g := searchGroup(t, res, "m1"); g.LiveEnabled || g.Source != "local" {
		t.Fatalf("switched-off mount must search local-only: %+v", g)
	}
	if live.calls() != 0 {
		t.Fatalf("switched-off mount must not be searched live")
	}

	// Flip back on: same agreement, and live search resumes.
	if err := svc.SetMountSearchLive(context.Background(), "m1", true); err != nil {
		t.Fatalf("SetMountSearchLive(true): %v", err)
	}
	if persisted, err = a.DB.ListMounts(); err != nil || len(persisted) != 1 || !persisted[0].Mount.SearchLive {
		t.Fatalf("switch on must persist, persisted=%+v err=%v", persisted, err)
	}
	if handles := a.ListMounts(); len(handles) != 1 || !handles[0].SearchLive {
		t.Fatalf("switch on must show on the live handle at once, got %+v", handles)
	}
	res, err = a.SearchAll(context.Background(), "a")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if g := searchGroup(t, res, "m1"); !g.LiveEnabled || g.Source != "live" {
		t.Fatalf("switched-on mount must search live: %+v", g)
	}
	if live.calls() != 1 {
		t.Fatalf("switched-on mount must be searched live once, got %d", live.calls())
	}
}

// TestSearchAllLiveEmptyMergesLocal (S7): a live search that comes
// back empty must not throw the local index away — the file may be
// in a directory the server search missed. The group then honestly
// reports source "local". When both sources are empty the group
// stays "live": the server really said nothing, and the local index
// was asked too, so the empty state is honest.
func TestSearchAllLiveEmptyMergesLocal(t *testing.T) {
	a := newTestApp(t)
	live := &fakeSearchProvider{searchResults: []domain.Node{}}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, live)
	if err := a.DB.UpsertNodes("m-drive", "", []domain.Node{
		{Path: "/local-report.pdf", Ref: "/local-report.pdf", Name: "local-report.pdf"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	res, err := a.SearchAll(context.Background(), "report")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	g := searchGroup(t, res, "m-drive")
	if g.Source != "local" {
		t.Fatalf("live-empty group must report source local, got %+v", g)
	}
	if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "local-report.pdf" {
		t.Fatalf("live-empty group nodes: %v, want the local-index match", got)
	}

	other := &fakeSearchProvider{searchResults: []domain.Node{}}
	addTestMount(t, a, "m-drop", "Dropbox 盘", domain.ProviderDropbox, other)
	res, err = a.SearchAll(context.Background(), "zzz-no-such-file")
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	g = searchGroup(t, res, "m-drop")
	if g.Source != "live" || len(g.Nodes) != 0 {
		t.Fatalf("both-empty group must stay live + empty, got %+v", g)
	}
}

// TestSearchAllConcurrentDifferentQueries429NotRetried (#5): the
// gap the old tests never covered — two DIFFERENT queries racing
// on one mount. The second waits behind the first, becomes leader,
// and must re-check the session 429 flag instead of issuing its
// own query to the just-throttled server.
func TestSearchAllConcurrentDifferentQueries429NotRetried(t *testing.T) {
	a := newTestApp(t)
	limited := &fakeSearchProvider{
		searchErr: errors.New("http: rate limited (429), giving up after 1 retry"),
		release:   make(chan struct{}),
	}
	addTestMount(t, a, "m-drime", "Drime 盘", domain.ProviderDrime, limited)
	if err := a.DB.UpsertNodes("m-drime", "", []domain.Node{
		{Path: "/cached.pdf", Ref: "/cached.pdf", Name: "cached.pdf"},
	}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	errs := make(chan error, 2)
	results := make(chan *SearchAllResult, 2)
	// Different queries, both matching the cached file — the
	// point is the second query, not the second spelling.
	for _, q := range []string{"cache", "cached"} {
		go func(q string) {
			res, err := a.SearchAll(context.Background(), q)
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}(q)
	}
	// Wait until the first live query is in flight, then let it
	// fail with a 429.
	deadline := time.Now().Add(2 * time.Second)
	for limited.calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if limited.calls() != 1 {
		t.Fatalf("live query should have started once, calls=%d", limited.calls())
	}
	close(limited.release)
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			g := searchGroup(t, res, "m-drime")
			if g.Source != "local" || !g.RateLimited {
				t.Fatalf("429 group: %+v", g)
			}
			if got := nodeNames(g.Nodes); len(got) != 1 || got[0] != "cached.pdf" {
				t.Fatalf("429 group nodes (local fallback): %v", got)
			}
		case err := <-errs:
			t.Fatalf("SearchAll: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for searches")
		}
	}
	if limited.calls() != 1 {
		t.Fatalf("429 mount must be queried exactly once per session, got %d", limited.calls())
	}
}

// TestSearchAllCancelKeepsRateLimitedFlag (S6): the cancel branch
// used to hardcode RateLimited=false. A mount throttled by a
// sibling query while this query was being cancelled must still
// report itself throttled — the flag is re-read, not hardcoded.
func TestSearchAllCancelKeepsRateLimitedFlag(t *testing.T) {
	a := newTestApp(t)
	slow := &fakeSearchProvider{release: make(chan struct{})}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, slow)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *SearchAllResult, 1)
	go func() {
		res, _ := a.SearchAll(ctx, "s")
		done <- res
	}()
	deadline := time.Now().Add(2 * time.Second)
	for slow.calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if slow.calls() != 1 {
		t.Fatalf("live query should have started once, calls=%d", slow.calls())
	}
	// A sibling query's 429 lands while this query is in flight.
	a.markSearchRateLimited("m-drive")
	cancel()
	select {
	case res := <-done:
		g := searchGroup(t, res, "m-drive")
		if !g.RateLimited {
			t.Fatalf("cancelled search on a throttled mount must still report rate-limited: %+v", g)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for cancelled search")
	}
}

// TestSearchAllLiveFailureLogsRawError (#12): the UI gets the human
// sentence, but the raw provider error must reach the backend log.
func TestSearchAllLiveFailureLogsRawError(t *testing.T) {
	buf := captureLog(t)
	a := newTestApp(t)
	broken := &fakeSearchProvider{searchErr: errors.New("upstream exploded (503)")}
	addTestMount(t, a, "m-box", "Box 盘", domain.ProviderBox, broken)

	res, err := a.SearchAll(context.Background(), "pdf")
	if err != nil {
		t.Fatalf("SearchAll must not fail for one mount's error: %v", err)
	}
	g := searchGroup(t, res, "m-box")
	if g.Error == "" {
		t.Fatalf("failed mount must carry a human reason")
	}
	if !strings.Contains(buf.String(), "upstream exploded (503)") {
		t.Fatalf("raw live-search error must be logged, log was: %q", buf.String())
	}
}

// TestMountSearchLiveMapFailClosed (S11): a DB read failure must
// never flip mounts to live search. A mount with no persisted
// switch row has no entry (off), and a nil DB yields an empty map.
func TestMountSearchLiveMapFailClosed(t *testing.T) {
	a := newTestApp(t)
	m := a.mountSearchLiveMap()
	if _, ok := m["ghost"]; ok {
		t.Fatalf("unpersisted mount must have no live-switch entry, got %v", m)
	}
	empty := (&App{}).mountSearchLiveMap()
	if len(empty) != 0 {
		t.Fatalf("nil-DB map must be empty, got %v", empty)
	}
	live := &fakeSearchProvider{searchResults: []domain.Node{
		{Path: "/a.pdf", Ref: "/a.pdf", Name: "a.pdf"},
	}}
	addTestMount(t, a, "m1", "盘一", domain.ProviderDrive, live)
	if m = a.mountSearchLiveMap(); !m["m1"] {
		t.Fatalf("persisted fresh mount must read live on, got %v", m)
	}
}

// TestSearchLiveFreshMountDefaultsOn covers the other half of
// the gap-1 fix: a mount added through the wizard must carry
// SearchLive=true in memory from the start — its persisted
// config has no "search_live" key (which means on at load), so
// a false in-memory value would show the switch off until the
// next restart.
func TestSearchLiveFreshMountDefaultsOn(t *testing.T) {
	a := newTestApp(t)
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "本地盘", Provider: domain.ProviderLocal, LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	if !m.SearchLive {
		t.Fatalf("fresh mount must default SearchLive=true, got %+v", m)
	}
	if handles := a.ListMounts(); len(handles) != 1 || !handles[0].SearchLive {
		t.Fatalf("fresh mount handle must show SearchLive=true, got %+v", handles)
	}
	persisted, err := a.DB.ListMounts()
	if err != nil {
		t.Fatalf("ListMounts: %v", err)
	}
	if len(persisted) != 1 || !persisted[0].Mount.SearchLive {
		t.Fatalf("fresh mount must reload SearchLive=true, got %+v", persisted)
	}
}

// fakeRecursiveProvider is fakeBaseProvider plus ListRecursive
// (the Drive/Dropbox shape): it answers the whole subtree under
// the scan root in one call, node.Path a full display path with
// a leading slash, exactly like the real drivers.
type fakeRecursiveProvider struct {
	*fakeBaseProvider
	recursive []domain.Node
}

func (f *fakeRecursiveProvider) ListRecursive(context.Context, string) ([]domain.Node, error) {
	return f.recursive, nil
}

// TestIndexingProviderForwardsRecursiveList (v0.72.63): the
// desktop scan chain wraps the driver in indexingProvider inside
// gatedProvider, so the wrapper must forward RecursiveLister —
// hiding it silently kept every desktop Drive/Dropbox scan on
// the per-folder walk (only the Agent, index off, got the
// server-side listing). The forwarded subtree is filed into the
// search index grouped per directory: deep nodes land, and stale
// rows are cleared at every level — a deleted deep file, an
// emptied folder's children, and (empty result) the root's
// direct children. A non-recursive inner driver reports
// ErrNotImplemented, which the scan treats as "fall back to the
// walk".
func TestIndexingProviderForwardsRecursiveList(t *testing.T) {
	a := newTestApp(t)
	seed := func(parent string, paths ...string) {
		t.Helper()
		nodes := make([]domain.Node, 0, len(paths))
		for _, p := range paths {
			nodes = append(nodes, domain.Node{Path: p, Ref: p, Name: p[strings.LastIndex(p, "/")+1:]})
		}
		if err := a.DB.UpsertNodes("m1", parent, nodes); err != nil {
			t.Fatalf("seed UpsertNodes(%q): %v", parent, err)
		}
	}
	// Stale index rows from an earlier browse/scan: a root file
	// since deleted, a deep file since deleted, and a child of a
	// folder that has since been emptied.
	seed("/photos", "/photos/old.txt")
	seed("/photos/sub", "/photos/sub/stale.txt", "/photos/sub/keep.txt")
	seed("/photos/empty", "/photos/empty/gone.txt")

	fake := &fakeRecursiveProvider{
		fakeBaseProvider: &fakeBaseProvider{},
		recursive: []domain.Node{
			{Path: "/photos/top.txt", Ref: "photos/top.txt", Name: "top.txt", Size: 1},
			{Path: "/photos/sub", Ref: "photos/sub", Name: "sub", IsDir: true},
			{Path: "/photos/sub/keep.txt", Ref: "photos/sub/keep.txt", Name: "keep.txt", Size: 2},
			{Path: "/photos/sub/nested", Ref: "photos/sub/nested", Name: "nested", IsDir: true},
			{Path: "/photos/sub/nested/deep.txt", Ref: "photos/sub/nested/deep.txt", Name: "deep.txt", Size: 3},
			{Path: "/photos/empty", Ref: "photos/empty", Name: "empty", IsDir: true},
		},
	}
	p := indexingProvider{Provider: fake, db: a.DB, mountID: "m1"}
	rl, ok := storage.Provider(p).(storage.RecursiveLister)
	if !ok {
		t.Fatal("indexingProvider does not expose RecursiveLister; the scan would fall back to the walk")
	}
	nodes, err := rl.ListRecursive(context.Background(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != len(fake.recursive) {
		t.Fatalf("nodes = %d, want the inner listing (%d)", len(nodes), len(fake.recursive))
	}

	indexed := func(query string) bool {
		t.Helper()
		hits, err := a.DB.SearchLocal("m1", query, 50)
		if err != nil {
			t.Fatalf("SearchLocal(%q): %v", query, err)
		}
		return len(hits) > 0
	}
	for _, want := range []string{"top.txt", "keep.txt", "deep.txt"} {
		if !indexed(want) {
			t.Errorf("%s not in the search index after the recursive scan", want)
		}
	}
	for _, gone := range []string{"old.txt", "stale.txt", "gone.txt"} {
		if indexed(gone) {
			t.Errorf("stale %s still in the search index after the recursive scan", gone)
		}
	}

	// An empty subtree clears the root's direct children.
	fake.recursive = nil
	if _, err := rl.ListRecursive(context.Background(), "/photos"); err != nil {
		t.Fatal(err)
	}
	if indexed("top.txt") {
		t.Error("top.txt still indexed after an empty recursive listing of /photos")
	}

	// A driver without ListRecursive reports ErrNotImplemented.
	p2 := indexingProvider{Provider: &fakeBaseProvider{}, db: a.DB, mountID: "m1"}
	if _, err := p2.ListRecursive(context.Background(), "photos"); !errors.Is(err, storage.ErrNotImplemented) {
		t.Fatalf("err = %v, want ErrNotImplemented", err)
	}
}
