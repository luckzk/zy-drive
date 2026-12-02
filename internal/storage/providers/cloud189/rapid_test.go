// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// --- CAS torrent (GenerateTorrent <-> ExtractCASFromTorrent) ---

func TestGenerateTorrentRoundTrip(t *testing.T) {
	// 2.5 MiB in 1 MiB slices: 3 slices, multi-slice sliceMd5.
	size := int64(5<<20 + 512<<10)
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	sliceSize := int64(1 << 20)
	fileMD5, partMD5s, err := hashParts(context.Background(), bytes.NewReader(content), size, sliceSize)
	if err != nil {
		t.Fatalf("hashParts: %v", err)
	}
	sliceMD5s := make([]string, len(partMD5s))
	pieceHashes := make([]byte, 0, len(partMD5s)*sha1.Size)
	for i, raw := range partMD5s {
		sliceMD5s[i] = strings.ToUpper(hex.EncodeToString(raw))
		off := int64(i) * sliceSize
		n := sliceSize
		if rem := size - off; rem < n {
			n = rem
		}
		sum := sha1.Sum(content[off : off+n])
		pieceHashes = append(pieceHashes, sum[:]...)
	}
	data, err := GenerateTorrent("big.bin", size, fileMD5, sliceMD5s, sliceSize, pieceHashes)
	if err != nil {
		t.Fatalf("GenerateTorrent: %v", err)
	}
	cas, name, gotSize, err := ExtractCASFromTorrent(data)
	if err != nil {
		t.Fatalf("ExtractCASFromTorrent: %v", err)
	}
	if name != "big.bin" || gotSize != size {
		t.Fatalf("torrent name/size = %q/%d, want big.bin/%d", name, gotSize, size)
	}
	if cas.FileMD5 != fileMD5 || cas.SliceMD5 != sliceMD5Hex(partMD5s) || cas.SliceSize != sliceSize || cas.Cloud != "189" {
		t.Fatalf("torrent CAS mismatch: %+v", cas)
	}
	if len(cas.SliceMD5s) != len(sliceMD5s) {
		t.Fatalf("torrent sliceMD5s = %d, want %d", len(cas.SliceMD5s), len(sliceMD5s))
	}
	for i, s := range sliceMD5s {
		if cas.SliceMD5s[i] != s {
			t.Fatalf("torrent sliceMD5s[%d] = %q, want %q", i, cas.SliceMD5s[i], s)
		}
	}
	// The info dict itself must carry the same pieces.
	v, err := bencodeDecode(data)
	if err != nil {
		t.Fatalf("bencodeDecode: %v", err)
	}
	info, ok := bencodeDict(v.(map[string]any), "info")
	if !ok {
		t.Fatal("torrent has no info dict")
	}
	pieces, ok := bencodeString(info, "pieces")
	if !ok || pieces != string(pieceHashes) {
		t.Fatalf("torrent info.pieces mismatch (len %d, want %d)", len(pieces), len(pieceHashes))
	}
	if n, ok := bencodeInt(info, "piece length"); !ok || n != sliceSize {
		t.Fatalf("torrent piece length = %d, want %d", n, sliceSize)
	}
	// A single-slice file: sliceMd5 is the file MD5.
	one := []byte("hello")
	sum := md5.Sum(one)
	oneMD5 := strings.ToUpper(hex.EncodeToString(sum[:]))
	p1 := sha1.Sum(one)
	data, err = GenerateTorrent("one.txt", 5, oneMD5, []string{oneMD5}, 1<<20, p1[:])
	if err != nil {
		t.Fatalf("GenerateTorrent single: %v", err)
	}
	cas, _, _, err = ExtractCASFromTorrent(data)
	if err != nil {
		t.Fatalf("ExtractCASFromTorrent single: %v", err)
	}
	if cas.SliceMD5 != oneMD5 {
		t.Fatalf("single-slice sliceMd5 = %q, want file MD5 %q", cas.SliceMD5, oneMD5)
	}
}

func TestExtractCASFromTorrentErrors(t *testing.T) {
	for _, bad := range [][]byte{
		[]byte("not bencode at all"),
		[]byte("d4:infod6:lengthi5e4:name7:one.txt12:piece lengthi1048576e6:pieces0:e"),
		[]byte("d4:infod6:lengthi5e4:name7:one.txte5:x-casdee"),
	} {
		if _, _, _, err := ExtractCASFromTorrent(bad); err == nil {
			t.Fatalf("ExtractCASFromTorrent(%q) must fail", bad)
		}
	}
	// A torrent without x-cas cannot rapid-upload.
	data, err := GenerateTorrent("plain.txt", 5, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", nil, 1<<20, nil)
	if err != nil {
		t.Fatalf("GenerateTorrent: %v", err)
	}
	// Strip the x-cas dict by re-encoding without it.
	v, err := bencodeDecode(data)
	if err != nil {
		t.Fatalf("bencodeDecode: %v", err)
	}
	delete(v.(map[string]any), "x-cas")
	var buf bytes.Buffer
	if err := bencodeEncode(&buf, v); err != nil {
		t.Fatalf("bencodeEncode: %v", err)
	}
	if _, _, _, err := ExtractCASFromTorrent(buf.Bytes()); err == nil {
		t.Fatal("a torrent without x-cas must fail")
	}
	// Bad piece-hash length.
	if _, err := GenerateTorrent("x", 5, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", nil, 1<<20, []byte{1, 2, 3}); err == nil {
		t.Fatal("a non-20-multiple piece hash length must fail")
	}
	// Oversized input is rejected, not parsed.
	if _, _, _, err := ExtractCASFromTorrent(make([]byte, maxTorrentBytes+1)); err == nil {
		t.Fatal("an oversized torrent must fail")
	}
}

// --- CAS rapid upload (checkTransSecond) ---

func TestRapidUploadHit(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	// The bytes already exist in the cloud under another name:
	// checkTransSecond answers fileDataExists==1 for their MD5,
	// so no part is ever uploaded.
	content := []byte("different bytes")
	mock.casHit[md5HexOf(content)] = "2001"
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	node, err := p.Upload(ctx, "rapid.txt", bytes.NewReader(content), int64(len(content)))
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

func TestRapidUploadMissFallback(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	// No casHit entry: checkTransSecond answers 0, the upload
	// falls back to the normal part upload on the same session.
	content := []byte("fresh content here")
	node, err := p.Upload(ctx, "fresh.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("Upload rapid miss: %v", err)
	}
	if node.Size != int64(len(content)) {
		t.Fatalf("rapid-miss node size = %d, want %d", node.Size, len(content))
	}
	mock.mu.Lock()
	parts := mock.putPartCalls
	mock.mu.Unlock()
	if parts != 1 {
		t.Fatalf("rapid miss must upload 1 part, got %d", parts)
	}
	rc, err := p.OpenRead(ctx, "fresh.txt")
	if err != nil {
		t.Fatalf("OpenRead after rapid miss: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("round-trip content = %q, want %q", got, content)
	}
}

func TestRapidUploadQuotaNoFallback(t *testing.T) {
	mock := newMock189(t)
	mock.casQuota = true
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	_, err := p.Upload(ctx, "up.txt", bytes.NewReader([]byte("hello")), 5)
	if err == nil {
		t.Fatal("a quota-exhausted rapid check must fail")
	}
	if !errors.Is(err, storage.ErrNonRetryable) {
		t.Fatalf("quota error must wrap storage.ErrNonRetryable, got %v", err)
	}
	if !strings.Contains(err.Error(), "今日上传额度") {
		t.Fatalf("quota error must say 今日上传额度, got %v", err)
	}
	mock.mu.Lock()
	parts := mock.putPartCalls
	mock.mu.Unlock()
	if parts != 0 {
		t.Fatalf("a quota failure must not fall back to parts, got %d part PUTs", parts)
	}
}
