// SPDX-License-Identifier: MPL-2.0
package app

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

type triggerRecorder struct {
	mu       sync.Mutex
	triggers []bool
}

func (r *triggerRecorder) trigger(job *domain.SyncJob, incremental bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.triggers = append(r.triggers, incremental)
	return nil
}

func (r *triggerRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.triggers)
}

func installLocalContinuous(t *testing.T, a *App, srcDir string) *domain.SyncJob {
	t.Helper()
	job := &domain.SyncJob{
		ID: "j-local-cont", Name: "local-cont",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + t.TempDir(),
		Direction: domain.DirectionCopy, Compare: domain.CompareSize,
		Exclude: []string{"*.log", "node_modules/"},
		RunOn:   domain.RunOnLocal, Enabled: true, Continuous: true,
	}
	if err := a.DB.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	seedBaseline(t, a, job)
	return job
}

func waitWatchState(t *testing.T, a *App, jobID string, cond func(err string, pending int) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s, ok, _ := a.DB.GetSyncWatchState(jobID)
		if ok && cond(s.LastError, s.Pending) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("watch state never %s: %+v ok=%v", what, s, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestContinuousLocalBatches: watcher start runs one catch-up
// incremental (fsnotify cannot replay downtime changes), a
// burst of writes batches into one more round over the quiet
// window, and excluded files do not trigger at all.
func TestContinuousLocalBatches(t *testing.T) {
	shrinkContinuousTimers(t)
	continuousDebounce = 60 * time.Millisecond
	a := newTestApp(t)
	src := t.TempDir()
	job := installLocalContinuous(t, a, src)
	if !a.ContinuousEligible(job) {
		t.Fatal("local source must be continuous-eligible")
	}
	agentJob := *job
	agentJob.RunOn = domain.RunOnAgent
	if a.ContinuousEligible(&agentJob) {
		t.Fatal("local source on an Agent must not be eligible")
	}
	rec := &triggerRecorder{}
	w := NewContinuousWatcher(a, rec.trigger, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitTriggers(t, &rec.mu, &rec.triggers, 1) // catch-up
	deadline := time.Now().Add(3 * time.Second)
	for !w.Watching(job.ID) {
		if time.Now().After(deadline) {
			t.Fatal("watcher never became active")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := waitTriggers(t, &rec.mu, &rec.triggers, 2)
	if !got[0] || !got[1] {
		t.Fatalf("triggers = %v, want incremental rounds", got)
	}
	time.Sleep(250 * time.Millisecond)
	if n := rec.count(); n != 2 {
		t.Fatalf("burst produced %d triggers, want 2 (catch-up + one batch)", n)
	}
	// Excluded by pattern: no round.
	if err := os.WriteFile(filepath.Join(src, "debug.log"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if n := rec.count(); n != 2 {
		t.Fatalf("excluded file triggered a round: %d triggers", n)
	}
}

// TestContinuousLocalNewSubdir: a subdirectory created (or a
// whole tree moved in) after watching started gets watched
// recursively, so changes inside it trigger rounds.
func TestContinuousLocalNewSubdir(t *testing.T) {
	shrinkContinuousTimers(t)
	continuousDebounce = 40 * time.Millisecond
	a := newTestApp(t)
	src := t.TempDir()
	job := installLocalContinuous(t, a, src)
	rec := &triggerRecorder{}
	w := NewContinuousWatcher(a, rec.trigger, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitTriggers(t, &rec.mu, &rec.triggers, 1)

	sub := filepath.Join(src, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 2)
	if err := os.WriteFile(filepath.Join(sub, "deep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 3)

	// Moved-in tree: nested dirs must be added recursively.
	elsewhere := t.TempDir()
	tree := filepath.Join(elsewhere, "tree", "inner")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(elsewhere, "tree"), filepath.Join(src, "tree")); err != nil {
		t.Fatal(err)
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 4)
	if err := os.WriteFile(filepath.Join(src, "tree", "inner", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 5)
}

// TestContinuousLocalRootDeleted: deleting the source folder
// flips the panel state to not-watching with the reason, and
// recreating it re-establishes the watch plus a catch-up round.
func TestContinuousLocalRootDeleted(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	src := filepath.Join(t.TempDir(), "src")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	job := installLocalContinuous(t, a, src)
	rec := &triggerRecorder{}
	w := NewContinuousWatcher(a, rec.trigger, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitTriggers(t, &rec.mu, &rec.triggers, 1)

	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	waitWatchState(t, a, job.ID, func(err string, pending int) bool {
		return strings.Contains(err, "不存在")
	}, "reported the deleted source")
	if w.Watching(job.ID) {
		t.Fatal("watcher claims to watch a deleted folder")
	}

	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "back.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 2) // catch-up after re-establish
	waitWatchState(t, a, job.ID, func(err string, pending int) bool {
		return err == ""
	}, "cleared the error after the folder came back")
	if !w.Watching(job.ID) {
		t.Fatal("watcher not active after folder recreated")
	}
}

// TestContinuousLocalDirCap: past the watched-directory cap
// the watcher degrades honestly (panel error suggesting 定时,
// not watching, no rounds) instead of exhausting fds; when the
// tree shrinks back under the cap it recovers by itself.
func TestContinuousLocalDirCap(t *testing.T) {
	shrinkContinuousTimers(t)
	oldCap := localWatchMaxDirs
	localWatchMaxDirs = 3
	t.Cleanup(func() { localWatchMaxDirs = oldCap })
	a := newTestApp(t)
	src := t.TempDir()
	for _, d := range []string{"d1", "d2", "d3", "d4", "d5"} {
		if err := os.Mkdir(filepath.Join(src, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	job := installLocalContinuous(t, a, src)
	rec := &triggerRecorder{}
	w := NewContinuousWatcher(a, rec.trigger, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitWatchState(t, a, job.ID, func(err string, pending int) bool {
		return strings.Contains(err, "子目录超过") && strings.Contains(err, "定时")
	}, "reported the directory cap")
	if w.Watching(job.ID) {
		t.Fatal("watcher claims active past the fd cap")
	}
	if n := rec.count(); n != 0 {
		t.Fatalf("capped watcher triggered %d rounds, want 0", n)
	}
	for _, d := range []string{"d3", "d4", "d5"} {
		if err := os.RemoveAll(filepath.Join(src, d)); err != nil {
			t.Fatal(err)
		}
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 1)
	if !w.Watching(job.ID) {
		t.Fatal("watcher did not recover under the cap")
	}
}

// TestContinuousLocalMountSource: a provider=local mount
// (mnt-…) as source resolves through its RootRef + display
// ref and watches that subtree.
func TestContinuousLocalMountSource(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	root := t.TempDir()
	sub := filepath.Join(root, "photos")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	a.setHandle("mnt-test", MountHandle{
		Mount: &domain.Mount{
			ID: "mnt-test", DisplayName: "本地盘", Provider: domain.ProviderLocal,
			RootRef: root, Status: domain.MountOK,
		},
	})
	job := &domain.SyncJob{
		ID: "j-mnt-cont", Name: "mnt-cont",
		SrcMount: "mnt-test", SrcRef: "/photos",
		DstMount: domain.LocalMountID, DstRef: "local://" + t.TempDir(),
		Direction: domain.DirectionCopy, Compare: domain.CompareSize,
		RunOn: domain.RunOnLocal, Enabled: true, Continuous: true,
	}
	if err := a.DB.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	seedBaseline(t, a, job)
	if p, ok, err := a.localSourcePath(job); !ok || err != nil || p != sub {
		t.Fatalf("localSourcePath = %q ok=%v err=%v, want %q", p, ok, err, sub)
	}
	if !a.ContinuousEligible(job) {
		t.Fatal("local mount source must be eligible")
	}
	rec := &triggerRecorder{}
	w := NewContinuousWatcher(a, rec.trigger, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitTriggers(t, &rec.mu, &rec.triggers, 1)
	if err := os.WriteFile(filepath.Join(sub, "p.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitTriggers(t, &rec.mu, &rec.triggers, 2)
}
