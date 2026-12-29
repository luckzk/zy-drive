// SPDX-License-Identifier: MPL-2.0
package cache

// Mount audit items 4-6 (2026-12-29): calibration clock
// decoupling, stale-generation guard, poison-folder parking.

import (
	"path/filepath"
	"testing"
	"time"
)

func openAuditDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SQL.Close() })
	return db
}

// Item 4: a small round completing must not stamp the
// completion/calibration clocks; a full round must; a
// zero-work round (the old restart-invented fake) must not.
func TestPrefetchCalibrationClockDecoupled(t *testing.T) {
	db := openAuditDB(t)

	// Bookkeeping writes never open a round.
	if err := db.FPPrefetchSetMode("dom-1", "incremental"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchSetPause("dom-1", "battery", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := db.FPPrefetchStateGet("dom-1"); st == nil || st.Active || st.Round != 0 {
		t.Fatalf("bookkeeping invented a round: %+v", st)
	}
	_ = db.FPPrefetchSetPause("dom-1", "", time.Time{})

	// Small round with real work: completes, stamps nothing.
	if _, err := db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchJobDone("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchCompleteRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	st, _ := db.FPPrefetchStateGet("dom-1")
	if st.Active || !st.LastCompletedAt.IsZero() || !st.LastCalibratedAt.IsZero() {
		t.Fatalf("small round stamped clocks: %+v", st)
	}

	// Full round with work: stamps both clocks.
	if _, err := db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchMarkCalibrating("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchJobDone("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchCompleteRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	st, _ = db.FPPrefetchStateGet("dom-1")
	if st.LastCompletedAt.IsZero() || st.LastCalibratedAt.IsZero() {
		t.Fatalf("full round did not stamp clocks: %+v", st)
	}
	calibrated := st.LastCalibratedAt

	// Another small round must not move the calibration clock.
	if _, err := db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	_ = db.FPPrefetchJobDone("dom-1")
	if err := db.FPPrefetchCompleteRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if st, _ = db.FPPrefetchStateGet("dom-1"); !st.LastCalibratedAt.Equal(calibrated) {
		t.Fatalf("small round reset calibration clock: %v -> %v", calibrated, st.LastCalibratedAt)
	}

	// Zero-work full round (fake restart round): no stamp.
	if _, err := db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchMarkFullRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchCompleteRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if st, _ = db.FPPrefetchStateGet("dom-1"); !st.LastCalibratedAt.Equal(calibrated) {
		t.Fatalf("zero-work round stamped calibration clock: %+v", st)
	}
}

// Item 5 (DB half): a stale mark landing during a List
// advances stale_gen; storing the older snapshot against
// the captured generation keeps stale set.
func TestFPDirCacheStaleGeneration(t *testing.T) {
	db := openAuditDB(t)
	if err := db.FPDirCachePut(&FPDirCache{DomainID: "dom-1", ParentID: "", ItemCount: 1}); err != nil {
		t.Fatal(err)
	}
	row, _ := db.FPDirCacheGet("dom-1", "")
	gen := row.StaleGen
	// Change arrives while the refresh lists.
	if err := db.FPDirCacheMarkStale("dom-1", ""); err != nil {
		t.Fatal(err)
	}
	kept, err := db.FPDirCachePutGen(&FPDirCache{
		DomainID: "dom-1", ParentID: "", ItemCount: 1}, gen)
	if err != nil || !kept {
		t.Fatalf("PutGen kept=%v err=%v, want stale preserved", kept, err)
	}
	if row, _ = db.FPDirCacheGet("dom-1", ""); row == nil || !row.Stale {
		t.Fatalf("older snapshot cleared stale: %+v", row)
	}
	// A refresh against the current generation clears it.
	kept, err = db.FPDirCachePutGen(&FPDirCache{
		DomainID: "dom-1", ParentID: "", ItemCount: 2}, row.StaleGen)
	if err != nil || kept {
		t.Fatalf("PutGen current gen kept=%v err=%v", kept, err)
	}
	if row, _ = db.FPDirCacheGet("dom-1", ""); row == nil || row.Stale || row.ItemCount != 2 {
		t.Fatalf("fresh snapshot not stored clean: %+v", row)
	}
}

// Item 6 (DB half): parked folders are excluded from the
// pending split (round can complete) and countable.
func TestPrefetchParkedExcludedFromPending(t *testing.T) {
	db := openAuditDB(t)
	if err := db.UpsertFPItem(&FPItem{DomainID: "dom-1", ItemID: "poison",
		Name: "poison", IsDir: true, Ref: "poison"}); err != nil {
		t.Fatal(err)
	}
	if err := db.FPDirCachePut(&FPDirCache{DomainID: "dom-1", ParentID: "", ItemCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.FPPrefetchJobPut(&FPPrefetchJob{DomainID: "dom-1",
		ParentID: "poison", Kind: "frontier", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	split, err := db.FPDirCachePendingSplit("dom-1", time.Now().Add(-time.Hour))
	if err != nil || split.Uncached != 1 {
		t.Fatalf("split before parking = %+v err=%v", split, err)
	}
	for i := 0; i < PrefetchParkFailures; i++ {
		if _, err := db.FPPrefetchJobFail("dom-1", "poison"); err != nil {
			t.Fatal(err)
		}
	}
	split, err = db.FPDirCachePendingSplit("dom-1", time.Now().Add(-time.Hour))
	if err != nil || split.Uncached != 0 {
		t.Fatalf("parked folder still blocks completion: %+v err=%v", split, err)
	}
	if n, err := db.FPPrefetchParkedCount("dom-1"); err != nil || n != 1 {
		t.Fatalf("parked count = %d err=%v", n, err)
	}
	parked, err := db.FPPrefetchParkedJobs("dom-1")
	if err != nil || parked["poison"] == nil || parked["poison"].FailedAt.IsZero() {
		t.Fatalf("parked jobs = %+v err=%v", parked, err)
	}
}
