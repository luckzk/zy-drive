// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// writeBundleArchiveKey writes a fresh random 32-byte archive
// key (base64, one line, 0600) and returns its path.
func writeBundleArchiveKey(t *testing.T) string {
	t.Helper()
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "zy-drive-agent.key")
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// readBundleArchiveKey loads the key in force (the env override
// set by newImportRunner), for test-side decrypt checks.
func readBundleArchiveKey(t *testing.T) []byte {
	t.Helper()
	key, err := loadBundleArchiveKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// TestImportBundlePlainArchiveRoundTrip: the push path seals the
// received bundle under the local archive key — the file on
// disk is a sealed envelope (no plaintext credentials), it
// decrypts back to exactly the received bytes, the manifest SHA
// is over the stored (ciphertext) bytes, and each push seals
// with a fresh nonce.
func TestImportBundlePlainArchiveRoundTrip(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	b := plainTaskBundle(t, "job-plain-1", "明文推送", domain.RunOnAgent)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundlePlain(b, raw); err != nil {
		t.Fatalf("ImportBundlePlain: %v", err)
	}
	arch := filepath.Join(r.configDir, "bundles", "job-plain-1.json")
	first, err := os.ReadFile(arch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(first), "sk-a") {
		t.Fatal("archive file must not hold plaintext credentials")
	}
	if classifyArchive(first) != archiveLocal {
		t.Fatalf("archive file is not a locally sealed envelope: %q", first)
	}
	plain, err := decryptBundleArchive(first, readBundleArchiveKey(t))
	if err != nil {
		t.Fatalf("archive does not decrypt under the local key: %v", err)
	}
	if string(plain) != string(raw) {
		t.Fatal("decrypted archive is not the received bundle")
	}
	m, err := db.GetManifest("job-plain-1")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(first)
	if m.BundleSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("manifest sha = %s, want sha of the stored bytes", m.BundleSHA256)
	}
	// A second push seals with a fresh nonce: different stored
	// bytes, same decrypted content.
	b2 := plainTaskBundle(t, "job-plain-1", "明文推送", domain.RunOnAgent)
	raw2, err := json.Marshal(b2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundlePlain(b2, raw2); err != nil {
		t.Fatalf("re-push: %v", err)
	}
	second, err := os.ReadFile(arch)
	if err != nil {
		t.Fatal(err)
	}
	if string(second) == string(first) {
		t.Fatal("re-pushed archive must differ (fresh nonce per seal)")
	}
	plain2, err := decryptBundleArchive(second, readBundleArchiveKey(t))
	if err != nil {
		t.Fatalf("re-pushed archive does not decrypt: %v", err)
	}
	if string(plain2) != string(raw2) {
		t.Fatal("decrypted re-pushed archive is not the received bundle")
	}
}

// TestReconcileBundlesWrongKeyLogsJob: startup reconcile over a
// locally sealed archive decrypts it in memory to verify the
// seal. With the right key it stays silent; with the wrong key
// it logs an error naming the job — and never touches the job row.
func TestReconcileBundlesWrongKeyLogsJob(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	b := plainTaskBundle(t, "job-plain-1", "明文推送", domain.RunOnAgent)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportBundlePlain(b, raw); err != nil {
		t.Fatalf("ImportBundlePlain: %v", err)
	}
	var logs []string
	r.SetLogger(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	// Right key: silent.
	r.ReconcileBundles()
	for _, l := range logs {
		if strings.Contains(l, "解不开") {
			t.Fatalf("reconcile logs = %v, want silence with the right key", logs)
		}
	}
	// Wrong key: the job is named in the error.
	logs = nil
	t.Setenv(bundleKeyEnvVar, writeBundleArchiveKey(t))
	r.ReconcileBundles()
	found := false
	for _, l := range logs {
		if strings.Contains(l, "job-plain-1") && strings.Contains(l, "解不开") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reconcile logs = %v, want the job named in a decrypt failure", logs)
	}
	if _, err := db.GetSyncJob("job-plain-1"); err != nil {
		t.Fatal("reconcile must never delete the job row")
	}
}

// TestImportBundlePlainMissingKeyFailsClean: without a usable
// archive key the push fails before touching the database —
// no half-imported job, no archive file, and never a plaintext
// fallback on disk.
func TestImportBundlePlainMissingKeyFailsClean(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	b := plainTaskBundle(t, "job-plain-1", "明文推送", domain.RunOnAgent)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"missing file": filepath.Join(t.TempDir(), "no-such.key"),
	}
	badKey := filepath.Join(t.TempDir(), "bad.key")
	if err := os.WriteFile(badKey, []byte("not-base64!!!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases["bad base64"] = badKey
	shortKey := filepath.Join(t.TempDir(), "short.key")
	if err := os.WriteFile(shortKey, []byte(base64.StdEncoding.EncodeToString(make([]byte, 16))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases["short key"] = shortKey
	for name, keyPath := range cases {
		t.Setenv(bundleKeyEnvVar, keyPath)
		if _, err := r.ImportBundlePlain(b, raw); err == nil {
			t.Fatalf("%s: ImportBundlePlain must fail", name)
		} else if !strings.Contains(err.Error(), "归档密钥") {
			t.Fatalf("%s: error = %v, want it to name the archive key", name, err)
		}
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 0 {
		t.Fatalf("jobs after refused import = %d, want 0", len(jobs))
	}
	if _, err := db.GetManifest("job-plain-1"); err == nil {
		t.Fatal("manifest must not exist after a refused import")
	}
	arch := filepath.Join(r.configDir, "bundles", "job-plain-1.json")
	if _, err := os.Stat(arch); !os.IsNotExist(err) {
		t.Fatal("no archive file may exist after a refused import")
	}
	if entries, err := os.ReadDir(filepath.Join(r.configDir, "bundles")); err == nil && len(entries) != 0 {
		t.Fatalf("bundles dir = %v, want empty after a refused import", entries)
	}
}

// TestImportBundleCLIArchiveUnchanged: the CLI path is untouched
// by the local archive key — it still archives the passphrase
// envelope verbatim, and startup reconcile only does the SHA
// 对照 for it (no decrypt attempt, no key file needed at all).
func TestImportBundleCLIArchiveUnchanged(t *testing.T) {
	r, db, _, _ := newImportRunner(t)
	data := importBundle(t, "job-import-1", "导入测试", domain.RunOnAgent)
	if _, err := r.ImportBundle(data, "correct-horse-battery"); err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	arch := filepath.Join(r.configDir, "bundles", "job-import-1.json")
	got, err := os.ReadFile(arch)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Fatal("CLI import must archive the envelope verbatim")
	}
	if classifyArchive(got) != archiveCLI {
		t.Fatal("CLI archive must classify as a passphrase envelope")
	}
	// Reconcile with no key file at all: still fine, and silent
	// about decryption — the CLI envelope is never decrypted here.
	t.Setenv(bundleKeyEnvVar, filepath.Join(t.TempDir(), "no-such.key"))
	var logs []string
	r.SetLogger(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	r.ReconcileBundles()
	for _, l := range logs {
		if strings.Contains(l, "解不开") || strings.Contains(l, "明文") {
			t.Fatalf("reconcile logs = %v, want no decrypt/plaintext warnings for a CLI envelope", logs)
		}
	}
	if _, err := db.GetSyncJob("job-import-1"); err != nil {
		t.Fatal(err)
	}
}

// TestReconcileBundlesWarnsPlaintextArchive: a plaintext bundle
// file (a pre-encryption leftover, which should not exist any
// more) gets a loud warning naming the job — SHA对照 only, and
// the job keeps running.
func TestReconcileBundlesWarnsPlaintextArchive(t *testing.T) {
	r, db, srcID, dstID := newBundleRunner(t)
	a := r.app
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily 02:00")
	raw := []byte(`{"version":2,"exportedAt":"2026-11-30T00:00:00Z","jobs":[{"id":"` + job.ID + `"}]}`)
	dir := filepath.Join(r.configDir, "bundles")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(dir, job.ID+".json")
	if err := os.WriteFile(arch, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if err := db.SaveManifest(&cache.PackageManifest{
		JobID: job.ID, BundleFile: arch,
		ExportedAt: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
		BundleSHA256: hex.EncodeToString(sum[:]), MountIDs: []string{srcID}, Scope: "task",
	}); err != nil {
		t.Fatal(err)
	}
	var logs []string
	r.SetLogger(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	r.ReconcileBundles()
	found := false
	for _, l := range logs {
		if strings.Contains(l, job.ID) && strings.Contains(l, "明文") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reconcile logs = %v, want a plaintext warning naming the job", logs)
	}
	if _, err := db.GetSyncJob(job.ID); err != nil {
		t.Fatal("reconcile must never delete the job row")
	}
}

// TestClassifyArchiveKinds pins the envelope sniffing
// ReconcileBundles relies on: local seal, CLI envelope,
// plaintext bundle, and unparseable bytes.
func TestClassifyArchiveKinds(t *testing.T) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		t.Fatal(err)
	}
	sealed, err := encryptBundleArchive([]byte(`{"version":2}`), key)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := agentapi.EncryptBundle(&agentapi.Bundle{
		Scope: "task", TaskID: "job-x",
		Jobs: []domain.SyncJob{{ID: "job-x", Name: "x", RunOn: domain.RunOnAgent}},
	}, "correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		data []byte
		want archiveKind
	}{
		{"local seal", sealed, archiveLocal},
		{"CLI envelope", cli, archiveCLI},
		{"plaintext bundle", []byte(`{"version":2,"jobs":[]}`), archivePlaintext},
		{"empty object", []byte(`{}`), archivePlaintext},
		{"unparseable", []byte(`tampered`), archiveUnparseable},
	}
	for _, c := range cases {
		if got := classifyArchive(c.data); got != c.want {
			t.Errorf("%s: classify = %v, want %v", c.name, got, c.want)
		}
	}
	// A wrong key never yields partial plaintext.
	if _, err := decryptBundleArchive(sealed, make([]byte, 32)); err == nil {
		t.Fatal("decrypt with a wrong key must fail")
	}
}
