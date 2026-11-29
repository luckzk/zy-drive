// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestTransferResumeFieldsRoundTrip covers the v0.23.0 resume
// bookkeeping columns (migrations v40–v44): a transfer saved
// with doneParts / totalParts / partSize / resumedBytes / resumed
// must come back with all five from LoadTransfers, and a
// re-save must overwrite them (the ON CONFLICT path), not leave
// stale values behind.
func TestTransferResumeFieldsRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	tr := &domain.Transfer{
		ID: "tr-resume-1", Kind: domain.TransferUpload,
		SrcMount: domain.LocalMountID, SrcRef: "/tmp/big.bin",
		DstMount: "mnt-drime", DstRef: "big.bin",
		Size: 12_000_000, Done: 5_000_000, Status: domain.TransferFailed,
		Retries: 1, SessionID: "drime-abc",
		DoneParts: 1, TotalParts: 3, PartSize: 5_000_000,
		ResumedBytes: 5_000_000, Resumed: true,
	}
	if err := db.SaveTransfer(tr); err != nil {
		t.Fatalf("SaveTransfer: %v", err)
	}
	got, err := db.LoadTransfers(domain.TransferFailed)
	if err != nil {
		t.Fatalf("LoadTransfers: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d transfers, want 1", len(got))
	}
	g := got[0]
	if g.DoneParts != 1 || g.TotalParts != 3 || g.PartSize != 5_000_000 ||
		g.ResumedBytes != 5_000_000 || !g.Resumed || g.SessionID != "drime-abc" {
		t.Fatalf("resume fields = %+v, want doneParts=1 totalParts=3 partSize=5000000 resumedBytes=5000000 resumed=true sessionId=drime-abc", g)
	}

	// Re-save with a fresh attempt (no resume): the new values
	// must overwrite, not linger.
	tr.DoneParts, tr.TotalParts, tr.PartSize = 0, 0, 0
	tr.ResumedBytes, tr.Resumed = 0, false
	if err := db.SaveTransfer(tr); err != nil {
		t.Fatalf("SaveTransfer (2nd): %v", err)
	}
	got, err = db.LoadTransfers(domain.TransferFailed)
	if err != nil {
		t.Fatalf("LoadTransfers (2nd): %v", err)
	}
	g = got[0]
	if g.DoneParts != 0 || g.TotalParts != 0 || g.PartSize != 0 ||
		g.ResumedBytes != 0 || g.Resumed {
		t.Fatalf("resume fields after re-save = %+v, want all zero/false", g)
	}
}
