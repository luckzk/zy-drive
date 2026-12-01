// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// failingReader yields its data once, then fails every further Read
// with err — a source that dies mid-body, like a download timing out
// halfway through a large file.
type failingReader struct {
	data []byte
	err  error
	done bool
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(p, r.data), nil
}

func (r *failingReader) Close() error { return nil }

// failingReadProvider is a mockProvider whose OpenRead dies mid-body
// for one path.
type failingReadProvider struct {
	*mockProvider
	failPath string
	failErr  error
}

func (m *failingReadProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	if ref == m.failPath {
		return &failingReader{data: []byte("x"), err: m.failErr}, nil
	}
	return m.mockProvider.OpenRead(ctx, ref)
}

// wrappingUploadProvider is a mockProvider whose Upload wraps a body
// read error as its own failure — the shape of a real uploader
// (onedrive sessionUploadAttempt) reporting a pipe read error as an
// Upload error.
type wrappingUploadProvider struct {
	*mockProvider
}

func (m *wrappingUploadProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, fmt.Errorf("fake-dst Upload: %w", err)
	}
	return m.mockProvider.Upload(ctx, ref, bytes.NewReader(b), size)
}

// TestCopyFileAttributesSourceReadErrors (v0.47.0): when the source
// dies mid-body, the run must report the source read error — not
// the destination Upload error the pipe error surfaces as (v0.46.0:
// a Drime download timeout was reported as onedrive.Upload, and the
// first step of that investigation chased the wrong side).
func TestCopyFileAttributesSourceReadErrors(t *testing.T) {
	srcErr := errors.New("source read failed mid-body")
	src := &failingReadProvider{
		mockProvider: newMockProvider(map[string][]byte{"/x.txt": []byte("x")}, 0),
		failPath:     "/x.txt",
		failErr:      srcErr,
	}
	dst := &wrappingUploadProvider{mockProvider: newMockProvider(map[string][]byte{}, 0)}
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), copyPlan("j1", "/x.txt"), src, dst, "src", "dst")
	if err == nil {
		t.Fatalf("Execute succeeded, want the source read error")
	}
	if !strings.Contains(err.Error(), "sync: read /x.txt") {
		t.Fatalf("error = %v, want it attributed to the source read (sync: read ...)", err)
	}
	if !strings.Contains(err.Error(), "source read failed mid-body") {
		t.Fatalf("error = %v, want the source error text", err)
	}
	if strings.Contains(err.Error(), "fake-dst Upload") {
		t.Fatalf("error = %v, want no destination Upload blame", err)
	}
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
}
