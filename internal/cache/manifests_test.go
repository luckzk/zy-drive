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
