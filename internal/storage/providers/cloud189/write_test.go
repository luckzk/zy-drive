// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
)

// --- slice-size / hash rules (plan §2.7) ---

func TestCasSliceSize(t *testing.T) {
	const mib = 1 << 20
	cases := []struct {
		size int64
		want int64
	}{
		{0, 10 * mib},
		{10 * mib, 10 * mib},
		{999 * 10 * mib, 10 * mib},
		{999*10*mib + 1, 20 * mib},
		{1999 * 10 * mib, 50 * mib}, // above the 2*999*10MiB line: ceil -> 1, floor 5
		{2 * 999 * 10 * mib, 20 * mib},
		{2*999*10*mib + 1, 50 * mib}, // ceil -> 5, the floor
		{100 << 30, 60 * mib},        // ceil(100GiB/1999/10MiB) = 6
	}
	for _, c := range cases {
		if got := casSliceSize(c.size); got != c.want {
			t.Errorf("casSliceSize(%d) = %d, want %d", c.size, got, c.want)
		}
	}
}

func TestCasPartCount(t *testing.T) {
	const mib = 10 << 20
	cases := []struct {
		size, slice int64
		want        int
	}{
		{0, mib, 1},
		{mib, mib, 1},
		{mib + 1, mib, 2},
		{25 * mib, 10 * mib, 3},
	}
	for _, c := range cases {
		if got := casPartCount(c.size, c.slice); got != c.want {
			t.Errorf("casPartCount(%d, %d) = %d, want %d", c.size, c.slice, got, c.want)
		}
	}
}

func TestSliceMD5Hex(t *testing.T) {
	one := md5.Sum([]byte("hello"))
	if got := sliceMD5Hex([][]byte{one[:]}); got != strings.ToUpper(hex.EncodeToString(one[:])) {
		t.Fatalf("one part sliceMd5 = %s", got)
	}
	p1 := md5.Sum([]byte("part one"))
	p2 := md5.Sum([]byte("part two"))
	joined := strings.ToUpper(hex.EncodeToString(p1[:])) + "\n" + strings.ToUpper(hex.EncodeToString(p2[:]))
	want := md5.Sum([]byte(joined))
	if got := sliceMD5Hex([][]byte{p1[:], p2[:]}); got != strings.ToUpper(hex.EncodeToString(want[:])) {
		t.Fatalf("two parts sliceMd5 = %s, want %s", got, strings.ToUpper(hex.EncodeToString(want[:])))
	}
}

// --- Mkdir ---

func TestCloud189Mkdir(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Mkdir(ctx, "newdir"); err != nil {
		t.Fatalf("Mkdir newdir: %v", err)
	}
	if id, ok := p.cachedID("/newdir"); !ok || id == "" {
		t.Fatalf("Mkdir must cache the new folder id, got %q/%v", id, ok)
	}
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	found := false
	for _, n := range nodes {
		if n.Name == "newdir" && n.IsDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("newdir missing from root listing")
	}
	// Nested mkdir.
	if err := p.Mkdir(ctx, "newdir/sub"); err != nil {
		t.Fatalf("Mkdir newdir/sub: %v", err)
	}
	if _, err := p.Stat(ctx, "newdir/sub"); err != nil {
		t.Fatalf("Stat newdir/sub: %v", err)
	}
	// Duplicate mkdir is idempotent (the server answers an
	// error; the driver re-checks and returns nil).
	if err := p.Mkdir(ctx, "newdir"); err != nil {
		t.Fatalf("duplicate Mkdir must be nil, got %v", err)
	}
	mock.mu.Lock()
	sigErr := mock.signatureError
	mock.mu.Unlock()
	if sigErr != "" {
		t.Fatalf("signed mkdir failed verification: %s", sigErr)
	}
}

func TestCloud189MkdirRootError(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	if err := p.Mkdir(context.Background(), ""); err == nil {
		t.Fatal("Mkdir root must fail")
	}
}

// --- Rename ---

func TestCloud189RenameSameDirFile(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Rename(ctx, "readme.txt", "renamed.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := p.Stat(ctx, "readme.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old name must be gone, Stat err = %v", err)
	}
	n, err := p.Stat(ctx, "renamed.txt")
	if err != nil {
		t.Fatalf("Stat renamed.txt: %v", err)
	}
	if n.StableID != "2001" || n.Size != 11 {
		t.Fatalf("renamed node wrong: %+v", n)
	}
	// The id is stable across a same-dir rename (G10).
	if id, ok := p.cachedID("/renamed.txt"); !ok || id != "2001" {
		t.Fatalf("idMap[/renamed.txt] = %q/%v, want 2001", id, ok)
	}
	if rc, err := p.OpenRead(ctx, "renamed.txt"); err != nil {
		t.Fatalf("OpenRead renamed.txt: %v", err)
	} else {
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		if string(b) != "hello 189\n" {
			t.Fatalf("renamed content = %q", b)
		}
	}
}

func TestCloud189RenameSameDirFolder(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Rename(ctx, "photos", "album"); err != nil {
		t.Fatalf("Rename folder: %v", err)
	}
	n, err := p.Stat(ctx, "album/img.jpg")
	if err != nil {
		t.Fatalf("child must follow the folder rename: %v", err)
	}
	if n.StableID != "2004" {
		t.Fatalf("child id = %q, want 2004", n.StableID)
	}
	if _, err := p.Stat(ctx, "photos/img.jpg"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old folder path must be gone, err = %v", err)
	}
}

func TestCloud189RenameConflict(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	err := p.Rename(ctx, "readme.txt", "no-md5.bin")
	if err == nil {
		t.Fatal("renaming onto an existing name must fail")
	}
	if !strings.Contains(err.Error(), "同名文件已存在") {
		t.Fatalf("conflict error must say 同名文件已存在, got %v", err)
	}
	// Nothing moved.
	if _, err := p.Stat(ctx, "readme.txt"); err != nil {
		t.Fatalf("readme.txt must still exist: %v", err)
	}
}

// G10: the driver adopts the rename answer's id into the idMap.
// The mock deliberately answers a different id than the listing
// holds, so the test can prove the response id is the one cached
// (a re-list would give the old id instead). A later Stat
// self-heals through the re-walk.
func TestCloud189RenameReturnsNewID(t *testing.T) {
	mock := newMock189(t)
	mock.renameReturnsID = "7777"
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Rename(ctx, "readme.txt", "renamed.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if id, ok := p.cachedID("/renamed.txt"); !ok || id != "7777" {
		t.Fatalf("idMap[/renamed.txt] = %q/%v, want the response id 7777", id, ok)
	}
	n, err := p.Stat(ctx, "renamed.txt")
	if err != nil {
		t.Fatalf("Stat after id-changing rename must self-heal: %v", err)
	}
	if n.StableID != "2001" {
		t.Fatalf("Stat node id = %q, want the listing id 2001", n.StableID)
	}
}

func TestCloud189RenameCrossDir(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Rename(ctx, "photos/img.jpg", "img.jpg"); err != nil {
		t.Fatalf("cross-dir Rename (MOVE): %v", err)
	}
	n, err := p.Stat(ctx, "img.jpg")
	if err != nil {
		t.Fatalf("Stat img.jpg: %v", err)
	}
	// A move keeps the id (G10 assumption, probed on the real
	// account in Phase 6).
	if n.StableID != "2004" {
		t.Fatalf("moved id = %q, want 2004", n.StableID)
	}
	if nodes, err := p.List(ctx, "photos"); err != nil || len(nodes) != 0 {
		t.Fatalf("photos must be empty after the move: nodes=%v err=%v", nodes, err)
	}
	rc, err := p.OpenRead(ctx, "img.jpg")
	if err != nil {
		t.Fatalf("OpenRead moved file: %v", err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if string(b) != "JPEG" {
		t.Fatalf("moved content = %q", b)
	}
	mock.mu.Lock()
	calls := mock.batchCreateCalls
	mock.mu.Unlock()
	if calls != 1 {
		t.Fatalf("cross-dir rename must be one MOVE batch task, got %d creates", calls)
	}
}

func TestCloud189RenameCrossDirAndName(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Rename(ctx, "photos/img.jpg", "moved.jpg"); err != nil {
		t.Fatalf("move+rename: %v", err)
	}
	n, err := p.Stat(ctx, "moved.jpg")
	if err != nil {
		t.Fatalf("Stat moved.jpg: %v", err)
	}
	if n.StableID != "2004" {
		t.Fatalf("moved id = %q, want 2004", n.StableID)
	}
	if _, err := p.Stat(ctx, "photos/img.jpg"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old path must be gone, err = %v", err)
	}
}

// --- Delete ---

func TestCloud189DeleteFile(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Delete(ctx, "readme.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.Stat(ctx, "readme.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("deleted file must be gone, Stat err = %v", err)
	}
	if _, ok := p.cachedID("/readme.txt"); ok {
		t.Fatal("deleted path must leave the idMap")
	}
}

// §3.6: folder delete is recursive on the server — one DELETE
// batch task removes the folder and its children; the driver
// must NOT expand via List first (batchCreateCalls == 1).
func TestCloud189DeleteFolderRecursive(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Delete(ctx, "photos"); err != nil {
		t.Fatalf("Delete folder: %v", err)
	}
	if _, err := p.Stat(ctx, "photos"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("deleted folder must be gone, Stat err = %v", err)
	}
	if _, err := p.Stat(ctx, "photos/img.jpg"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("child of deleted folder must be gone, Stat err = %v", err)
	}
	mock.mu.Lock()
	calls := mock.batchCreateCalls
	mock.mu.Unlock()
	if calls != 1 {
		t.Fatalf("folder delete must be one DELETE batch task (server-recursive), got %d creates", calls)
	}
}

func TestCloud189DeleteRootError(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	if err := p.Delete(context.Background(), ""); err == nil {
		t.Fatal("Delete root must fail")
	}
}

// --- Copy ---

func TestCloud189CopySameName(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Copy(ctx, "readme.txt", "photos/readme.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	src, err := p.Stat(ctx, "readme.txt")
	if err != nil {
		t.Fatalf("Stat src: %v", err)
	}
	dst, err := p.Stat(ctx, "photos/readme.txt")
	if err != nil {
		t.Fatalf("Stat dst: %v", err)
	}
	// A copy mints a new id (unlike a move).
	if dst.StableID == src.StableID {
		t.Fatalf("copy must get a new id, got %q == src", dst.StableID)
	}
	if dst.Size != src.Size {
		t.Fatalf("copy size = %d, want %d", dst.Size, src.Size)
	}
	rc, err := p.OpenRead(ctx, "photos/readme.txt")
	if err != nil {
		t.Fatalf("OpenRead copy: %v", err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if string(b) != "hello 189\n" {
		t.Fatalf("copy content = %q", b)
	}
}

func TestCloud189CopyRename(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Copy(ctx, "readme.txt", "photos/readme-copy.txt"); err != nil {
		t.Fatalf("Copy with a new name: %v", err)
	}
	if _, err := p.Stat(ctx, "photos/readme-copy.txt"); err != nil {
		t.Fatalf("Stat copy: %v", err)
	}
	if _, err := p.Stat(ctx, "photos/readme.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("the copy must land under the destination name only, err = %v", err)
	}
	// The source is untouched.
	if _, err := p.Stat(ctx, "readme.txt"); err != nil {
		t.Fatalf("source must survive the copy: %v", err)
	}
}

func TestCloud189CopyFolder(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if err := p.Copy(ctx, "photos", "photos-copy"); err != nil {
		t.Fatalf("Copy folder: %v", err)
	}
	// The source folder must survive untouched (a same-folder
	// copy must not rename the source by mistake).
	src, err := p.Stat(ctx, "photos")
	if err != nil {
		t.Fatalf("source folder must survive the copy: %v", err)
	}
	if src.StableID != "1001" {
		t.Fatalf("source folder id = %q, want 1001", src.StableID)
	}
	nodes, err := p.List(ctx, "photos-copy")
	if err != nil {
		t.Fatalf("List copy: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "img.jpg" {
		t.Fatalf("copied folder must hold img.jpg, got %+v", nodes)
	}
	if nodes[0].StableID == "2004" {
		t.Fatalf("copied child must get a new id, got 2004")
	}
}

// --- Upload ---

func TestCloud189UploadSmall(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	content := "hello 189\n"
	node, err := p.Upload(ctx, "up.txt", strings.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if node.Size != int64(len(content)) || node.Name != "up.txt" || node.Ref != "/up.txt" {
		t.Fatalf("upload node wrong: %+v", node)
	}
	sum := md5.Sum([]byte(content))
	if node.Hash != strings.ToUpper(hex.EncodeToString(sum[:])) {
		t.Fatalf("upload node hash = %q", node.Hash)
	}
	n, err := p.Stat(ctx, "up.txt")
	if err != nil {
		t.Fatalf("Stat uploaded file: %v", err)
	}
	if n.Size != int64(len(content)) {
		t.Fatalf("uploaded size = %d", n.Size)
	}
	rc, err := p.OpenRead(ctx, "up.txt")
	if err != nil {
		t.Fatalf("OpenRead uploaded file: %v", err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if string(b) != content {
		t.Fatalf("uploaded content = %q", b)
	}
	mock.mu.Lock()
	parts, seenHeader, seenSuffix, sigErr := mock.putPartCalls, mock.seenPartHeader, mock.seenPartSuffix, mock.signatureError
	mock.mu.Unlock()
	if parts != 1 {
		t.Fatalf("small upload must PUT exactly 1 part, got %d", parts)
	}
	if !seenHeader {
		t.Fatal("part PUT must carry the server-issued header")
	}
	if !seenSuffix {
		t.Fatal("part PUT must carry the clientSuffix query params")
	}
	if sigErr != "" {
		t.Fatalf("signed upload calls failed verification: %s", sigErr)
	}
}

func TestCloud189UploadMultipart(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// 10 MiB + 123 bytes: two parts at the 10 MiB slice size.
	content := bytes.Repeat([]byte("A"), 10<<20+123)
	node, err := p.Upload(ctx, "big.bin", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("Upload multipart: %v", err)
	}
	if node.Size != int64(len(content)) {
		t.Fatalf("multipart node size = %d", node.Size)
	}
	mock.mu.Lock()
	parts := mock.putPartCalls
	mock.mu.Unlock()
	if parts != 2 {
		t.Fatalf("multipart upload must PUT 2 parts, got %d", parts)
	}
	rc, err := p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead multipart: %v", err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if !bytes.Equal(b, content) {
		t.Fatalf("multipart round-trip mismatch: got %d bytes", len(b))
	}
}

func TestCloud189UploadUnknownSize(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// A stream with no declared size spools first.
	node, err := p.Upload(ctx, "stream.txt", strings.NewReader("streamed"), -1)
	if err != nil {
		t.Fatalf("Upload size=-1: %v", err)
	}
	if node.Size != 8 {
		t.Fatalf("streamed node size = %d, want 8", node.Size)
	}
}

func TestCloud189UploadZeroByteAccept(t *testing.T) {
	mock := newMock189(t)
	mock.zeroByteMode = "accept"
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	node, err := p.Upload(ctx, "empty.txt", bytes.NewReader(nil), 0)
	if err != nil {
		t.Fatalf("0-byte upload (accept): %v", err)
	}
	if node.Size != 0 {
		t.Fatalf("0-byte node size = %d", node.Size)
	}
	if _, err := p.Stat(ctx, "empty.txt"); err != nil {
		t.Fatalf("Stat 0-byte file: %v", err)
	}
}

func TestCloud189UploadZeroByteReject(t *testing.T) {
	mock := newMock189(t)
	mock.zeroByteMode = "reject"
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	_, err := p.Upload(ctx, "empty.txt", bytes.NewReader(nil), 0)
	if err == nil {
		t.Fatal("0-byte upload (reject) must fail")
	}
	if !strings.Contains(err.Error(), "不支持上传空文件") {
		t.Fatalf("0-byte rejection must say 不支持上传空文件, got %v", err)
	}
	if _, err := p.Stat(ctx, "empty.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("rejected 0-byte file must not exist, Stat err = %v", err)
	}
}

func TestCloud189UploadRapidHit(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	mock.rapidHit["-11\x00readme.txt"] = "2001"
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// Same name, different bytes: init answers fileDataExists==1,
	// so no part is ever uploaded and the existing file is returned.
	node, err := p.Upload(ctx, "readme.txt", strings.NewReader("different bytes"), 15)
	if err != nil {
		t.Fatalf("Upload rapid hit: %v", err)
	}
	if node.StableID != "2001" || node.Size != 11 {
		t.Fatalf("rapid-hit node wrong: %+v", node)
	}
	mock.mu.Lock()
	parts := mock.putPartCalls
	mock.mu.Unlock()
	if parts != 0 {
		t.Fatalf("rapid hit must upload 0 parts, got %d", parts)
	}
}

// G12: a quota-exhausted upload carries the non-retryable marker,
// so the Agent runner must not arm its 10-minute retry.
func TestCloud189UploadQuotaNonRetryable(t *testing.T) {
	mock := newMock189(t)
	mock.quotaOnUpload = true
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	_, err := p.Upload(ctx, "up.txt", strings.NewReader("hello"), 5)
	if err == nil {
		t.Fatal("quota upload must fail")
	}
	if !errors.Is(err, storage.ErrNonRetryable) {
		t.Fatalf("quota error must wrap storage.ErrNonRetryable, got %v", err)
	}
	if !strings.Contains(err.Error(), "今日上传额度") {
		t.Fatalf("quota error must say 今日上传额度, got %v", err)
	}
}

// --- Batch-task states ---

func TestCloud189BatchConflict(t *testing.T) {
	mock := newMock189(t)
	mock.taskConflict = true
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	err := p.Rename(ctx, "photos/img.jpg", "img.jpg")
	if err == nil {
		t.Fatal("conflicted MOVE must fail")
	}
	if !strings.Contains(err.Error(), "目标已存在同名文件") {
		t.Fatalf("conflict error must say 目标已存在同名文件, got %v", err)
	}
}

func TestCloud189BatchTimeout(t *testing.T) {
	mock := newMock189(t)
	mock.taskNeverDone = true
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	old := batchTaskTimeout
	batchTaskTimeout = 300 * time.Millisecond
	t.Cleanup(func() { batchTaskTimeout = old })

	err := p.Rename(ctx, "photos/img.jpg", "img.jpg")
	if err == nil {
		t.Fatal("a task that never finishes must time out")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("timeout error must say 超时, got %v", err)
	}
}

// --- Full contract ---

func TestCloud189ContractFull(t *testing.T) {
	mock := newMock189(t)
	mock.fs = map[string][]mock189Entry{"-11": {}}
	p, _ := newReadProvider(t, mock)
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}
