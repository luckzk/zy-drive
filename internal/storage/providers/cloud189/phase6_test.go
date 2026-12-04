// SPDX-License-Identifier: MPL-2.0
package cloud189

// Phase 6 small fixes (v0.66.0): the three mock-covered code
// changes — >2 GB pre-flight refusal, ListSorted's three server
// orders, and the getFileInfo.action spike verdict (Stat never
// calls it). The live-account probes for the same items live in
// probe_test.go (env-gated, Mac-only) and
// docs/189-phase6-probe-manual.md.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// --- small fix 1: >2 GB pre-flight refusal ---

func TestCloud189UploadTooLargeDeclared(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	_, err := p.Upload(ctx, "huge.bin", strings.NewReader("x"), maxFileSize+1)
	if err == nil {
		t.Fatal("upload over 2 GiB must fail")
	}
	if !errors.Is(err, errFileTooLarge) {
		t.Fatalf("oversized upload must wrap errFileTooLarge, got %v", err)
	}
	if !strings.Contains(err.Error(), "超过 2 GB") || !strings.Contains(err.Error(), "单文件上限为 2 GB") {
		t.Fatalf("oversized upload must say so in human words, got %v", err)
	}
	// Pre-flight means pre-network: no upload session was ever
	// created and no part was ever PUT.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.uploadSeq != 0 {
		t.Fatalf("oversized upload must not reach initMultiUpload (uploadSeq = %d)", mock.uploadSeq)
	}
	if mock.putPartCalls != 0 {
		t.Fatalf("oversized upload must PUT 0 parts, got %d", mock.putPartCalls)
	}
}

// bigReaderAt claims a huge length without materialising it: its
// ReadAt is never reached, because the post-spool size gate fires
// first. It proves the unknown-size path is checked against the
// REAL byte count, not only the declared size.
type bigReaderAt struct{ size int64 }

func (b bigReaderAt) Read(p []byte) (int, error) { return 0, io.EOF }
func (b bigReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return 0, io.EOF
}
func (b bigReaderAt) Seek(off int64, whence int) (int64, error) { return 0, nil }
func (b bigReaderAt) Len() int                                  { return int(b.size) }

func TestCloud189UploadTooLargeUnknownSize(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	_, err := p.Upload(ctx, "huge.bin", bigReaderAt{size: maxFileSize + 1}, -1)
	if err == nil {
		t.Fatal("upload whose real size is over 2 GiB must fail")
	}
	if !errors.Is(err, errFileTooLarge) {
		t.Fatalf("oversized stream must wrap errFileTooLarge, got %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.uploadSeq != 0 {
		t.Fatalf("oversized stream must not reach initMultiUpload (uploadSeq = %d)", mock.uploadSeq)
	}
}

// The cap is "over 2 GiB", not "at or over": a file declared at
// exactly 2 GiB passes the gate (it then fails on the size
// mismatch between the declared 2 GiB and the 5 bytes actually
// streamed — which is the point: the failure is the mismatch,
// not the cap).
func TestCloud189UploadExactly2GiBPassesGate(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	_, err := p.Upload(ctx, "edge.bin", struct{ io.Reader }{strings.NewReader("12345")}, maxFileSize)
	if err == nil {
		t.Fatal("mismatched stream must still fail (on the mismatch)")
	}
	if errors.Is(err, errFileTooLarge) {
		t.Fatalf("exactly 2 GiB must pass the size gate, got %v", err)
	}
	if !strings.Contains(err.Error(), "与声明") {
		t.Fatalf("exactly-2 GiB failure must be the size mismatch, got %v", err)
	}
}

// The resumable path bypasses Upload for multi-part files, so it
// needs its own gate — before any session is created.
func TestCloud189UploadResumableTooLarge(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	ctx := context.Background()

	_, err := p.UploadResumable(ctx, "huge.bin", bytes.NewReader([]byte("x")), maxFileSize+1)
	if err == nil {
		t.Fatal("resumable upload over 2 GiB must fail")
	}
	if !errors.Is(err, errFileTooLarge) {
		t.Fatalf("oversized resumable upload must wrap errFileTooLarge, got %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.uploadSeq != 0 {
		t.Fatalf("oversized resumable upload must not reach initMultiUpload (uploadSeq = %d)", mock.uploadSeq)
	}
}

// --- small fix 2: ListSorted's three server orders ---

// seedSortFS is a folder whose filename / size / time orders all
// differ, so each order is distinguishable in the result.
func seedSortFS(m *mock189) {
	m.fs["-11"] = append(m.fs["-11"], mock189Entry{id: "5001", name: "sort", isDir: true, lastOpTime: "2026-01-01 00:00:00", createDate: "2026-01-01 00:00:00"})
	m.fs["5001"] = []mock189Entry{
		{id: "5002", name: "zebra.txt", size: 10, md5: "aabbcc", lastOpTime: "2026-01-01 00:00:00", createDate: "2026-01-01 00:00:00", content: "0123456789"},
		{id: "5003", name: "apple.txt", size: 30, md5: "aabbcc", lastOpTime: "2026-03-01 00:00:00", createDate: "2026-03-01 00:00:00", content: "012345678901234567890123456789"},
		{id: "5004", name: "mango.txt", size: 20, md5: "aabbcc", lastOpTime: "2026-02-01 00:00:00", createDate: "2026-02-01 00:00:00", content: "01234567890123456789"},
	}
}

func TestCloud189ListSortedThreeOrders(t *testing.T) {
	mock := newMock189(t)
	mock.listSorts = true // the mock applies the requested sort
	seed189FS(mock)
	seedSortFS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	cases := []struct {
		order ListOrder
		want  []string // file order (the folder holds files only)
	}{
		{ListOrder{By: OrderByName}, []string{"apple.txt", "mango.txt", "zebra.txt"}},
		{ListOrder{By: OrderByName, Descending: true}, []string{"zebra.txt", "mango.txt", "apple.txt"}},
		{ListOrder{By: OrderBySize}, []string{"zebra.txt", "mango.txt", "apple.txt"}},
		{ListOrder{By: OrderBySize, Descending: true}, []string{"apple.txt", "mango.txt", "zebra.txt"}},
		{ListOrder{By: OrderByModTime}, []string{"zebra.txt", "mango.txt", "apple.txt"}},
		{ListOrder{By: OrderByModTime, Descending: true}, []string{"apple.txt", "mango.txt", "zebra.txt"}},
	}
	for _, c := range cases {
		nodes, err := p.ListSorted(ctx, "sort", c.order)
		if err != nil {
			t.Fatalf("ListSorted %+v: %v", c.order, err)
		}
		if len(nodes) != 3 {
			t.Fatalf("ListSorted %+v: got %d nodes, want 3", c.order, len(nodes))
		}
		for i, want := range c.want {
			if nodes[i].Name != want {
				t.Fatalf("ListSorted %+v: nodes[%d].Name = %q, want %q", c.order, i, nodes[i].Name, want)
			}
		}
		// The wire values are what the server sees: orderBy +
		// descending on the folder's own listing (the last
		// listFiles call — the resolve walk lists the root
		// first, in the default order).
		mock.mu.Lock()
		lastOrder := mock.seenListOrder[len(mock.seenListOrder)-1]
		lastDesc := mock.seenListDescending[len(mock.seenListDescending)-1]
		mock.mu.Unlock()
		if lastOrder != c.order.By {
			t.Fatalf("ListSorted %+v: wire orderBy = %q, want %q", c.order, lastOrder, c.order.By)
		}
		wantDesc := "false"
		if c.order.Descending {
			wantDesc = "true"
		}
		if lastDesc != wantDesc {
			t.Fatalf("ListSorted %+v: wire descending = %q, want %q", c.order, lastDesc, wantDesc)
		}
	}
}

// An unknown By falls back to filename on the wire, matching the
// reference's default — never an invalid value the server might
// reject.
func TestCloud189ListSortedUnknownOrderFallsBack(t *testing.T) {
	mock := newMock189(t)
	mock.listSorts = true
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if _, err := p.ListSorted(ctx, "", ListOrder{By: "bogus"}); err != nil {
		t.Fatalf("ListSorted bogus: %v", err)
	}
	mock.mu.Lock()
	lastOrder := mock.seenListOrder[len(mock.seenListOrder)-1]
	mock.mu.Unlock()
	if lastOrder != OrderByName {
		t.Fatalf("unknown order must fall back to filename on the wire, got %q", lastOrder)
	}
}

// The plain List keeps the old wire shape: filename ascending.
func TestCloud189ListDefaultOrderUnchanged(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if _, err := p.List(ctx, ""); err != nil {
		t.Fatalf("List: %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenListOrder) == 0 || mock.seenListOrder[0] != OrderByName {
		t.Fatalf("List must send orderBy=filename, got %v", mock.seenListOrder)
	}
	if len(mock.seenListDescending) == 0 || mock.seenListDescending[0] != "false" {
		t.Fatalf("List must send descending=false, got %v", mock.seenListDescending)
	}
}

// --- small fix 3: getFileInfo.action spike verdict ---
//
// The old web-protocol endpoint GET
// https://cloud.189.cn/api/portal/getFileInfo.action?fileId=
// exists (OpenList drivers/189 Link uses it), but it answers
// only {res_code, res_message, downloadUrl} — no name, size,
// md5 or modtime — and it lives on cloud.189.cn under web
// cookies, a different session from the PC client's signed API
// calls. It cannot fill a Stat node, and the driver already has
// a download-URL source (getFileDownloadUrl.action). Verdict:
// NOT wired. This test pins that: Stat (and List) complete
// without a single call to it.
func TestCloud189StatDoesNotUseGetFileInfo(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if _, err := p.List(ctx, ""); err != nil {
		t.Fatalf("List: %v", err)
	}
	if _, err := p.Stat(ctx, "readme.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := p.Stat(ctx, "photos/img.jpg"); err != nil {
		t.Fatalf("Stat nested: %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.getFileInfoCalls != 0 {
		t.Fatalf("Stat/List must never call getFileInfo.action, got %d calls", mock.getFileInfoCalls)
	}
}
