// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
	"github.com/luckzk/zy-drive/internal/storage/providers/s3"
	"github.com/luckzk/zy-drive/internal/transfer"
	"golang.org/x/crypto/pbkdf2"
)

// newImportRunner builds a Runner whose registry also knows S3
// (bundles carry S3 mounts — the local provider is refused at
// import by design), over two local mounts for the jobs' other
// side. S3 providers are only ever *built* here, never called:
// the fake endpoint never answers.
func newImportRunner(t *testing.T) (*Runner, *cache.DB, string, string) {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := storage.Default()
	func() {
		defer func() { _ = recover() }()
		reg.Register(domain.ProviderLocal, local.New)
	}()
	func() {
		defer func() { _ = recover() }()
		reg.Register(domain.ProviderS3, s3.New)
	}()
	a := app.New(db, reg, transfer.NewQueue(db))
	secrets, err := auth.NewSecretsStore("import-test-password", []byte("import-salt-16by"))
	if err != nil {
		t.Fatal(err)
	}
	a.SetSecrets(secrets)
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	ctx := context.Background()
	if _, err := a.AddMountWithCredentials(ctx, app.AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddMountWithCredentials(ctx, app.AddMountInput{
		DisplayName: "目标", Provider: domain.ProviderLocal, LocalPath: dstDir,
	}); err != nil {
		t.Fatal(err)
	}
	r := New(a, db, scheduler.New())
	r.SetConfigDir(t.TempDir())
	// One-click pushes seal the archive under the local archive
	// key (v0.34.0): point it at a fresh temp key file, so
	// ImportBundlePlain tests exercise the real path. The CLI
	// path never reads the key, so this is harmless there.
	t.Setenv(bundleKeyEnvVar, writeBundleArchiveKey(t))
	return r, db, srcDir, dstDir
}

// plainTaskBundle builds the plaintext task bundle importBundle
// encrypts: one job between two fresh S3 mounts (fake endpoint,
// dummy credentials — import only builds the providers, never
// calls them).
func plainTaskBundle(t *testing.T, jobID, jobName string, runOn domain.RunOn) *agentapi.Bundle {
	t.Helper()
	return &agentapi.Bundle{
		AgentName:  "测试服务器",
		Scope:      "task",
		TaskID:     jobID,
		ExportedAt: time.Now().UTC(),
		Mounts: []agentapi.BundleMount{
			{Mount: domain.Mount{ID: "mnt-s3-a", DisplayName: "源桶", Provider: domain.ProviderS3},
				Config:      map[string]string{"endpoint": "http://127.0.0.1:9", "region": "us-east-1", "bucket": "bkt-a"},
				Credentials: agentapi.BundleCredentials{AccessKey: "ak-a", SecretKey: "sk-a"}},
			{Mount: domain.Mount{ID: "mnt-s3-b", DisplayName: "目标桶", Provider: domain.ProviderS3},
				Config:      map[string]string{"endpoint": "http://127.0.0.1:9", "region": "us-east-1", "bucket": "bkt-b"},
				Credentials: agentapi.BundleCredentials{AccessKey: "ak-b", SecretKey: "sk-b"}},
		},
		Jobs: []domain.SyncJob{{
			ID: jobID, Name: jobName, SrcMount: "mnt-s3-a", DstMount: "mnt-s3-b",
			Direction: domain.DirectionCopy, RunOn: runOn, AgentID: "ag-1",
			Schedule: "daily 02:00", Enabled: true,
		}},
	}
}

// importBundle builds an encrypted task bundle for one job between
// two fresh S3 mounts (fake endpoint, dummy credentials — import
// only builds the providers, never calls them).
func importBundle(t *testing.T, jobID, jobName string, runOn domain.RunOn) []byte {
	t.Helper()
	b := plainTaskBundle(t, jobID, jobName, runOn)
	data, err := agentapi.EncryptBundle(b, "correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// encryptBundleWithExportedAt encrypts a bundle but stamps a
// chosen ExportedAt into it (EncryptBundle always stamps "now",
// so the envelope is built by hand here — same shape, version 2).
func encryptBundleWithExportedAt(t *testing.T, b *agentapi.Bundle, passphrase string, exportedAt time.Time) []byte {
	t.Helper()
	b.Version = 2
	b.ExportedAt = exportedAt
	plain, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		t.Fatal(err)
	}
	key := pbkdf2.Key([]byte(passphrase), salt, 100_000, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatal(err)
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	env := struct {
		Version int    `json:"version"`
		Salt    string `json:"salt"`
		Nonce   string `json:"nonce"`
		Data    string `json:"data"`
	}{Version: 2,
		Salt:  base64.StdEncoding.EncodeToString(salt),
		Nonce: base64.StdEncoding.EncodeToString(nonce),
		Data:  base64.StdEncoding.EncodeToString(ct)}
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestImportBundleRollbackOnArchiveFailure(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	// Sabotage the archive step: bundles/ is a regular file, so
	// archiveBundle's MkdirAll fails — after the library import
	// already wrote the job + mounts (#6).
	bundlesPath := filepath.Join(r.configDir, "bundles")
	if err := os.WriteFile(bundlesPath, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := importBundle(t, "job-import-1", "导入测试", domain.RunOnAgent)
	if _, err := r.ImportBundle(data, "correct-horse-battery"); err == nil {
		t.Fatal("ImportBundle with a broken bundles dir must fail")
	}
	// No ghost job: the import failed, so nothing it wrote may stay.
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 0 {
		t.Fatalf("jobs after failed import = %d, want 0 (ghost job)", len(jobs))
	}
	if mounts, _ := db.ListMounts(); len(mounts) != 2 {
		t.Fatalf("mounts after failed import = %d, want 2 (only the pre-existing local mounts)", len(mounts))
	}
	if _, ok := r.app.Mount("mnt-s3-a"); ok {
		t.Fatal("S3 mount handle must be gone after rollback")
	}
	if _, err := db.GetManifest("job-import-1"); err == nil {
		t.Fatal("manifest must be gone after rollback")
	}
	// And a healthy re-import works after the sabotage is removed.
	if err := os.Remove(bundlesPath); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundle(data, "correct-horse-battery"); err != nil {
		t.Fatalf("re-import after fixing the dir: %v", err)
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 1 {
		t.Fatalf("jobs after re-import = %d, want 1", len(jobs))
	}
}

func TestImportBundleRejectsOlderPackage(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	newer := importBundle(t, "job-import-1", "新版任务", domain.RunOnAgent)
	if _, err := r.ImportBundle(newer, "correct-horse-battery"); err != nil {
		t.Fatalf("import newer: %v", err)
	}
	// An older export of the same task (same ID, older
	// ExportedAt, different name) must be refused, and the newer
	// task + credentials must survive untouched (#8).
	b, err := agentapi.DecryptBundle(newer, "correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	b.Jobs[0].Name = "旧版任务"
	older := encryptBundleWithExportedAt(t, b, "correct-horse-battery", time.Now().UTC().Add(-time.Hour))
	if _, err := r.ImportBundle(older, "correct-horse-battery"); err == nil {
		t.Fatal("importing an older package must fail")
	} else if !strings.Contains(err.Error(), "太旧") {
		t.Fatalf("older-package error = %v, want it to say the package is too old", err)
	}
	job, err := db.GetSyncJob("job-import-1")
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != "新版任务" {
		t.Fatalf("job name = %q, want the newer import kept", job.Name)
	}
}

func TestImportBundleRejectsLocalJob(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	// Whole-Agent scope, so ValidateTaskBundle does not apply —
	// the rejection must come from the import itself (B6d).
	b := &agentapi.Bundle{
		AgentName: "测试服务器",
		Scope:     "agent",
		Mounts: []agentapi.BundleMount{
			{Mount: domain.Mount{ID: "mnt-s3-a", DisplayName: "源桶", Provider: domain.ProviderS3},
				Config:      map[string]string{"endpoint": "http://127.0.0.1:9", "region": "us-east-1", "bucket": "bkt-a"},
				Credentials: agentapi.BundleCredentials{AccessKey: "ak-a", SecretKey: "sk-a"}},
		},
		Jobs: []domain.SyncJob{{
			ID: "job-local-1", Name: "本机任务", SrcMount: "mnt-s3-a", DstMount: "mnt-s3-a",
			Direction: domain.DirectionCopy, RunOn: domain.RunOnLocal,
			Schedule: "daily 02:00", Enabled: true,
		}},
	}
	data, err := agentapi.EncryptBundle(b, "correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundle(data, "correct-horse-battery"); err == nil {
		t.Fatal("importing a RunOn=local job must fail")
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 0 {
		t.Fatalf("jobs after refused import = %d, want 0", len(jobs))
	}
}

func TestDeleteJobWaitsForRunningJob(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	job := saveAgentJob(t, r.app, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	// Fake a running instance: the flag, not a real run.
	r.mu.Lock()
	r.running[job.ID] = true
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		r.mu.Lock()
		delete(r.running, job.ID)
		r.mu.Unlock()
		close(done)
	}()
	start := time.Now()
	if err := r.DeleteJob(job.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("DeleteJob returned after %v, want it to wait for the running instance", elapsed)
	}
	<-done
	if _, err := db.GetSyncJob(job.ID); err == nil {
		t.Fatal("job row must be gone after DeleteJob")
	}
}

func TestDeleteJobTimeoutKeepsMounts(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	job := saveAgentJob(t, r.app, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	oldTimeout := deleteWaitTimeout
	deleteWaitTimeout = 300 * time.Millisecond
	defer func() { deleteWaitTimeout = oldTimeout }()
	r.mu.Lock()
	r.running[job.ID] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, job.ID)
		r.mu.Unlock()
	}()
	if err := r.DeleteJob(job.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if _, err := db.GetSyncJob(job.ID); err == nil {
		t.Fatal("job row must be gone even when the wait times out")
	}
	// The run is still (apparently) in flight: its mounts must
	// not have been pulled out from under it (#9).
	if _, ok := r.app.Mount(srcID); !ok {
		t.Fatal("src mount must survive a timed-out delete wait")
	}
	if _, ok := r.app.Mount(dstID); !ok {
		t.Fatal("dst mount must survive a timed-out delete wait")
	}
}

func TestMarkJobRunDeleteRaceNoResurrect(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	job := saveAgentJob(t, r.app, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	// Hammer markJobRun from another goroutine while DeleteJob
	// runs: the old check-then-upsert could land its write after
	// the DELETE and resurrect the row (B5).
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			r.markJobRun(*job, true)
		}
	}()
	if err := r.DeleteJob(job.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	wg.Wait()
	r.markJobRun(*job, true)
	if _, err := db.GetSyncJob(job.ID); err == nil {
		t.Fatal("markJobRun resurrected a deleted job under concurrency")
	}
	// A restart re-registration must not bring it back either.
	if err := r.RegisterJobs(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetSyncJob(job.ID); err == nil {
		t.Fatal("deleted job came back after RegisterJobs")
	}
}

func TestDeleteJobMismatchManifestFileQueued(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	job := saveAgentJob(t, r.app, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	// Manifest points at a directory that cannot be removed
	// (non-empty): the old code only logged the mismatch and
	// left the file forever. The file must now be queued in
	// pending_cleanups (B8) and the delete must still succeed.
	stuckDir := filepath.Join(t.TempDir(), "stuck")
	if err := os.MkdirAll(stuckDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuckDir, "keep.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveManifest(&cache.PackageManifest{
		JobID: job.ID, BundleFile: stuckDir,
		ExportedAt: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
		BundleSHA256: "deadbeef", MountIDs: []string{srcID}, Scope: "task",
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.DeleteJob(job.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if _, err := db.GetSyncJob(job.ID); err == nil {
		t.Fatal("job row must be gone")
	}
	items, err := db.ListPendingCleanups()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Path != stuckDir {
		t.Fatalf("pending cleanups = %+v, want the stuck dir queued", items)
	}
}

func TestRetryPendingCleanupsBackoffAndExpiry(t *testing.T) {
	r, db, _, _ := newBundleRunner(t)
	// An undeletable file: a non-empty directory.
	stuckDir := filepath.Join(t.TempDir(), "stuck")
	if err := os.MkdirAll(stuckDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuckDir, "keep.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.SavePendingCleanup("job-x", stuckDir, "delete failed"); err != nil {
		t.Fatal(err)
	}
	// First retry fails: attempts 1, next retry pushed out.
	r.RetryPendingCleanups()
	items, _ := db.ListPendingCleanups()
	if len(items) != 1 || items[0].Attempts != 1 {
		t.Fatalf("after 1st retry: %+v, want attempts 1", items)
	}
	if items[0].NextRetryAt.IsZero() || time.Until(items[0].NextRetryAt) < 30*time.Minute {
		t.Fatalf("after 1st retry: nextRetry = %v, want ~1h out", items[0].NextRetryAt)
	}
	// Second retry is skipped: the backoff has not elapsed (B9).
	r.RetryPendingCleanups()
	items, _ = db.ListPendingCleanups()
	if len(items) != 1 || items[0].Attempts != 1 {
		t.Fatalf("after 2nd retry: %+v, want still attempts 1 (backoff)", items)
	}
	// Past its retention: dropped and logged, not retried forever.
	if _, err := db.SQL.Exec(`UPDATE pending_cleanups SET expires_at = ?,
		next_retry_at = '' WHERE job_id = 'job-x'`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	r.RetryPendingCleanups()
	items, _ = db.ListPendingCleanups()
	if len(items) != 0 {
		t.Fatalf("expired row must be dropped, got %+v", items)
	}
	if _, err := os.Stat(stuckDir); err != nil {
		t.Fatalf("expired cleanup must not delete the file itself: %v", err)
	}
}

func TestListMountsFlagsOrphans(t *testing.T) {
	r, _, srcID, dstID := newBundleRunner(t)
	a := r.app
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	// A mount with no job: orphan, credentials kept by design.
	if _, err := a.AddMountWithCredentials(context.Background(), app.AddMountInput{
		DisplayName: "没人用的盘", Provider: domain.ProviderLocal, LocalPath: t.TempDir(),
	}); err != nil {
		t.Fatal(err)
	}
	mounts, err := r.ListMounts()
	if err != nil {
		t.Fatal(err)
	}
	foundOrphan := false
	for _, m := range mounts {
		switch m.ID {
		case srcID, dstID:
			if m.Orphan {
				t.Fatalf("mount %s is used by a job, must not be flagged orphan", m.ID)
			}
			if len(m.UsedBy) != 1 || m.UsedBy[0] != job.ID {
				t.Fatalf("mount %s usedBy = %v, want [%s]", m.ID, m.UsedBy, job.ID)
			}
		default:
			if m.Orphan {
				foundOrphan = true
			}
		}
	}
	if !foundOrphan {
		t.Fatalf("mounts = %+v, want the jobless mount flagged orphan", mounts)
	}
}
func TestReconcileBundlesFindsOrphanFile(t *testing.T) {
	r, _, _, _ := newBundleRunner(t)
	var logs []string
	r.SetLogger(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	// A bundle file with no manifest row and no job: the old
	// manifest-only walk could never see it (B8).
	dir := filepath.Join(r.configDir, "bundles")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job-orphan.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.ReconcileBundles()
	found := false
	for _, l := range logs {
		if strings.Contains(l, "孤儿") && strings.Contains(l, "job-orphan.json") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reconcile logs = %v, want the orphan file flagged", logs)
	}
}
