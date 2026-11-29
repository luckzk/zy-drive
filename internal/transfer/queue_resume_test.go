// SPDX-License-Identifier: MPL-2.0
package transfer

import (
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// TestRecordResumePersistsFields covers the v0.23.0 RecordResume
// method: the six resume fields land on the in-memory item AND in
// the SQLite store (unlike RecordProgress, which is memory-only),
// so the transfer dock shows them and they survive a restart.
func TestRecordResumePersistsFields(t *testing.T) {
	q := NewQueue(testQueueDB(t))
	tr := &domain.Transfer{
		Kind:     domain.TransferUpload,
		SrcMount: domain.LocalMountID, SrcRef: "/tmp/big.bin",
		DstMount: "mnt-drime", DstRef: "big.bin", Size: 12_000_000,
	}
	if err := q.Enqueue(tr); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	q.RecordResume(tr.ID, "drime-abc123", 2, 3, 5_000_000, 10_000_000, true)

	got, ok := q.Get(tr.ID)
	if !ok {
		t.Fatalf("Get(%q): not found", tr.ID)
	}
	if got.SessionID != "drime-abc123" || got.DoneParts != 2 || got.TotalParts != 3 ||
		got.PartSize != 5_000_000 || got.ResumedBytes != 10_000_000 || !got.Resumed {
		t.Fatalf("memory resume fields = %+v, want sessionId=drime-abc123 doneParts=2 totalParts=3 partSize=5000000 resumedBytes=10000000 resumed=true", got)
	}

	// The same values must be readable back from SQLite, not
	// just from the queue's memory.
	db := q.store.(*cache.DB)
	stored, err := db.LoadTransfers(domain.TransferQueued)
	if err != nil {
		t.Fatalf("LoadTransfers: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("LoadTransfers = %d rows, want 1", len(stored))
	}
	g := stored[0]
	if g.SessionID != "drime-abc123" || g.DoneParts != 2 || g.TotalParts != 3 ||
		g.PartSize != 5_000_000 || g.ResumedBytes != 10_000_000 || !g.Resumed {
		t.Fatalf("stored resume fields = %+v, want sessionId=drime-abc123 doneParts=2 totalParts=3 partSize=5000000 resumedBytes=10000000 resumed=true", g)
	}
}

// TestRecordResumeSurvivesReopen covers the restart case: after
// RecordResume, closing the DB and opening it again (a new Queue
// over the same file, as a process restart would) still yields
// all six fields.
func TestRecordResumeSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resume.db")
	db, err := cache.Open(path)
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	q := NewQueue(db)
	tr := &domain.Transfer{
		Kind:     domain.TransferUpload,
		SrcMount: domain.LocalMountID, SrcRef: "/tmp/big.bin",
		DstMount: "mnt-drime", DstRef: "big.bin", Size: 12_000_000,
	}
	if err := q.Enqueue(tr); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	q.RecordResume(tr.ID, "drime-abc123", 1, 3, 5_000_000, 5_000_000, true)
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	db2, err := cache.Open(path)
	if err != nil {
		t.Fatalf("cache.Open (reopen): %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	stored, err := db2.LoadTransfers(domain.TransferQueued)
	if err != nil {
		t.Fatalf("LoadTransfers after reopen: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("LoadTransfers after reopen = %d rows, want 1", len(stored))
	}
	g := stored[0]
	if g.SessionID != "drime-abc123" || g.DoneParts != 1 || g.TotalParts != 3 ||
		g.PartSize != 5_000_000 || g.ResumedBytes != 5_000_000 || !g.Resumed {
		t.Fatalf("resume fields after reopen = %+v, want sessionId=drime-abc123 doneParts=1 totalParts=3 partSize=5000000 resumedBytes=5000000 resumed=true", g)
	}
}

// TestRecordResumeUnknownID is a no-op, never a panic: the queue
// mirrors RecordProgress here.
func TestRecordResumeUnknownID(t *testing.T) {
	q := NewQueue(testQueueDB(t))
	q.RecordResume("no-such-id", "drime-abc123", 1, 3, 5_000_000, 5_000_000, true)
}
