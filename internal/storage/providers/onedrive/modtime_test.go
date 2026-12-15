// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// v0.72.56: upload preserves the source mtime via
// fileSystemInfo.lastModifiedDateTime — the createUploadSession
// item on the session paths, a PATCH after the simple PUT
// (which has no metadata slot) — and node() reads it back in
// preference to the server lastModifiedDateTime (the mock
// reports 2026-01-02 for the latter, so a preserved 2020 time
// can only have come from fileSystemInfo).

var (
	srcModTime     = time.Date(2020, 3, 4, 5, 6, 7, 123456789, time.UTC)
	srcModTimeWire = "2020-03-04T05:06:07Z" // UTC, second precision
)

func modTimeCtx() context.Context {
	return storage.WithUploadModTime(context.Background(), srcModTime)
}

func TestUploadPreservesModTime(t *testing.T) {
	p, m := newTestProvider(t, nil)
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("Caps must claim SupportsPreserveModTime")
	}
	ctx := modTimeCtx()

	// Small file: simple PUT, then a PATCH stamps fileSystemInfo.
	node, err := p.Upload(ctx, "small.txt", bytes.NewReader([]byte("hi")), 2)
	if err != nil {
		t.Fatalf("Upload small: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("small node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(m.patchModTimes) != 1 || m.patchModTimes[0] != srcModTimeWire {
		t.Fatalf("patchModTimes=%v, want [%s]", m.patchModTimes, srcModTimeWire)
	}
	// Stat reads the preserved time back, not the server time.
	st, err := p.Stat(context.Background(), "small.txt")
	if err != nil {
		t.Fatalf("Stat small: %v", err)
	}
	if got := st.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("Stat ModTime=%s, want preserved %s", got, srcModTimeWire)
	}

	// Large file: the createUploadSession item carries
	// fileSystemInfo, so no PATCH is needed afterwards.
	large := make([]byte, (5<<20)+123)
	node, err = p.Upload(ctx, "big.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload session: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("session node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(m.sessionItemModTimes) != 1 || m.sessionItemModTimes[0] != srcModTimeWire {
		t.Fatalf("sessionItemModTimes=%v, want [%s]", m.sessionItemModTimes, srcModTimeWire)
	}
	if len(m.patchModTimes) != 1 {
		t.Fatalf("patchModTimes=%v, want still 1 (session item already stamped)", m.patchModTimes)
	}

	// No mtime in ctx: nothing is stamped, exactly as before.
	node, err = p.Upload(context.Background(), "plain.txt", bytes.NewReader([]byte("hi")), 2)
	if err != nil {
		t.Fatalf("Upload plain: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != "2026-01-02T03:04:05Z" {
		t.Fatalf("plain node ModTime=%s, want server time 2026-01-02T03:04:05Z", got)
	}
	if len(m.patchModTimes) != 1 {
		t.Fatalf("patchModTimes=%v, want still 1 (no mtime, no PATCH)", m.patchModTimes)
	}
}

func TestUploadResumablePreservesModTime(t *testing.T) {
	mock := newMockGraph()
	p, _, _ := newResumableProvider(t, mock)
	size := int64(chunkSize + 100)
	content := bigContent(size)
	node, err := p.UploadResumable(modTimeCtx(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(mock.sessionItemModTimes) != 1 || mock.sessionItemModTimes[0] != srcModTimeWire {
		t.Fatalf("sessionItemModTimes=%v, want [%s]", mock.sessionItemModTimes, srcModTimeWire)
	}
	if len(mock.patchModTimes) != 0 {
		t.Fatalf("patchModTimes=%v, want none (session item already stamped)", mock.patchModTimes)
	}
}

// A session created without the mtime (an earlier attempt, or
// one persisted before v0.72.56) completes with the server
// time; the finishing attempt must PATCH the source time on.
func TestUploadResumableStampsResumedSession(t *testing.T) {
	mock := newMockGraph()
	p, _, _ := newResumableProvider(t, mock)
	size := int64(2*chunkSize + 100)
	content := bigContent(size)

	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(context.Background(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	mock.failChunkPUTsAfter = 0
	node, err := p.UploadResumable(modTimeCtx(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(mock.sessionItemModTimes) != 1 || mock.sessionItemModTimes[0] != "" {
		t.Fatalf("sessionItemModTimes=%v, want [\"\"] (session created without mtime)", mock.sessionItemModTimes)
	}
	if len(mock.patchModTimes) != 1 || mock.patchModTimes[0] != srcModTimeWire {
		t.Fatalf("patchModTimes=%v, want [%s] (resumed session stamped at finish)", mock.patchModTimes, srcModTimeWire)
	}
}
