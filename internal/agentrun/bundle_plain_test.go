// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestImportBundlePlainSuccess: the one-click push path — a
// plaintext bundle (no passphrase, no envelope) installs the
// job + mounts, archives the received JSON sealed under the
// local archive key (0600), and re-registers the job with the
// scheduler.
func TestImportBundlePlainSuccess(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	b := plainTaskBundle(t, "job-plain-1", "明文推送", domain.RunOnAgent)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.ImportBundlePlain(b, raw)
	if err != nil {
		t.Fatalf("ImportBundlePlain: %v", err)
	}
	if got == nil || len(got.Jobs) != 1 || got.Jobs[0].ID != "job-plain-1" {
		t.Fatalf("returned bundle = %+v, want job-plain-1", got)
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 1 || jobs[0].ID != "job-plain-1" {
		t.Fatalf("jobs in DB = %v, want [job-plain-1]", jobs)
	}
	if mounts, _ := db.ListMounts(); len(mounts) != 4 {
		t.Fatalf("mounts in DB = %d, want 4 (2 pre-existing local + 2 S3)", len(mounts))
	}
	if _, ok := r.app.Mount("mnt-s3-a"); !ok {
		t.Fatal("S3 mount handle must exist after a plain import")
	}
	// The archive holds the received bundle sealed under the
	// local archive key (v0.34.0) — ciphertext on disk, never
	// the plaintext credentials.
	arch := filepath.Join(r.configDir, "bundles", "job-plain-1.json")
	data, err := os.ReadFile(arch)
	if err != nil {
		t.Fatalf("archive file missing: %v", err)
	}
	if strings.Contains(string(data), "sk-a") {
		t.Fatal("archive file must not hold plaintext credentials")
	}
	if classifyArchive(data) != archiveLocal {
		t.Fatalf("archive file is not a locally sealed envelope: %q", data)
	}
	plain, err := decryptBundleArchive(data, readBundleArchiveKey(t))
	if err != nil {
		t.Fatalf("archive file does not decrypt under the local key: %v", err)
	}
	if string(plain) != string(raw) {
		t.Fatal("decrypted archive is not the received bundle")
	}
	if st, err := os.Stat(arch); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("archive perm = %v, want 0600", st.Mode())
	}
	m, err := db.GetManifest("job-plain-1")
	if err != nil || m.Scope != "task" {
		t.Fatalf("manifest = %+v, %v, want scope task", m, err)
	}
	// The manifest SHA is over the stored (ciphertext) bytes.
	sum := sha256.Sum256(data)
	if m.BundleSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("manifest sha = %s, want sha of the stored bytes", m.BundleSHA256)
	}
	// Re-pushing the same bundle (same ExportedAt) is accepted
	// and re-registers without duplicating the job.
	if _, err := r.ImportBundlePlain(plainTaskBundle(t, "job-plain-1", "明文推送", domain.RunOnAgent), raw); err != nil {
		t.Fatalf("re-push same bundle: %v", err)
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 1 {
		t.Fatalf("jobs after re-push = %d, want 1", len(jobs))
	}
}

// TestImportBundlePlainRejectsOlderPackage: same #8 guard as the
// encrypted path — an older export of the same task is refused
// and the newer task + credentials survive untouched.
func TestImportBundlePlainRejectsOlderPackage(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	newer := plainTaskBundle(t, "job-plain-1", "新版任务", domain.RunOnAgent)
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundlePlain(newer, raw); err != nil {
		t.Fatalf("import newer plain: %v", err)
	}
	older := plainTaskBundle(t, "job-plain-1", "旧版任务", domain.RunOnAgent)
	older.ExportedAt = time.Now().UTC().Add(-time.Hour)
	olderRaw, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundlePlain(older, olderRaw); err == nil {
		t.Fatal("importing an older plain package must fail")
	} else if !strings.Contains(err.Error(), "太旧") {
		t.Fatalf("older-package error = %v, want it to say the package is too old", err)
	}
	job, err := db.GetSyncJob("job-plain-1")
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != "新版任务" {
		t.Fatalf("job name = %q, want the newer import kept", job.Name)
	}
	// No ghost archive either: the refused import must not have
	// overwritten the newer archived bytes (decrypt-compare —
	// each seal uses a fresh nonce, so the stored bytes differ
	// per push).
	data, err := os.ReadFile(filepath.Join(r.configDir, "bundles", "job-plain-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := decryptBundleArchive(data, readBundleArchiveKey(t))
	if err != nil {
		t.Fatalf("archive does not decrypt: %v", err)
	}
	if string(plain) != string(raw) {
		t.Fatal("archive file was overwritten by the refused older import")
	}
}

// TestImportBundlePlainRejectsLocalJob: a RunOn=local job is
// refused on the plain path too (ValidateTaskBundle + install).
func TestImportBundlePlainRejectsLocalJob(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	b := plainTaskBundle(t, "job-plain-local", "本机任务", domain.RunOnLocal)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundlePlain(b, raw); err == nil {
		t.Fatal("importing a RunOn=local job must fail")
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 0 {
		t.Fatalf("jobs after refused import = %d, want 0", len(jobs))
	}
}
