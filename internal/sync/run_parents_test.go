// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// strictParentProvider mimics an ID-based cloud drive (OneDrive):
// Upload resolves the parent folder first and fails when it does
// not exist, and Mkdir resolves its own parent first — so a
// three-level-missing chain needs mkdir -p, not one Mkdir.
// Mkdir on an already-existing folder is a success (the 409 →
// resolve → nil path). It records every directory it actually
// creates, in order, so tests can prove shallow-first creation.
type strictParentProvider struct {
	mu       sync.Mutex
	files    map[string][]byte
	dirs     map[string]bool // "/" is implicit
	mkdirs   []string
	mkdirErr error // when set, every Mkdir fails (best-effort test)
}

func newStrictParentProvider() *strictParentProvider {
	return &strictParentProvider{files: map[string][]byte{}, dirs: map[string]bool{}}
}

func (m *strictParentProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return nil, nil
}

func (m *strictParentProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ref == "/" || ref == "" || m.dirs[ref] {
		return domain.Node{Path: ref, Ref: ref, IsDir: true}, nil
	}
	if b, ok := m.files[ref]; ok {
		return domain.Node{Path: ref, Ref: ref, Size: int64(len(b))}, nil
	}
	return domain.Node{}, fmt.Errorf("strict: no such file or folder: %s: %w", ref, storage.ErrNotFound)
}

func (m *strictParentProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[ref]
	if !ok {
		return nil, fmt.Errorf("strict: no such file %s: %w", ref, storage.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *strictParentProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// OneDrive's Upload resolves the parent folder first.
	if parent := path.Dir(ref); parent != "" && parent != "." && parent != "/" && !m.dirs[parent] {
		return domain.Node{}, fmt.Errorf("storage: onedrive.Stat: onedrive: no such file or folder: %s: %w", parent, storage.ErrNotFound)
	}
	if m.files == nil {
		m.files = map[string][]byte{}
	}
	m.files[ref] = b
	return domain.Node{Path: ref, Ref: ref, Size: int64(len(b))}, nil
}

func (m *strictParentProvider) Mkdir(ctx context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mkdirErr != nil {
		return m.mkdirErr
	}
	if m.dirs[ref] {
		return nil // already exists is success
	}
	// OneDrive's Mkdir resolves its own parent first.
	if parent := path.Dir(ref); parent != "" && parent != "." && parent != "/" && !m.dirs[parent] {
		return fmt.Errorf("strict: cannot create %s: parent %s does not exist: %w", ref, parent, storage.ErrNotFound)
	}
	if m.dirs == nil {
		m.dirs = map[string]bool{}
	}
	m.dirs[ref] = true
	m.mkdirs = append(m.mkdirs, ref)
	return nil
}

func (m *strictParentProvider) Rename(ctx context.Context, src, dst string) error { return nil }

func (m *strictParentProvider) Delete(ctx context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, ref)
	delete(m.dirs, ref)
	return nil
}

func (m *strictParentProvider) Caps() domain.Caps { return domain.Caps{} }

var _ storage.Provider = (*strictParentProvider)(nil)

// TestRunnerCreatesNestedParentDirs reproduces the 2026-12-01
// Agent failure: 39 uploads into an empty /Drime tree on
// OneDrive failed on the first nested file because the Runner
// never created the destination folders. With the fix the whole
// run completes and the chain is built shallow-first.
func TestRunnerCreatesNestedParentDirs(t *testing.T) {
	srcFiles := map[string][]byte{
		"/Drime/README.md":                      []byte("aaa"),
		"/Drime/android-apks-history/README.md": []byte("bbb"),
		"/Drime/android-apks-history/android-validation-apks-20261119/README.md":     []byte("ccc"),
		"/Drime/android-apks-history/android-validation-apks-20261119/manifest.json": []byte("ddd"),
	}
	src := newMockProvider(srcFiles, 0)
	dst := newStrictParentProvider()
	r := NewRunner(nil, 4, nil)
	plan := copyPlan("j1",
		"/Drime/README.md",
		"/Drime/android-apks-history/README.md",
		"/Drime/android-apks-history/android-validation-apks-20261119/README.md",
		"/Drime/android-apks-history/android-validation-apks-20261119/manifest.json",
	)
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	wantMkdirs := []string{
		"/Drime",
		"/Drime/android-apks-history",
		"/Drime/android-apks-history/android-validation-apks-20261119",
	}
	if got := fmt.Sprintf("%v", dst.mkdirs); got != fmt.Sprintf("%v", wantMkdirs) {
		t.Fatalf("created dirs = %v, want %v (shallow-first)", dst.mkdirs, wantMkdirs)
	}
	for p, want := range srcFiles {
		if got := dst.files[p]; !bytes.Equal(got, want) {
			t.Fatalf("dst %s = %q, want %q", p, got, want)
		}
	}
}

// TestRunnerSkipsExistingParentDirs: when the destination tree
// already exists, the Runner must not issue redundant Mkdir calls
// — the steady-state scheduled run stays at one Stat per
// directory.
func TestRunnerSkipsExistingParentDirs(t *testing.T) {
	src := newMockProvider(map[string][]byte{
		"/Drime/android-apks-history/README.md": []byte("bbb"),
	}, 0)
	dst := newStrictParentProvider()
	dst.dirs["/Drime"] = true
	dst.dirs["/Drime/android-apks-history"] = true
	r := NewRunner(nil, 2, nil)
	plan := copyPlan("j1", "/Drime/android-apks-history/README.md")
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if len(dst.mkdirs) != 0 {
		t.Fatalf("mkdirs = %v, want none (parents already exist)", dst.mkdirs)
	}
}

// TestRunnerParentCreationFailureStillSurfacesFromUpload: the
// ensure step is best-effort — when every Mkdir fails, the run
// must still fail at the Upload with the real copy error, not at
// the ensure step.
func TestRunnerParentCreationFailureStillSurfacesFromUpload(t *testing.T) {
	src := newMockProvider(map[string][]byte{
		"/Drime/android-apks-history/README.md": []byte("bbb"),
	}, 0)
	dst := newStrictParentProvider()
	dst.mkdirErr = fmt.Errorf("strict: mkdir refused")
	r := NewRunner(nil, 2, nil)
	plan := copyPlan("j1", "/Drime/android-apks-history/README.md")
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err == nil {
		t.Fatalf("Execute succeeded, want the copy error from Upload")
	}
	if !strings.Contains(err.Error(), "sync: copy /Drime/android-apks-history/README.md") {
		t.Fatalf("error = %v, want it to surface from Upload (sync: copy ...)", err)
	}
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
}
