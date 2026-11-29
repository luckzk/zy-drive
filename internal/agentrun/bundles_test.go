// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
)

// newBundleRunner builds a Runner whose bundles live under a temp
// config dir, over the local-mount test app (newRunnerApp).
func newBundleRunner(t *testing.T) (*Runner, *cache.DB, string, string) {
	t.Helper()
	a, db, _, _ := newRunnerApp(t)
	srcID, dstID := mountIDs(t, a)
	r := New(a, db, scheduler.New())
	r.SetConfigDir(t.TempDir())
	return r, db, srcID, dstID
}

func TestArchiveBundleSplitAndOverwrite(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	b := &agentapi.Bundle{
		AgentName: "测试服务器",
		Scope:     "agent",
		Mounts: []agentapi.BundleMount{
			{Mount: domain.Mount{ID: srcID, Provider: domain.ProviderLocal}},
			{Mount: domain.Mount{ID: dstID, Provider: domain.ProviderLocal}},
		},
		Jobs: []domain.SyncJob{
			{ID: "job-aaaa", Name: "任务一", SrcMount: srcID, DstMount: dstID, Direction: domain.DirectionCopy},
			{ID: "job-bbbb", Name: "任务二", SrcMount: srcID, DstMount: srcID, Direction: domain.DirectionCopy},
		},
	}
	raw := []byte(`{"fake":"bundle-v1"}`)
	if err := r.archiveBundle(raw, b); err != nil {
		t.Fatalf("archiveBundle: %v", err)
	}
	dir := filepath.Join(r.configDir, "bundles")
	for _, id := range []string{"job-aaaa", "job-bbbb"} {
		p := filepath.Join(dir, id+".json")
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("archived %s missing: %v", id, err)
		}
		if string(got) != string(raw) {
			t.Fatalf("archived %s = %q, want the verbatim bundle", id, got)
		}
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("archived %s perm = %v, want 0600", id, st.Mode())
		}
		m, err := db.GetManifest(id)
		if err != nil {
			t.Fatalf("GetManifest(%s): %v", id, err)
		}
		sum := sha256.Sum256(raw)
		if m.BundleSHA256 != hex.EncodeToString(sum[:]) || m.BundleFile != p {
			t.Fatalf("manifest %s = %+v, want sha + path %s", id, m, p)
		}
	}
	// Re-push overwrites atomically: new bytes, same path, new sha.
	raw2 := []byte(`{"fake":"bundle-v2"}`)
	if err := r.archiveBundle(raw2, b); err != nil {
		t.Fatalf("re-archive: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "job-aaaa.json"))
	if string(got) != string(raw2) {
		t.Fatalf("re-archived job-aaaa = %q, want v2 bytes", got)
	}
	m, _ := db.GetManifest("job-aaaa")
	sum := sha256.Sum256(raw2)
	if m.BundleSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("manifest sha after re-push = %s, want v2 sha", m.BundleSHA256)
	}
}

func TestArchiveBundleRejectsTraversalID(t *testing.T) {
	r, _, _, _ := newBundleRunner(t)
	b := &agentapi.Bundle{Scope: "task", TaskID: "../evil",
		Jobs: []domain.SyncJob{{ID: "../evil", Name: "x"}}}
	if err := r.archiveBundle([]byte("{}"), b); err == nil {
		t.Fatal("archiveBundle with a traversal job ID must fail")
	}
}

func TestListBundlesMismatches(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	a := r.app
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	// Job in DB, no file, no manifest.
	infos, err := r.ListBundles()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].JobID != job.ID || infos[0].HasFile {
		t.Fatalf("list = %+v, want 1 job without a file", infos)
	}
	if !strings.Contains(infos[0].Mismatch, "没有对应的任务包") {
		t.Fatalf("mismatch = %q, want the DB-has-no-file note", infos[0].Mismatch)
	}
	// Orphan file: package present, job absent.
	orphan := filepath.Join(r.configDir, "bundles", "job-orphan.json")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	infos, err = r.ListBundles()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 {
		t.Fatalf("list = %d rows, want 2 (job + orphan file)", len(infos))
	}
	found := false
	for _, in := range infos {
		if in.JobID == "job-orphan" && strings.Contains(in.Mismatch, "库里没有这个任务") {
			found = true
		}
	}
	if !found {
		t.Fatalf("list = %+v, want the orphan file flagged", infos)
	}
	// Manifest without a file: flagged the other way.
	if err := db.SaveManifest(&cache.PackageManifest{
		JobID: job.ID, BundleFile: filepath.Join(r.configDir, "bundles", job.ID+".json"),
		ExportedAt: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
		BundleSHA256: "deadbeef", MountIDs: []string{srcID},
	}); err != nil {
		t.Fatal(err)
	}
	infos, _ = r.ListBundles()
	for _, in := range infos {
		if in.JobID == job.ID && !strings.Contains(in.Mismatch, "包文件缺失") {
			t.Fatalf("mismatch = %q, want the manifest-without-file note", in.Mismatch)
		}
	}
}

func TestDeleteJobCleansAllAndKeepsSharedMount(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	a := r.app
	job1 := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	job2 := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily 03:00")
	// Archive a bundle for each job + a run record for job1.
	raw := []byte(`{"fake":"bundle"}`)
	b := &agentapi.Bundle{Scope: "agent",
		Jobs: []domain.SyncJob{*job1, *job2}}
	if err := r.archiveBundle(raw, b); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRun(&domain.Run{ID: "run-1", JobID: job1.ID, Status: domain.RunCompleted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := r.DeleteJob(job1.ID); err != nil {
		t.Fatalf("DeleteJob(job1): %v", err)
	}
	if _, err := db.GetSyncJob(job1.ID); err == nil {
		t.Fatal("job1 row must be gone")
	}
	if runs, _ := db.ListRuns(job1.ID, 10); len(runs) != 0 {
		t.Fatalf("job1 runs = %d, want 0", len(runs))
	}
	if _, err := db.GetManifest(job1.ID); err == nil {
		t.Fatal("job1 manifest must be gone")
	}
	if _, err := os.Stat(filepath.Join(r.configDir, "bundles", job1.ID+".json")); !os.IsNotExist(err) {
		t.Fatal("job1 bundle file must be gone")
	}
	// Shared mounts survive: job2 still references both.
	if _, ok := a.Mount(srcID); !ok {
		t.Fatal("src mount must survive (job2 still uses it)")
	}
	if _, ok := a.Mount(dstID); !ok {
		t.Fatal("dst mount must survive (job2 still uses it)")
	}
	// Job2 is untouched: row, manifest and file all present.
	if _, err := db.GetSyncJob(job2.ID); err != nil {
		t.Fatalf("job2 row must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.configDir, "bundles", job2.ID+".json")); err != nil {
		t.Fatalf("job2 bundle file must survive: %v", err)
	}
	// Deleting job2 now drops both mounts (refcount hits 0).
	if err := r.DeleteJob(job2.ID); err != nil {
		t.Fatalf("DeleteJob(job2): %v", err)
	}
	if _, ok := a.Mount(srcID); ok {
		t.Fatal("src mount must be gone once nothing references it")
	}
	if _, ok := a.Mount(dstID); ok {
		t.Fatal("dst mount must be gone once nothing references it")
	}
}

func TestDeleteJobIdempotentAndNoResurrect(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	a := r.app
	// Deleting a job that was never there succeeds.
	if err := r.DeleteJob("job-0123456789abcdef"); err != nil {
		t.Fatalf("DeleteJob(missing) must succeed: %v", err)
	}
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	if err := r.DeleteJob(job.ID); err != nil {
		t.Fatal(err)
	}
	// markJobRun must not resurrect a deleted job (the v0.24.0
	// fix: SaveSyncJob is an upsert, so a blind write-back would
	// bring the row back).
	r.markJobRun(*job, true)
	if _, err := db.GetSyncJob(job.ID); err == nil {
		t.Fatal("markJobRun resurrected a deleted job")
	}
	// Deleting twice is still fine.
	if err := r.DeleteJob(job.ID); err != nil {
		t.Fatalf("second DeleteJob must succeed: %v", err)
	}
}

func TestReconcileBundlesWarnsOnly(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	a := r.app
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	var logs []string
	r.SetLogger(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	// Manifest claims a file that is not there.
	if err := db.SaveManifest(&cache.PackageManifest{
		JobID: job.ID, BundleFile: filepath.Join(r.configDir, "bundles", job.ID+".json"),
		ExportedAt: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
		BundleSHA256: "deadbeef", MountIDs: []string{srcID},
	}); err != nil {
		t.Fatal(err)
	}
	r.ReconcileBundles()
	found := false
	for _, l := range logs {
		if strings.Contains(l, "包文件缺失") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reconcile logs = %v, want a missing-file warning", logs)
	}
	// A present file with a wrong SHA warns but the job keeps running.
	logs = nil
	if err := os.MkdirAll(filepath.Join(r.configDir, "bundles"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.configDir, "bundles", job.ID+".json"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.ReconcileBundles()
	found = false
	for _, l := range logs {
		if strings.Contains(l, "SHA-256 不匹配") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reconcile logs = %v, want a SHA-mismatch warning", logs)
	}
	if _, err := db.GetSyncJob(job.ID); err != nil {
		t.Fatal("reconcile must never delete the job row")
	}
}

func TestRetryPendingCleanups(t *testing.T) {
	r, db, _, _ := newBundleRunner(t)
	p := filepath.Join(t.TempDir(), "stale.json")
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.SavePendingCleanup("job-x", p, "test"); err != nil {
		t.Fatal(err)
	}
	r.RetryPendingCleanups()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("pending cleanup file must be deleted on retry")
	}
	items, err := db.ListPendingCleanups()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("pending cleanups = %d, want 0 after retry", len(items))
	}
}
