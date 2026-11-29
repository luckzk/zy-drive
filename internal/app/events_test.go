// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// waitForEvent blocks until an event arrives on ch or the test
// times out. The background refresh publishes asynchronously, so
// tests must wait instead of assuming the goroutine already ran.
func waitForEvent(t *testing.T, ch chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(timeout):
		t.Fatal("timed out waiting for an EventBus event")
		return Event{}
	}
}

// TestBrowseWarmCachePublishesRefreshedEvent: the core of the
// v0.22.0 EventBus wiring — a warm-cache Browse returns the stale
// listing at once and the background refresh publishes
// browse.refreshed (with the directory ref) after writing the
// fresh listing to the cache. The frontend subscribes to exactly
// this event to reload without another cloud List.
func TestBrowseWarmCachePublishesRefreshedEvent(t *testing.T) {
	a := newTestApp(t)
	fresh := domain.Node{Path: "/new.txt", Ref: "/new.txt", Name: "new.txt", Size: 7, ModTime: time.Now()}
	p := &fakeBaseProvider{list: map[string][]domain.Node{"": {fresh}}}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	stale := domain.Node{Path: "/old.txt", Ref: "/old.txt", Name: "old.txt", Size: 1, ModTime: time.Now()}
	if err := a.DB.UpsertNodes("m-s3", "", []domain.Node{stale}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	ch := a.Events().Subscribe()
	defer a.Events().Unsubscribe(ch)
	got, err := a.Browse(context.Background(), "m-s3", "")
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	if len(got) != 1 || got[0].Path != "/old.txt" {
		t.Fatalf("Browse should return the cached listing first, got %+v", got)
	}
	ev := waitForEvent(t, ch, 5*time.Second)
	if ev.Type != EventBrowseRefreshed || ev.MountID != "m-s3" || ev.Ref != "" {
		t.Fatalf("event = %+v, want {browse.refreshed m-s3 ref=\"\"}", ev)
	}
	cached, err := a.DB.ListCached("m-s3", "")
	if err != nil {
		t.Fatalf("ListCached: %v", err)
	}
	if len(cached) != 1 || cached[0].Path != "/new.txt" {
		t.Fatalf("cache after refresh = %+v, want the fresh listing", cached)
	}
}

// TestBrowseWarmCacheErrorPublishesBrowseError: a warm-cache Browse
// whose background refresh fails must publish browse.error with
// the human message (never the raw provider text) — the frontend
// toasts it while keeping the cached listing on screen.
func TestBrowseWarmCacheErrorPublishesBrowseError(t *testing.T) {
	a := newTestApp(t)
	p := &failingListProvider{err: errors.New("storage: s3.List: operation error S3: ListObjectsV2, https response error StatusCode: 403, AccessDenied")}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	stale := domain.Node{Path: "/old.txt", Ref: "/old.txt", Name: "old.txt", Size: 1, ModTime: time.Now()}
	if err := a.DB.UpsertNodes("m-s3", "", []domain.Node{stale}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	ch := a.Events().Subscribe()
	defer a.Events().Unsubscribe(ch)
	if _, err := a.Browse(context.Background(), "m-s3", ""); err != nil {
		t.Fatalf("warm-cache Browse must not fail on a background error: %v", err)
	}
	ev := waitForEvent(t, ch, 5*time.Second)
	if ev.Type != EventBrowseError || ev.MountID != "m-s3" || ev.Ref != "" {
		t.Fatalf("event = %+v, want {browse.error m-s3 ref=\"\"}", ev)
	}
	if strings.Contains(ev.Message, "StatusCode") || strings.Contains(ev.Message, "AccessDenied") {
		t.Fatalf("browse.error leaks raw provider text: %q", ev.Message)
	}
	if !strings.Contains(ev.Message, "S3 拒绝访问") {
		t.Fatalf("browse.error should explain the 403 in plain language, got %q", ev.Message)
	}
}

// countingListProvider counts List calls without touching the
// network (the embedded fake answers from its map).
type countingListProvider struct {
	*fakeBaseProvider
	calls int
}

func (p *countingListProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	p.calls++
	return p.fakeBaseProvider.List(ctx, ref)
}

// TestBrowseCachedDoesNotRefresh: BrowseCached is the read the UI
// does when a browse.refreshed event arrives — it must never List
// the cloud, or the reload would spawn another refresh whose
// event would reload again (unbounded refresh loop).
func TestBrowseCachedDoesNotRefresh(t *testing.T) {
	a := newTestApp(t)
	node := domain.Node{Path: "/a.txt", Ref: "/a.txt", Name: "a.txt", Size: 3, ModTime: time.Now()}
	p := &countingListProvider{fakeBaseProvider: &fakeBaseProvider{list: map[string][]domain.Node{"": {node}}}}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	if err := a.DB.UpsertNodes("m-s3", "", []domain.Node{node}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	for i := 0; i < 2; i++ {
		got, err := a.BrowseCached("m-s3", "")
		if err != nil {
			t.Fatalf("BrowseCached: %v", err)
		}
		if len(got) != 1 || got[0].Path != "/a.txt" {
			t.Fatalf("BrowseCached = %+v, want the cached node", got)
		}
	}
	if p.calls != 0 {
		t.Fatalf("BrowseCached listed the cloud %d times, want 0", p.calls)
	}
	if _, err := a.BrowseCached("no-such-mount", ""); err == nil {
		t.Fatal("BrowseCached on an unknown mount should error, like Browse")
	}
}

// TestRunJobPublishesJobDone: a local run that completes publishes
// job.done with the job id — the SyncJobs page subscribes to it to
// reload after Agent/scheduled runs (a run started from the page
// itself already reports inline). The run record is persisted
// before the publish, so a reload triggered by the event sees it.
func TestRunJobPublishesJobDone(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-event-done", Name: "event job",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	ch := a.Events().Subscribe()
	defer a.Events().Unsubscribe(ch)
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	ev := waitForEvent(t, ch, 5*time.Second)
	if ev.Type != EventJobDone || ev.JobID != job.ID {
		t.Fatalf("event = %+v, want {job.done %s}", ev, job.ID)
	}
	runs, err := a.DB.ListRuns(job.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns: %v, %d runs, want the recorded run before the event", err, len(runs))
	}
}
