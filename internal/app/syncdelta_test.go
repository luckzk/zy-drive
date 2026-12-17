// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
)

// fakeDeltaSrc is a DeltaSource source with scripted change
// batches keyed by cursor, a root Stat, and List answers for
// arrived-folder subtree scans / rescan fallbacks. List calls
// are counted so tests can prove the source tree was not
// rescanned.
type fakeDeltaSrc struct {
	storage.Provider
	root       domain.Node
	byCursor   map[string]fakeDeltaAnswer
	listByRef  map[string][]domain.Node
	listCalls  int
	deltaCalls []string
}

type fakeDeltaAnswer struct {
	changes   []domain.Node
	newCursor string
	err       error
}

func (f *fakeDeltaSrc) Caps() domain.Caps { return domain.Caps{SupportsDelta: true} }

func (f *fakeDeltaSrc) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if ref == "photos" || ref == "/photos" {
		return f.root, nil
	}
	return domain.Node{}, fmt.Errorf("fake: no such ref %q: %w", ref, storage.ErrNotFound)
}

func (f *fakeDeltaSrc) List(ctx context.Context, ref string) ([]domain.Node, error) {
	f.listCalls++
	if nodes, ok := f.listByRef[ref]; ok {
		return nodes, nil
	}
	return nil, fmt.Errorf("fake: list %q: %w", ref, storage.ErrNotFound)
}

func (f *fakeDeltaSrc) Delta(ctx context.Context, cursor string) ([]domain.Node, string, error) {
	f.deltaCalls = append(f.deltaCalls, cursor)
	if ans, ok := f.byCursor[cursor]; ok {
		return ans.changes, ans.newCursor, ans.err
	}
	if cursor == "" {
		return nil, "cursor-fresh", nil
	}
	return nil, cursor, nil
}

// fakeDst answers target Stat checks from a path map.
type fakeDst struct {
	storage.Provider
	nodes map[string]domain.Node
}

func (f *fakeDst) Caps() domain.Caps { return domain.Caps{} }

func (f *fakeDst) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if ref == "" || ref == "/" {
		return domain.Node{Path: "/", IsDir: true, Size: -1}, nil
	}
	if n, ok := f.nodes[ref]; ok {
		return n, nil
	}
	return domain.Node{}, fmt.Errorf("fake dst: %q: %w", ref, storage.ErrNotFound)
}

func (f *fakeDst) List(ctx context.Context, ref string) ([]domain.Node, error) {
	var out []domain.Node
	for _, n := range f.nodes {
		out = append(out, n)
	}
	return out, nil
}

func deltaNode(id, path string, size int64) domain.Node {
	name := path[strings.LastIndex(path, "/")+1:]
	return domain.Node{
		Ref: id, StableID: id, Path: path, Name: name, Size: size,
		ModTime: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
	}
}

func seedDeltaBaseline(t *testing.T, a *App, job *domain.SyncJob, cursor string) {
	t.Helper()
	src := &sync.Snapshot{Nodes: map[string]domain.Node{
		"/a.txt":     deltaNode("id-a", "/a.txt", 3),
		"/b.txt":     deltaNode("id-b", "/b.txt", 3),
		"/sub":       {Ref: "id-sub", StableID: "id-sub", Path: "/sub", Name: "sub", IsDir: true, Size: -1},
		"/sub/c.txt": deltaNode("id-c", "/sub/c.txt", 3),
	}}
	dstJSON, _ := json.Marshal(src)
	srcJSON, _ := json.Marshal(src)
	if err := a.DB.SaveSyncBaseline(&cache.SyncBaselineRow{
		JobID: job.ID, Fingerprint: a.jobFingerprint(job),
		SrcJSON: string(srcJSON), DstJSON: string(dstJSON),
		ScannedAt: time.Now().Add(-time.Hour), DeltaCursor: cursor,
	}); err != nil {
		t.Fatal(err)
	}
}

func installDeltaJob(t *testing.T, a *App, src *fakeDeltaSrc, dst *fakeDst) *domain.SyncJob {
	t.Helper()
	a.setHandle("m-src", MountHandle{
		Mount:    &domain.Mount{ID: "m-src", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: src,
	})
	a.setHandle("m-dst", MountHandle{
		Mount:    &domain.Mount{ID: "m-dst", Provider: domain.ProviderOneDrive, Status: domain.MountOK},
		Provider: dst,
	})
	deleteOn := true
	job := &domain.SyncJob{
		DeleteEnabled: &deleteOn,
		ID:            "j-delta", Name: "delta mirror",
		SrcMount: "m-src", SrcRef: "photos",
		DstMount: "m-dst", DstRef: "",
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	return job
}

// TestDeltaIncrementalPlan (v0.72.73): with a cursor bound to
// the baseline, 增量同步 plans from the change feed — modified,
// deleted (ID-only), new, moved-within-root, moved-in folder
// (subtree listed once), outside-root ignored — without
// listing the source tree, and completing the round advances
// the baseline cursor.
func TestDeltaIncrementalPlan(t *testing.T) {
	a := newTestApp(t)
	removed := deltaNode("id-b", "", 3)
	removed.Extra = map[string]string{"removed": "true"}
	src := &fakeDeltaSrc{
		root: domain.Node{Ref: "id-root", StableID: "id-root", Path: "/photos", Name: "photos", IsDir: true, Size: -1},
		byCursor: map[string]fakeDeltaAnswer{
			"cursor-1": {
				newCursor: "cursor-2",
				changes: []domain.Node{
					deltaNode("id-a", "/photos/a.txt", 5),  // modified
					removed,                                // deleted, ID only
					deltaNode("id-d", "/photos/d.txt", 1),  // new
					deltaNode("id-c", "/photos/c2.txt", 3), // moved within root
					deltaNode("id-x", "/other/x.txt", 9),   // outside root: ignore
					{Ref: "id-newdir", StableID: "id-newdir", Path: "/photos/newdir", Name: "newdir", IsDir: true, Size: -1},
				},
			},
		},
		listByRef: map[string][]domain.Node{
			"id-newdir": {deltaNode("id-e", "/photos/newdir/e.txt", 2)},
		},
	}
	dst := &fakeDst{nodes: map[string]domain.Node{
		"/a.txt":     deltaNode("t-a", "/a.txt", 3),
		"/b.txt":     deltaNode("t-b", "/b.txt", 3),
		"/sub/c.txt": deltaNode("t-c", "/sub/c.txt", 3),
	}}
	job := installDeltaJob(t, a, src, dst)
	seedDeltaBaseline(t, a, job, "cursor-1")

	var logs []string
	plan, err := a.PlanForRunMode(context.Background(), job, nil,
		func(s string) { logs = append(logs, s) }, true)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Incremental || !strings.Contains(plan.IncrementalNote, "变更游标，免重扫") {
		t.Fatalf("plan note = %q, want 免重扫 wording", plan.IncrementalNote)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "免重扫") {
		t.Fatalf("logs do not say 免重扫: %v", logs)
	}
	got := map[string]domain.RunItemAction{}
	for _, it := range plan.Items {
		got[it.Path] = it.Action
	}
	want := map[string]domain.RunItemAction{
		"/a.txt":        domain.ActionUpdate,
		"/b.txt":        domain.ActionDelete,
		"/d.txt":        domain.ActionUpload,
		"/c2.txt":       domain.ActionUpload,
		"/sub/c.txt":    domain.ActionDelete,
		"/newdir/e.txt": domain.ActionUpload,
	}
	if len(got) != len(want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
	for p, act := range want {
		if got[p] != act {
			t.Fatalf("item %s = %s, want %s (all: %v)", p, got[p], act, got)
		}
	}
	// Only the arrived folder's subtree was listed — the source
	// tree itself was not rescanned.
	if src.listCalls != 1 {
		t.Fatalf("source List calls = %d, want 1 (arrived folder only)", src.listCalls)
	}
	// The round's snapshot carries the consumed cursor;
	// completing it advances the baseline cursor + listing.
	row, ok, err := a.DB.GetSyncSnapshot(job.ID)
	if err != nil || !ok || row.DeltaCursor != "cursor-2" {
		t.Fatalf("snapshot cursor = %q ok=%v err=%v, want cursor-2", row.DeltaCursor, ok, err)
	}
	a.completeSnapshot(job.ID, nil, nil)
	base, ok, err := a.DB.GetSyncBaseline(job.ID)
	if err != nil || !ok || base.DeltaCursor != "cursor-2" {
		t.Fatalf("baseline cursor = %q ok=%v err=%v, want cursor-2", base.DeltaCursor, ok, err)
	}
	var baseSrc sync.Snapshot
	if err := json.Unmarshal([]byte(base.SrcJSON), &baseSrc); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/d.txt", "/newdir/e.txt", "/c2.txt"} {
		if _, ok := baseSrc.Nodes[p]; !ok {
			t.Fatalf("baseline source missing %s: %v", p, baseSrc.Nodes)
		}
	}
	for _, p := range []string{"/b.txt", "/sub/c.txt"} {
		if _, ok := baseSrc.Nodes[p]; ok {
			t.Fatalf("baseline source still has deleted %s", p)
		}
	}
}

// TestDeltaIncrementalCursorInvalidFallsBackFull (v0.72.73): a
// dead baseline cursor falls back to a full round that
// rebuilds the baseline, capturing a fresh cursor before its
// scan — never a silent stale plan.
func TestDeltaIncrementalCursorInvalidFallsBackFull(t *testing.T) {
	a := newTestApp(t)
	src := &fakeDeltaSrc{
		root: domain.Node{Ref: "id-root", StableID: "id-root", Path: "/photos", Name: "photos", IsDir: true, Size: -1},
		byCursor: map[string]fakeDeltaAnswer{
			"cursor-dead": {err: fmt.Errorf("drive api 410: invalid page token")},
		},
		listByRef: map[string][]domain.Node{
			"photos": {deltaNode("id-a", "/photos/a.txt", 3)},
		},
	}
	dst := &fakeDst{nodes: map[string]domain.Node{}}
	job := installDeltaJob(t, a, src, dst)
	seedDeltaBaseline(t, a, job, "cursor-dead")

	var logs []string
	plan, err := a.PlanForRunMode(context.Background(), job, nil,
		func(s string) { logs = append(logs, s) }, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Incremental {
		t.Fatalf("plan marked incremental after cursor death: %+v", plan)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "变更游标已失效，回退完整同步") {
		t.Fatalf("fallback not logged: %v", logs)
	}
	row, ok, err := a.DB.GetSyncSnapshot(job.ID)
	if err != nil || !ok || row.DeltaCursor != "cursor-fresh" {
		t.Fatalf("snapshot cursor = %q ok=%v err=%v, want cursor-fresh captured before full scan", row.DeltaCursor, ok, err)
	}
}

// TestIncrementalLegacyBaselineRescanCapturesCursor
// (v0.72.73): a baseline without a cursor takes the rescan
// incremental once, captures a cursor before scanning, and
// completing the round binds it — the next incremental is
// 免重扫.
func TestIncrementalLegacyBaselineRescanCapturesCursor(t *testing.T) {
	a := newTestApp(t)
	src := &fakeDeltaSrc{
		root: domain.Node{Ref: "id-root", StableID: "id-root", Path: "/photos", Name: "photos", IsDir: true, Size: -1},
		listByRef: map[string][]domain.Node{
			"photos": {
				deltaNode("id-a", "/photos/a.txt", 3),
				deltaNode("id-b", "/photos/b.txt", 3),
			},
		},
	}
	dst := &fakeDst{nodes: map[string]domain.Node{
		"/a.txt": deltaNode("t-a", "/a.txt", 3),
		"/b.txt": deltaNode("t-b", "/b.txt", 3),
	}}
	job := installDeltaJob(t, a, src, dst)
	seedDeltaBaseline(t, a, job, "") // legacy: no cursor

	plan, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.IncrementalNote, "重扫源端") {
		t.Fatalf("plan note = %q, want 重扫源端 wording", plan.IncrementalNote)
	}
	row, ok, err := a.DB.GetSyncSnapshot(job.ID)
	if err != nil || !ok || row.DeltaCursor != "cursor-fresh" {
		t.Fatalf("snapshot cursor = %q ok=%v err=%v, want cursor-fresh", row.DeltaCursor, ok, err)
	}
	a.completeSnapshot(job.ID, nil, nil)
	if cursor, ok := a.baselineDeltaCursor(job); !ok || cursor != "cursor-fresh" {
		t.Fatalf("baselineDeltaCursor = %q ok=%v, want cursor-fresh", cursor, ok)
	}
}

// TestApplyDeltaChangesUnknownAndMovedOut (v0.72.73): an
// unplaceable change declines (caller rescans); a file moved
// out of the root and a deleted folder both clear their
// baseline subtree.
func TestApplyDeltaChangesUnknownAndMovedOut(t *testing.T) {
	base := &sync.Snapshot{Nodes: map[string]domain.Node{
		"/a.txt":     deltaNode("id-a", "/a.txt", 3),
		"/sub":       {Ref: "id-sub", StableID: "id-sub", Path: "/sub", Name: "sub", IsDir: true, Size: -1},
		"/sub/c.txt": deltaNode("id-c", "/sub/c.txt", 3),
	}}
	root := domain.Node{StableID: "id-root", Path: "/photos", Name: "photos", IsDir: true, Size: -1}

	unknownNode := deltaNode("id-z", "/z.txt", 1)
	unknownNode.Extra = map[string]string{"pathUnknown": "true"}
	if _, _, unknown := applyDeltaChanges(base, []domain.Node{unknownNode}, root, false, false); unknown == "" {
		t.Fatal("pathUnknown change was not declined")
	}

	removedDir := domain.Node{Ref: "id-sub", StableID: "id-sub", Name: "sub", IsDir: true, Size: -1,
		Extra: map[string]string{"removed": "true"}}
	snap, _, unknown := applyDeltaChanges(base, []domain.Node{
		deltaNode("id-a", "/elsewhere/a.txt", 3), // moved out
		removedDir,                               // folder deleted
	}, root, false, false)
	if unknown != "" {
		t.Fatalf("unknown = %q, want clean apply", unknown)
	}
	if len(snap.Nodes) != 0 {
		t.Fatalf("snapshot after move-out + folder delete = %v, want empty", snap.Nodes)
	}
}
