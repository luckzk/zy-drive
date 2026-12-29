// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// strictParentProvider models drivers whose Mkdir/Upload fail
// when the parent folder does not exist yet (the shape behind
// the empty-nested-folder race and deep-file retry failures).
type strictParentProvider struct {
	mu        sync.Mutex
	dirs      map[string]bool
	nodes     map[string]domain.Node
	contents  map[string]string
	uploads   []string
	statCalls int
	// onStat runs (under mu) before answering the nth Stat.
	onStat func(call int, ref string)
}

func newStrictParentProvider() *strictParentProvider {
	return &strictParentProvider{
		dirs:     map[string]bool{"": true},
		nodes:    map[string]domain.Node{},
		contents: map[string]string{},
	}
}

func (f *strictParentProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return nil, fmt.Errorf("strictFake: list not implemented")
}

func (f *strictParentProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statCalls++
	if f.onStat != nil {
		f.onStat(f.statCalls, ref)
	}
	if n, ok := f.nodes[ref]; ok {
		return n, nil
	}
	if f.dirs[ref] {
		return domain.Node{Ref: ref, Name: path.Base(ref), IsDir: true}, nil
	}
	return domain.Node{}, fmt.Errorf("404 not found: %s", ref)
}

func (f *strictParentProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, ok := f.contents[ref]
	if !ok {
		return nil, fmt.Errorf("404 not found: %s", ref)
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

func (f *strictParentProvider) parentExists(ref string) bool {
	parent := path.Dir(ref)
	if parent == "." {
		parent = ""
	}
	return f.dirs[parent]
}

func (f *strictParentProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	body, _ := io.ReadAll(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.parentExists(ref) {
		return domain.Node{}, fmt.Errorf("strictFake: parent of %s does not exist", ref)
	}
	f.uploads = append(f.uploads, ref)
	n := domain.Node{Ref: ref, Name: path.Base(ref), Size: int64(len(body))}
	f.nodes[ref] = n
	f.contents[ref] = string(body)
	return n, nil
}

func (f *strictParentProvider) Mkdir(ctx context.Context, ref string) error {
	// A small delay makes same-layer parent races observable:
	// without layering, a/b/c fired beside a/b loses.
	time.Sleep(5 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.parentExists(ref) {
		return fmt.Errorf("strictFake: parent of %s does not exist", ref)
	}
	f.dirs[ref] = true
	return nil
}

func (f *strictParentProvider) Rename(ctx context.Context, src, dst string) error {
	return fmt.Errorf("strictFake: rename not implemented")
}
func (f *strictParentProvider) Delete(ctx context.Context, ref string) error {
	return fmt.Errorf("strictFake: delete not implemented")
}
func (f *strictParentProvider) Caps() domain.Caps { return domain.Caps{} }

// Empty nested folders + an empty folder beside a deep file:
// creation must be layer-ordered with full parent chains, so
// nothing lands in Skipped and a repeat drop (retry) also
// succeeds against the now-existing tree.
func TestUploadEmptyNestedDirsLayered(t *testing.T) {
	src := t.TempDir()
	root := filepath.Join(src, "root")
	for _, d := range []string{
		filepath.Join(root, "a", "b", "c"),
		filepath.Join(root, "x", "y"),
		filepath.Join(root, "x", "empty2"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(root, "x", "y", "file.txt"), "deep-body")

	fake := newStrictParentProvider()
	a := newTestApp(t)
	startTestWorker(t, a)
	a.mounts["m-strict"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-strict", DisplayName: "严格盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: fake,
	}
	for attempt := 1; attempt <= 2; attempt++ {
		res, err := a.UploadFiles(context.Background(), "m-strict", "", []string{root})
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if len(res.Skipped) != 0 {
			t.Fatalf("attempt %d: skipped %+v, want none", attempt, res.Skipped)
		}
		done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
		for _, tr := range done {
			if tr.Status != domain.TransferCompleted {
				t.Fatalf("attempt %d: %s status %q error %q", attempt, tr.DisplayName, tr.Status, tr.Error)
			}
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, d := range []string{"root", "root/a", "root/a/b", "root/a/b/c", "root/x", "root/x/y", "root/x/empty2"} {
		if !fake.dirs[d] {
			t.Errorf("dir %s not created (dirs=%v)", d, fake.dirs)
		}
	}
}

// A deep copied file's destination parent chain is created
// before the copy, so parent-requiring drivers accept it.
func TestExecuteCopyCreatesParentChain(t *testing.T) {
	src := newStrictParentProvider()
	src.contents["f.txt"] = "copy-body"
	src.nodes["f.txt"] = domain.Node{Ref: "f.txt", Name: "f.txt", Size: int64(len("copy-body"))}
	dst := newStrictParentProvider()
	a := newTestApp(t)
	a.mounts["m-src"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-src", DisplayName: "源盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: src,
	}
	a.mounts["m-dst"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-dst", DisplayName: "目标盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: dst,
	}
	tr := &domain.Transfer{
		Kind: domain.TransferCopy, SrcMount: "m-src", SrcRef: "f.txt",
		DstMount: "m-dst", DstRef: "a/b/c/f.txt", Size: int64(len("copy-body")),
	}
	if err := a.executeCopy(context.Background(), tr, func(done, speedBps int64) {}); err != nil {
		t.Fatalf("executeCopy: %v", err)
	}
	dst.mu.Lock()
	defer dst.mu.Unlock()
	for _, d := range []string{"a", "a/b", "a/b/c"} {
		if !dst.dirs[d] {
			t.Errorf("dir %s not created (dirs=%v)", d, dst.dirs)
		}
	}
	if len(dst.uploads) != 1 || dst.uploads[0] != "a/b/c/f.txt" {
		t.Errorf("uploads=%v, want [a/b/c/f.txt]", dst.uploads)
	}
}

// Drime's file_hash is client-declared, not server-verified:
// even a matching declared hash must not 秒传 — the file
// really uploads.
func TestUploadDrimeDeclaredHashNotInstant(t *testing.T) {
	src := t.TempDir()
	body := "declared-hash-body"
	writeTestFile(t, filepath.Join(src, "f.bin"), body)
	fake := &instantFakeProvider{nodes: map[string]domain.Node{
		"f.bin": {
			Ref: "f.bin", Name: "f.bin", Size: int64(len(body)),
			Hash: hashHex("sha256", body), HashKind: "sha256",
		},
	}}
	a := newTestApp(t)
	startTestWorker(t, a)
	a.mounts["m-drime"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-drime", DisplayName: "Drime盘", Provider: domain.ProviderDrime, Status: domain.MountOK},
		Provider: fake,
	}
	res, err := a.UploadFiles(context.Background(), "m-drime", "", []string{filepath.Join(src, "f.bin")})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted || tr.Instant {
			t.Fatalf("status %q instant %v, want completed non-instant (declared hash is not proof)", tr.Status, tr.Instant)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.uploads) != 1 {
		t.Fatalf("Upload called %v, want exactly one real upload", fake.uploads)
	}
}

// The instant target is rechecked after the local hash: if it
// was deleted or replaced while hashing, 秒传 must not report
// completed — the file really uploads.
func TestUploadInstantRechecksTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(f *strictParentProvider)
	}{
		{"deleted", func(f *strictParentProvider) { delete(f.nodes, "f.bin") }},
		{"replaced", func(f *strictParentProvider) {
			n := f.nodes["f.bin"]
			n.Hash = hashHex("md5", "someone-elses-bytes")
			f.nodes["f.bin"] = n
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			body := "recheck-body"
			writeTestFile(t, filepath.Join(src, "f.bin"), body)
			fake := newStrictParentProvider()
			fake.nodes["f.bin"] = domain.Node{
				Ref: "f.bin", Name: "f.bin", Size: int64(len(body)),
				Hash: hashHex("md5", body), HashKind: "md5",
			}
			// Second Stat is the post-hash recheck: mutate then.
			fake.onStat = func(call int, ref string) {
				if call == 2 {
					tc.mutate(fake)
				}
			}
			a := newTestApp(t)
			startTestWorker(t, a)
			a.mounts["m-recheck"] = MountHandle{
				Mount:    &domain.Mount{ID: "m-recheck", DisplayName: "盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
				Provider: fake,
			}
			res, err := a.UploadFiles(context.Background(), "m-recheck", "", []string{filepath.Join(src, "f.bin")})
			if err != nil {
				t.Fatal(err)
			}
			done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
			for _, tr := range done {
				if tr.Status != domain.TransferCompleted || tr.Instant {
					t.Fatalf("status %q instant %v, want completed non-instant after target %s", tr.Status, tr.Instant, tc.name)
				}
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if len(fake.uploads) != 1 {
				t.Fatalf("Upload called %v, want one real upload", fake.uploads)
			}
		})
	}
}

// Cancelling during the instant check's local hash ends the
// transfer cancelled: no instant completion, no real upload.
func TestUploadInstantHashCancellable(t *testing.T) {
	src := t.TempDir()
	body := strings.Repeat("x", 1<<20)
	local := filepath.Join(src, "big.bin")
	writeTestFile(t, local, body)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hashLocalFileCtx(ctx, local, "md5"); !errors.Is(err, context.Canceled) {
		t.Fatalf("hashLocalFileCtx cancelled err=%v, want context.Canceled", err)
	}

	fake := newStrictParentProvider()
	fake.nodes["big.bin"] = domain.Node{
		Ref: "big.bin", Name: "big.bin", Size: int64(len(body)),
		Hash: hashHex("md5", body), HashKind: "md5",
	}
	a := newTestApp(t)
	a.mounts["m-cancel"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-cancel", DisplayName: "盘", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: fake,
	}
	tr := &domain.Transfer{
		Kind: domain.TransferUpload, SrcMount: domain.LocalMountID, SrcRef: local,
		DstMount: "m-cancel", DstRef: "big.bin", Size: int64(len(body)),
	}
	err := a.executeUpload(ctx, tr, func(done, speedBps int64) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("executeUpload cancelled err=%v, want context.Canceled", err)
	}
	if tr.Instant {
		t.Fatal("cancelled transfer marked Instant")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.uploads) != 0 {
		t.Fatalf("Upload called %v for a cancelled transfer", fake.uploads)
	}
}
