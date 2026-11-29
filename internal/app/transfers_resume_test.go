// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// fakeResumableProvider is a fakeBaseProvider that also implements
// storage.ResumableUploader: ResumeState reports resumeDone bytes
// already confirmed, UploadResumable "uploads" without touching
// any network and counts its calls. It never reads the source —
// the wiring under test is the resume snapshot, not the bytes.
type fakeResumableProvider struct {
	fakeBaseProvider
	resumeDone  int64
	resumeErr   error
	uploadCalls int
}

func (f *fakeResumableProvider) ResumeState(context.Context, string, int64) (int64, error) {
	return f.resumeDone, f.resumeErr
}

func (f *fakeResumableProvider) UploadResumable(_ context.Context, ref string, _ storage.SeekableSource, size int64) (domain.Node, error) {
	f.uploadCalls++
	return domain.Node{Ref: ref, Name: ref, Size: size}, nil
}

// seedResumeSession stores one upload session row for
// (mountID, ref, size). id is the LOCAL session key, remoteID the
// server-side handle — deliberately different strings, so a test
// can prove the Transfer record carries the local key, never the
// server handle. doneParts of the session's parts are marked done.
func seedResumeSession(t *testing.T, a *App, mountID, ref string, size, partSize int64, doneParts int, id, remoteID, provider, status string) *upload.Session {
	t.Helper()
	s, err := upload.NewSession(id, ref, size, partSize)
	if err != nil {
		t.Fatalf("upload.NewSession: %v", err)
	}
	for n := 1; n <= doneParts; n++ {
		s.MarkDone(n, "")
	}
	s.RemoteID = remoteID
	s.Provider = provider
	s.Status = status
	if err := a.DB.SaveSession(mountID, s); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	return s
}

// runResumableUpload enqueues one 12 MB upload to the fake
// resumable mount and runs it synchronously through
// ExecuteTransfer (the same code the worker calls). It returns
// the queue's view of the transfer afterwards.
func runResumableUpload(t *testing.T, a *App, p *fakeResumableProvider, localPath string) *domain.Transfer {
	t.Helper()
	addTestMount(t, a, "m-drime", "测试 Drime", domain.ProviderDrime, p)
	tr := &domain.Transfer{
		Kind:     domain.TransferUpload,
		SrcMount: domain.LocalMountID, SrcRef: localPath,
		DstMount: "m-drime", DstRef: "big.bin", Size: 12_000_000,
	}
	if err := a.Queue.Enqueue(tr); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := a.ExecuteTransfer(context.Background(), tr, func(done, speedBps int64) {}); err != nil {
		t.Fatalf("ExecuteTransfer: %v", err)
	}
	if p.uploadCalls != 1 {
		t.Fatalf("UploadResumable calls = %d, want 1", p.uploadCalls)
	}
	got, ok := a.Queue.Get(tr.ID)
	if !ok {
		t.Fatalf("Get(%q): not found after upload", tr.ID)
	}
	return got
}

func writeBigTestFile(t *testing.T, size int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertResumeFields(t *testing.T, got *domain.Transfer, sessionID string, doneParts, totalParts int, partSize, resumedBytes int64, resumed bool) {
	t.Helper()
	if got.SessionID != sessionID || got.DoneParts != doneParts || got.TotalParts != totalParts ||
		got.PartSize != partSize || got.ResumedBytes != resumedBytes || got.Resumed != resumed {
		t.Fatalf("resume fields = sessionId=%q doneParts=%d totalParts=%d partSize=%d resumedBytes=%d resumed=%v, want sessionId=%q doneParts=%d totalParts=%d partSize=%d resumedBytes=%d resumed=%v",
			got.SessionID, got.DoneParts, got.TotalParts, got.PartSize, got.ResumedBytes, got.Resumed,
			sessionID, doneParts, totalParts, partSize, resumedBytes, resumed)
	}
}

// TestExecuteUploadRecordsResumeSnapshot: a resumable upload with
// a persisted session records the start-of-attempt snapshot on
// the transfer — local session key (never the server handle),
// part size, part counts, confirmed bytes — and, on success,
// completes DoneParts to TotalParts. The values are also in
// SQLite, not just queue memory.
func TestExecuteUploadRecordsResumeSnapshot(t *testing.T) {
	a := newTestApp(t)
	localPath := writeBigTestFile(t, 12_000_000)
	s := seedResumeSession(t, a, "m-drime", "big.bin", 12_000_000, 5_000_000, 2,
		"drime-9f86d081884c7d659a2feaa0c55ad015", "srv-upload-7f3a9c", "drime", upload.SessionActive)
	p := &fakeResumableProvider{resumeDone: 10_000_000}

	got := runResumableUpload(t, a, p, localPath)

	// DoneParts is TotalParts after success (step 3 completion);
	// the snapshot itself had 2 done of 3.
	assertResumeFields(t, got, s.ID, 3, 3, 5_000_000, 10_000_000, true)
	// The recorded SessionID is the LOCAL key, never the
	// server-side handle — even though both were on the session.
	if got.SessionID == s.RemoteID {
		t.Fatalf("SessionID %q must never be the server handle %q", got.SessionID, s.RemoteID)
	}
	// Persisted: the same values read back from SQLite.
	stored, err := a.DB.LoadTransfers(domain.TransferQueued)
	if err != nil {
		t.Fatalf("LoadTransfers: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("LoadTransfers = %d rows, want 1", len(stored))
	}
	assertResumeFields(t, stored[0], s.ID, 3, 3, 5_000_000, 10_000_000, true)
}

// TestExecuteUploadNoSessionLeavesResumeFieldsZero: a fresh upload
// (no session row, ResumeState 0) uploads normally and leaves
// every resume field at zero/false.
func TestExecuteUploadNoSessionLeavesResumeFieldsZero(t *testing.T) {
	a := newTestApp(t)
	localPath := writeBigTestFile(t, 12_000_000)
	p := &fakeResumableProvider{resumeDone: 0}

	got := runResumableUpload(t, a, p, localPath)
	assertResumeFields(t, got, "", 0, 0, 0, 0, false)
}

// TestExecuteUploadResumeDoneWithoutSessionLeavesFieldsZero: the
// server reports confirmed bytes but there is no local session
// row to attribute parts to — the fill is skipped wholesale
// (fields stay zero/false) and the upload still proceeds.
func TestExecuteUploadResumeDoneWithoutSessionLeavesFieldsZero(t *testing.T) {
	a := newTestApp(t)
	localPath := writeBigTestFile(t, 12_000_000)
	p := &fakeResumableProvider{resumeDone: 5_000_000}

	got := runResumableUpload(t, a, p, localPath)
	assertResumeFields(t, got, "", 0, 0, 0, 0, false)
}

// TestExecuteUploadNonResumableSessionLeavesFieldsZero: a session
// row that cannot resume — expired status, or owned by another
// driver — is ignored (fields stay zero/false) and the upload
// still proceeds normally.
func TestExecuteUploadNonResumableSessionLeavesFieldsZero(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		status   string
	}{
		{"expired session", "drime", upload.SessionExpired},
		{"other driver's session", "s3", upload.SessionActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t)
			localPath := writeBigTestFile(t, 12_000_000)
			seedResumeSession(t, a, "m-drime", "big.bin", 12_000_000, 5_000_000, 2,
				"drime-9f86d081884c7d659a2feaa0c55ad015", "srv-upload-7f3a9c", tc.provider, tc.status)
			p := &fakeResumableProvider{resumeDone: 10_000_000}

			got := runResumableUpload(t, a, p, localPath)
			assertResumeFields(t, got, "", 0, 0, 0, 0, false)
		})
	}
}
