// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func TestManifestsAndPendingCleanups(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := &PackageManifest{
		JobID: "job-1", BundleFile: "/var/lib/zy-drive-agent/bundles/job-1.json",
		ExportedAt: time.Now().UTC().Add(-time.Hour), ReceivedAt: time.Now().UTC(),
		BundleSHA256: "abc123", MountIDs: []string{"mnt-a", "mnt-b"},
	}
	if err := db.SaveManifest(m); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}
	got, err := db.GetManifest("job-1")
	if err != nil {
		t.Fatalf("GetManifest: %v", err)
	}
	if got.BundleSHA256 != "abc123" || len(got.MountIDs) != 2 {
		t.Fatalf("manifest = %+v, want sha + 2 mounts", got)
	}
	all, err := db.ListManifests()
	if err != nil || len(all) != 1 {
		t.Fatalf("ListManifests = %d, %v, want 1", len(all), err)
	}
	if err := db.DeleteManifest("job-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetManifest("job-1"); err == nil {
		t.Fatal("deleted manifest must be gone")
	}
	if err := db.SavePendingCleanup("job-1", "/tmp/stale.json", "delete failed"); err != nil {
		t.Fatalf("SavePendingCleanup: %v", err)
	}
	items, err := db.ListPendingCleanups()
	if err != nil || len(items) != 1 || items[0].Path != "/tmp/stale.json" {
		t.Fatalf("pending = %+v, %v, want 1 row", items, err)
	}
	if err := db.DeletePendingCleanup("job-1", "/tmp/stale.json"); err != nil {
		t.Fatal(err)
	}
	items, _ = db.ListPendingCleanups()
	if len(items) != 0 {
		t.Fatalf("pending = %d, want 0", len(items))
	}
}

func TestCountMountRefs(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	jobs := []*domain.SyncJob{
		{ID: "job-1", Name: "a", SrcMount: "mnt-a", DstMount: "mnt-b", Direction: domain.DirectionCopy},
		{ID: "job-2", Name: "b", SrcMount: "mnt-a", DstMount: "mnt-c", Direction: domain.DirectionCopy},
	}
	for _, j := range jobs {
		if err := db.SaveSyncJob(j); err != nil {
			t.Fatal(err)
		}
	}
	// mnt-a is shared by job-2, so excluding job-1 it still counts 1.
	if n, _ := db.CountMountRefs("mnt-a", "job-1"); n != 1 {
		t.Fatalf("refs(mnt-a, except job-1) = %d, want 1", n)
	}
	// mnt-b is only used by job-1: excluding it, zero.
	if n, _ := db.CountMountRefs("mnt-b", "job-1"); n != 0 {
		t.Fatalf("refs(mnt-b, except job-1) = %d, want 0", n)
	}
	// Excluding job-2 instead, mnt-a still counts 1 (job-1 uses it).
	if n, _ := db.CountMountRefs("mnt-a", "job-2"); n != 1 {
		t.Fatalf("refs(mnt-a, except job-2) = %d, want 1", n)
	}
}

func TestSaveManifestIfNewerRefusesOlderBundle(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	newer := &PackageManifest{
		JobID: "job-1", BundleFile: "/b/job-1.json",
		ExportedAt: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
		BundleSHA256: "new-sha", MountIDs: []string{"mnt-a"}, Scope: "task",
	}
	if ok, err := db.SaveManifestIfNewer(newer); err != nil || !ok {
		t.Fatalf("SaveManifestIfNewer(newer) = %v, %v, want written", ok, err)
	}
	older := &PackageManifest{
		JobID: "job-1", BundleFile: "/b/job-1-old.json",
		ExportedAt: time.Now().UTC().Add(-time.Hour), ReceivedAt: time.Now().UTC(),
		BundleSHA256: "old-sha", MountIDs: []string{"mnt-a"}, Scope: "agent",
	}
	if ok, err := db.SaveManifestIfNewer(older); err != nil || ok {
		t.Fatalf("SaveManifestIfNewer(older) = %v, %v, want refused", ok, err)
	}
	got, err := db.GetManifest("job-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.BundleSHA256 != "new-sha" || got.Scope != "task" {
		t.Fatalf("manifest = %+v, want the newer row kept (sha new-sha, scope task)", got)
	}
	// Same timestamp is not older: a re-push at the same second writes.
	same := &PackageManifest{
		JobID: "job-1", BundleFile: "/b/job-1.json",
		ExportedAt: newer.ExportedAt, ReceivedAt: time.Now().UTC(),
		BundleSHA256: "same-sha", MountIDs: []string{"mnt-a"}, Scope: "task",
	}
	if ok, err := db.SaveManifestIfNewer(same); err != nil || !ok {
		t.Fatalf("SaveManifestIfNewer(same time) = %v, %v, want written", ok, err)
	}
}

func TestPendingCleanupBackoffAndExpiry(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SavePendingCleanup("job-1", "/tmp/stale.json", "delete failed"); err != nil {
		t.Fatal(err)
	}
	items, err := db.ListPendingCleanups()
	if err != nil || len(items) != 1 {
		t.Fatalf("pending = %+v, %v, want 1", items, err)
	}
	c := items[0]
	if c.Attempts != 0 || !c.NextRetryAt.IsZero() {
		t.Fatalf("fresh row = attempts %d nextRetry %v, want 0/zero", c.Attempts, c.NextRetryAt)
	}
	if c.ExpiresAt.Sub(c.CreatedAt) != PendingCleanupMaxAge {
		t.Fatalf("expires %v, want created + %v", c.ExpiresAt, PendingCleanupMaxAge)
	}
	// A re-save only refreshes the reason: attempts, timing and
	// expiry are preserved, so a failing file cannot reset its
	// own backoff by being re-queued.
	if _, err := db.BumpPendingCleanup("job-1", "/tmp/stale.json", 0); err != nil {
		t.Fatal(err)
	}
	if err := db.SavePendingCleanup("job-1", "/tmp/stale.json", "failed again"); err != nil {
		t.Fatal(err)
	}
	items, _ = db.ListPendingCleanups()
	if items[0].Attempts != 1 || items[0].Reason != "failed again" {
		t.Fatalf("re-saved row = %+v, want attempts 1 + new reason", items[0])
	}
	if items[0].NextRetryAt.IsZero() {
		t.Fatal("re-save must preserve the next-retry time")
	}
	// Backoff: 1h, 2h, 4h, … capped at 24h.
	if got := PendingCleanupBackoff(1); got != time.Hour {
		t.Fatalf("backoff(1) = %v, want 1h", got)
	}
	if got := PendingCleanupBackoff(3); got != 4*time.Hour {
		t.Fatalf("backoff(3) = %v, want 4h", got)
	}
	if got := PendingCleanupBackoff(99); got != PendingCleanupMaxBackoff {
		t.Fatalf("backoff(99) = %v, want %v", got, PendingCleanupMaxBackoff)
	}
}
