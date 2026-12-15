// SPDX-License-Identifier: MPL-2.0
package local

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
)

func TestLocalContract(t *testing.T) {
	dir := t.TempDir()
	p, err := New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}

func TestLocalSchemePrefix(t *testing.T) {
	dir := t.TempDir()
	p, err := New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if _, err := p.Upload(ctx, "local://sub/f.txt", strings.NewReader("x"), 1); err != nil {
		t.Fatalf("Upload local://: %v", err)
	}
	nodes, err := p.List(ctx, "sub")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("List: %v, %d nodes", err, len(nodes))
	}
	if _, err := p.Stat(ctx, "../escape.txt"); err == nil {
		t.Fatalf("path escaping the root must fail")
	}
}

func TestLocalOpenReadRange(t *testing.T) {
	dir := t.TempDir()
	p, err := New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	rr, ok := any(p).(storage.RangedReader)
	if !ok {
		t.Fatal("local provider must implement storage.RangedReader")
	}
	data := "0123456789abcdef" // 16 bytes
	if _, err := p.Upload(ctx, "f.bin", strings.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	readAll := func(rc interface {
		Read([]byte) (int, error)
		Close() error
	}) string {
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return string(b)
	}
	// Middle segment.
	rc, err := rr.OpenReadRange(ctx, "f.bin", 4, 4)
	if err != nil {
		t.Fatalf("OpenReadRange middle: %v", err)
	}
	if got := readAll(rc); got != "4567" {
		t.Fatalf("middle: got %q, want %q", got, "4567")
	}
	// Tail truncation: range running past EOF is cut, not an error.
	rc, err = rr.OpenReadRange(ctx, "f.bin", 14, 100)
	if err != nil {
		t.Fatalf("OpenReadRange tail: %v", err)
	}
	if got := readAll(rc); got != "ef" {
		t.Fatalf("tail: got %q, want %q", got, "ef")
	}
	// offset == size: error.
	if _, err := rr.OpenReadRange(ctx, "f.bin", 16, 1); err == nil {
		t.Fatalf("offset == size must error")
	}
	// offset > size: error.
	if _, err := rr.OpenReadRange(ctx, "f.bin", 100, 1); err == nil {
		t.Fatalf("offset > size must error")
	}
	// Negative offset: error.
	if _, err := rr.OpenReadRange(ctx, "f.bin", -1, 4); err == nil {
		t.Fatalf("negative offset must error")
	}
}

func TestLocalQuotaIsDiskSpace(t *testing.T) {
	dir := t.TempDir()
	p, err := New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	qs, ok := any(p).(storage.QuotaSource)
	if !ok {
		t.Fatal("local provider must implement storage.QuotaSource")
	}
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if total <= 0 {
		t.Fatalf("Quota: total must be the disk size, got %d", total)
	}
	if used < 0 || used > total {
		t.Fatalf("Quota: used=%d outside [0, total=%d]", used, total)
	}
}

// TestLocalUploadPreservesModTime (v0.72.56): an Upload whose ctx
// carries the source mtime lands with that mtime on disk (and in
// the returned node); without one the file keeps its write time.
func TestLocalUploadPreservesModTime(t *testing.T) {
	dir := t.TempDir()
	p, err := New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("local Caps must declare SupportsPreserveModTime")
	}
	src := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	ctx := storage.WithUploadModTime(context.Background(), src)
	node, err := p.Upload(ctx, "sub/old.txt", strings.NewReader("x"), 1)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if !node.ModTime.Equal(src) {
		t.Fatalf("returned node ModTime = %v, want source %v", node.ModTime, src)
	}
	info, err := os.Stat(filepath.Join(dir, "sub", "old.txt"))
	if err != nil {
		t.Fatalf("Stat on disk: %v", err)
	}
	if !info.ModTime().Equal(src) {
		t.Fatalf("on-disk mtime = %v, want source %v", info.ModTime(), src)
	}
	// No mtime in ctx: untouched, i.e. the write time (not src).
	before := time.Now().Add(-time.Minute)
	node, err = p.Upload(context.Background(), "fresh.txt", strings.NewReader("y"), 1)
	if err != nil {
		t.Fatalf("Upload without mtime: %v", err)
	}
	if node.ModTime.Before(before) {
		t.Fatalf("upload without source mtime must keep write time, got %v", node.ModTime)
	}
}
