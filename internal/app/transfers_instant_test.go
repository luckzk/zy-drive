// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/fileops"
)

// instantFakeProvider is an in-memory destination whose Stat
// answers carry hashes, so 秒传 hits/misses are controllable.
// Upload records every call: a hit must produce zero.
type instantFakeProvider struct {
	mu          sync.Mutex
	nodes       map[string]domain.Node
	uploads     []string
	mkdirs      int
	mkdirDelay  time.Duration
	uploadFails map[string]bool
}

func (f *instantFakeProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return nil, fmt.Errorf("instantFake: list not implemented")
}
func (f *instantFakeProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nodes[ref]
	if !ok {
		return domain.Node{}, fmt.Errorf("404 not found: %s", ref)
	}
	return n, nil
}
func (f *instantFakeProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("instantFake: open not implemented")
}
func (f *instantFakeProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	body, _ := io.ReadAll(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads = append(f.uploads, ref)
	if f.uploadFails[ref] {
		return domain.Node{}, fmt.Errorf("instantFake: 目标拒绝写入 %s", ref)
	}
	n := domain.Node{Ref: ref, Name: filepath.Base(ref), Size: int64(len(body))}
	f.nodes[ref] = n
	return n, nil
}
func (f *instantFakeProvider) Mkdir(ctx context.Context, ref string) error {
	if f.mkdirDelay > 0 {
		time.Sleep(f.mkdirDelay)
	}
	f.mu.Lock()
	f.mkdirs++
	f.mu.Unlock()
	return nil
}
func (f *instantFakeProvider) Rename(ctx context.Context, src, dst string) error {
	return fmt.Errorf("instantFake: rename not implemented")
}
func (f *instantFakeProvider) Delete(ctx context.Context, ref string) error {
	return fmt.Errorf("instantFake: delete not implemented")
}
func (f *instantFakeProvider) Caps() domain.Caps { return domain.Caps{} }

func hashHex(kind, content string) string {
	switch kind {
	case "md5":
		h := md5.Sum([]byte(content))
		return hex.EncodeToString(h[:])
	case "sha1":
		h := sha1.Sum([]byte(content))
		return hex.EncodeToString(h[:])
	case "sha256":
		h := sha256.Sum256([]byte(content))
		return hex.EncodeToString(h[:])
	}
	return ""
}

// TestUploadInstantSkipBatch: one batch, four files —
//   - hit.txt: same size + matching md5 at the target → 秒传,
//     Upload never called for it, row marked Instant;
//   - diff.txt: same size, different content (hash differs)
//     → really uploads (no false skip, no silent overwrite
//     decision by the秒传 path — the normal upload runs);
//   - nohash.txt: target exists, same size, but the drive
//     reports no hash → really uploads, never假报秒传;
//   - etag.txt: target reports only an S3-style ETag →
//     really uploads (ETag is not proof of content);
//   - new.txt: not at the target → uploads.
//
// All complete; exactly the non-hit four reach Upload.
func TestUploadInstantSkipBatch(t *testing.T) {
	src := t.TempDir()
	contents := map[string]string{
		"hit.txt":    "same-content",
		"diff.txt":   "local-bytes!",
		"nohash.txt": "no-hash-here",
		"etag.txt":   "etag-content",
		"new.txt":    "brand-new",
	}
	var paths []string
	for name, body := range contents {
		writeTestFile(t, filepath.Join(src, name), body)
		paths = append(paths, filepath.Join(src, name))
	}
	fake := &instantFakeProvider{nodes: map[string]domain.Node{
		"hit.txt": {
			Ref: "hit.txt", Name: "hit.txt", Size: int64(len(contents["hit.txt"])),
			Hash: hashHex("md5", contents["hit.txt"]), HashKind: "md5",
		},
		"diff.txt": {
			Ref: "diff.txt", Name: "diff.txt", Size: int64(len(contents["diff.txt"])),
			Hash: hashHex("md5", "remote-bytes"), HashKind: "md5",
		},
		"nohash.txt": {
			Ref: "nohash.txt", Name: "nohash.txt", Size: int64(len(contents["nohash.txt"])),
		},
		"etag.txt": {
			Ref: "etag.txt", Name: "etag.txt", Size: int64(len(contents["etag.txt"])),
			Hash: hashHex("md5", contents["etag.txt"]), HashKind: "etag",
		},
	}}
	a := newTestApp(t)
	startTestWorker(t, a)
	a.mounts["m-inst"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-inst", DisplayName: "秒传盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: fake,
	}
	res, err := a.UploadFiles(context.Background(), "m-inst", "", paths)
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 5 {
		t.Fatalf("want 5 transfers, got %d (skipped %+v)", len(res.Transfers), res.Skipped)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	byName := map[string]*domain.Transfer{}
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("%s: status %q error %q", tr.DisplayName, tr.Status, tr.Error)
		}
		byName[tr.DisplayName] = tr
	}
	if !byName["hit.txt"].Instant {
		t.Fatal("hit.txt not marked Instant （秒传）")
	}
	for _, name := range []string{"diff.txt", "nohash.txt", "etag.txt", "new.txt"} {
		if byName[name].Instant {
			t.Fatalf("%s marked Instant but must really upload", name)
		}
	}
	fake.mu.Lock()
	uploads := append([]string{}, fake.uploads...)
	fake.mu.Unlock()
	if len(uploads) != 4 {
		t.Fatalf("Upload called %d times %v, want 4 (hit skipped)", len(uploads), uploads)
	}
	for _, ref := range uploads {
		if ref == "hit.txt" {
			t.Fatal("Upload called for 秒传 hit")
		}
	}
	// The instant flag persisted (finished row survives restart).
	stored, err := a.DB.LoadTransfers(domain.TransferCompleted)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tr := range stored {
		if tr.DisplayName == "hit.txt" && tr.Instant {
			found = true
		}
	}
	if !found {
		t.Fatal("instant flag not persisted to transfers table")
	}
}

// TestUploadInstantHashKinds: sha1 / sha256 / content_hash
// destinations hit too (OneDrive/Box, Drime, Dropbox).
func TestUploadInstantHashKinds(t *testing.T) {
	for _, kind := range []string{"sha1", "sha256", "content_hash"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			body := "kind-" + kind
			writeTestFile(t, filepath.Join(src, "f.bin"), body)
			hash := hashHex(kind, body)
			if kind == "content_hash" {
				h, err := fileops.HashFile(filepath.Join(src, "f.bin"), kind)
				if err != nil {
					t.Fatal(err)
				}
				hash = h
			}
			fake := &instantFakeProvider{nodes: map[string]domain.Node{
				"f.bin": {Ref: "f.bin", Name: "f.bin", Size: int64(len(body)), Hash: hash, HashKind: kind},
			}}
			a := newTestApp(t)
			startTestWorker(t, a)
			a.mounts["m-k"] = MountHandle{
				Mount:    &domain.Mount{ID: "m-k", DisplayName: "盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
				Provider: fake,
			}
			res, err := a.UploadFiles(context.Background(), "m-k", "", []string{filepath.Join(src, "f.bin")})
			if err != nil {
				t.Fatal(err)
			}
			done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
			for _, tr := range done {
				if tr.Status != domain.TransferCompleted || !tr.Instant {
					t.Fatalf("kind %s: status %q instant %v, want completed+instant", kind, tr.Status, tr.Instant)
				}
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if len(fake.uploads) != 0 {
				t.Fatalf("kind %s: Upload called %v, want none", kind, fake.uploads)
			}
		})
	}
}

// TestUploadBatchOneFailureIsolated: in a parallel small-file
// batch one upload failing leaves the others completed (and
// the failed row retryable), it does not drag the batch.
func TestUploadBatchOneFailureIsolated(t *testing.T) {
	src := t.TempDir()
	var paths []string
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("f%d.txt", i)
		writeTestFile(t, filepath.Join(src, name), "body-"+name)
		paths = append(paths, filepath.Join(src, name))
	}
	fake := &instantFakeProvider{
		nodes:       map[string]domain.Node{},
		uploadFails: map[string]bool{"f3.txt": true},
	}
	a := newTestApp(t)
	startTestWorker(t, a)
	a.Worker.SetConcurrency(4)
	a.mounts["m-f"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-f", DisplayName: "盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: fake,
	}
	res, err := a.UploadFiles(context.Background(), "m-f", "", paths)
	if err != nil {
		t.Fatal(err)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	completed, failed := 0, 0
	for _, tr := range done {
		switch tr.Status {
		case domain.TransferCompleted:
			completed++
		case domain.TransferFailed:
			failed++
			if tr.DisplayName != "f3.txt" {
				t.Fatalf("unexpected failure %s: %q", tr.DisplayName, tr.Error)
			}
		}
	}
	if completed != 5 || failed != 1 {
		t.Fatalf("completed=%d failed=%d, want 5/1", completed, failed)
	}
}

// TestEnsureUploadParentSingleflight: concurrent uploads into
// the same folder share one Mkdir round-trip.
func TestEnsureUploadParentSingleflight(t *testing.T) {
	a := newTestApp(t)
	fake := &instantFakeProvider{nodes: map[string]domain.Node{}, mkdirDelay: 80 * time.Millisecond}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.ensureUploadParent(context.Background(), fake, "m1", "photos/2026")
		}()
	}
	wg.Wait()
	fake.mu.Lock()
	mkdirCount := fake.mkdirs
	fake.mu.Unlock()
	// One shared chain for all six: photos + photos/2026.
	if mkdirCount != 2 {
		t.Fatalf("Mkdir called %d times for 6 concurrent same-parent uploads, want 2 (one shared parent chain)", mkdirCount)
	}
	// A later batch re-creates (nothing cached past completion).
	a.ensureUploadParent(context.Background(), fake, "m1", "photos/2026")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.mkdirs != 4 {
		t.Fatalf("Mkdir after completion = %d, want 4 (chain re-created, no stale cache)", fake.mkdirs)
	}
}
