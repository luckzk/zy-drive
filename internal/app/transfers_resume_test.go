// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// fakeResumableProvider is a fakeBaseProvider that also implements
// storage.ResumableUploader: ResumeState reports resumeDone bytes
// already confirmed, UploadResumable "uploads" without touching
// any network and counts its calls. It never reads the source —
// the wiring under test is the resume snapshot, not the bytes.
// caps, when hasCaps, overrides the embedded Caps(): the
// snapshot's part-size check reads the mount's Caps, so a test
// that pins that check sets a real MinPartSize here.
type fakeResumableProvider struct {
	fakeBaseProvider
	resumeDone  int64
	resumeErr   error
	uploadCalls int
	caps        domain.Caps
	hasCaps     bool
}

func (f *fakeResumableProvider) Caps() domain.Caps {
	if f.hasCaps {
		return f.caps
	}
	return f.fakeBaseProvider.Caps()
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

// TestResumableReaderStatForwardsMtime: the queue path wraps the
// local file in a resumableReader before handing it to the
// driver, and the driver's resume fingerprint reads the mtime
// through Stat — so the wrapper must forward Stat to the file
// instead of hiding it (the #2 root cause: the fingerprint's
// mtime was always the zero time on the queue path).
func TestResumableReaderStatForwardsMtime(t *testing.T) {
	localPath := writeBigTestFile(t, 12_000_000)
	f, err := os.Open(localPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	rr := newResumableReader(f, func(done, speedBps int64) {}, nil, 0)
	got, err := rr.Stat()
	if err != nil {
		t.Fatalf("resumableReader.Stat: %v", err)
	}
	if !got.ModTime().Equal(want.ModTime()) {
		t.Fatalf("Stat ModTime = %v, want %v (the real file mtime, not zero)", got.ModTime(), want.ModTime())
	}
	if got.ModTime().IsZero() {
		t.Fatal("Stat ModTime is the zero time: the fingerprint would be blind to edits")
	}
	// A source that cannot Stat reports an error instead of a
	// fake zero time.
	rr2 := newResumableReader(bytes.NewReader(make([]byte, 100)), func(done, speedBps int64) {}, nil, 0)
	if _, err := rr2.Stat(); err == nil {
		t.Fatal("Stat on a non-Stat source must fail, not pretend the mtime is zero")
	}
}

// TestRecordResumeSnapshotClearsStaleFields (R5): when the
// persisted session cannot resume — expired, no server handle,
// or a part size that is not the destination driver's — the
// snapshot is skipped AND the transfer's stale resume fields
// from a previous attempt are cleared, so the dock never keeps
// showing Resumed=true / old part counts for an attempt that
// has no usable session. A usable session still records.
func TestRecordResumeSnapshotClearsStaleFields(t *testing.T) {
	cases := []struct {
		name       string
		seed       func(t *testing.T, a *App)
		wantOK     bool
		wantFields bool // false = all resume fields zeroed
	}{
		{
			name: "expired session",
			seed: func(t *testing.T, a *App) {
				s := seedResumeSession(t, a, "m-drime", "big.bin", 12_000_000, 5_000_000, 2,
					"drime-9f86d081884c7d659a2feaa0c55ad015", "srv-upload-7f3a9c", "drime", upload.SessionActive)
				past := time.Now().Add(-time.Hour)
				s.ExpiresAt = &past
				if err := a.DB.SaveSession("m-drime", s); err != nil {
					t.Fatalf("SaveSession: %v", err)
				}
			},
		},
		{
			name: "no server handle",
			seed: func(t *testing.T, a *App) {
				seedResumeSession(t, a, "m-drime", "big.bin", 12_000_000, 5_000_000, 2,
					"drime-9f86d081884c7d659a2feaa0c55ad015", "", "drime", upload.SessionActive)
			},
		},
		{
			name: "part size is not the driver's",
			seed: func(t *testing.T, a *App) {
				seedResumeSession(t, a, "m-drime", "big.bin", 12_000_000, 1_000_000, 2,
					"drime-9f86d081884c7d659a2feaa0c55ad015", "srv-upload-7f3a9c", "drime", upload.SessionActive)
			},
		},
		{
			name: "usable session records",
			seed: func(t *testing.T, a *App) {
				seedResumeSession(t, a, "m-drime", "big.bin", 12_000_000, 5_000_000, 2,
					"drime-9f86d081884c7d659a2feaa0c55ad015", "srv-upload-7f3a9c", "drime", upload.SessionActive)
			},
			wantOK:     true,
			wantFields: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t)
			p := &fakeResumableProvider{
				resumeDone: 10_000_000,
				caps:       domain.Caps{MinPartSize: 5_000_000},
				hasCaps:    true,
			}
			addTestMount(t, a, "m-drime", "测试 Drime", domain.ProviderDrime, p)
			tc.seed(t, a)
			tr := &domain.Transfer{
				Kind:     domain.TransferUpload,
				SrcMount: domain.LocalMountID, SrcRef: writeBigTestFile(t, 12_000_000),
				DstMount: "m-drime", DstRef: "big.bin", Size: 12_000_000,
			}
			if err := a.Queue.Enqueue(tr); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			// A previous attempt left a snapshot on this row.
			a.Queue.RecordResume(tr.ID, "drime-9f86d081884c7d659a2feaa0c55ad015", 2, 3, 5_000_000, 10_000_000, true)
			_, ok := a.recordResumeSnapshot(tr, 10_000_000)
			if ok != tc.wantOK {
				t.Fatalf("recordResumeSnapshot ok = %v, want %v", ok, tc.wantOK)
			}
			got, found := a.Queue.Get(tr.ID)
			if !found {
				t.Fatalf("Get(%q): not found", tr.ID)
			}
			if tc.wantFields {
				assertResumeFields(t, got, "drime-9f86d081884c7d659a2feaa0c55ad015", 2, 3, 5_000_000, 10_000_000, true)
			} else {
				assertResumeFields(t, got, "", 0, 0, 0, 0, false)
			}
		})
	}
}
