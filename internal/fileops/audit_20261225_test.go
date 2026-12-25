// SPDX-License-Identifier: MPL-2.0
package fileops

// Adjacent-surface audit 2026-12-25: transient Stat
// failures must not fall through to a plain overwrite,
// and uploads must report byte progress while running
// (the FP stall guards key off it).

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type statFailProvider struct {
	uploaded map[string][]byte
	statErr  error
}

func (p *statFailProvider) Caps() domain.Caps { return domain.Caps{IDBased: true} }
func (p *statFailProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, nil
}
func (p *statFailProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{}, p.statErr
}
func (p *statFailProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return nil, p.statErr
}
func (p *statFailProvider) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, _ := io.ReadAll(r)
	if p.uploaded == nil {
		p.uploaded = map[string][]byte{}
	}
	p.uploaded[ref] = data
	return domain.Node{Ref: ref, StableID: "id-" + ref,
		Name: ref[strings.LastIndex(ref, "/")+1:], Size: int64(len(data))}, nil
}
func (p *statFailProvider) Mkdir(context.Context, string) error { return nil }
func (p *statFailProvider) Rename(context.Context, string, string) error {
	return nil
}
func (p *statFailProvider) Delete(context.Context, string) error { return nil }

func stageLocal(t *testing.T, content []byte) string {
	t.Helper()
	local := filepath.Join(t.TempDir(), "staged.txt")
	if err := os.WriteFile(local, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return local
}

// Local edit + transient Stat failure on the base-compare
// path: fail, never plain-overwrite a possibly-changed
// remote.
func TestUploadStatTransientFailureNoOverwrite(t *testing.T) {
	prov := &statFailProvider{statErr: fmt.Errorf("onedrive: 503 service unavailable")}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	local := stageLocal(t, []byte("local edit"))
	_, err := svc.UploadFile(context.Background(), "mnt-1", "docs/a.txt", local, 10,
		UploadOpts{BaseVersion: "v1", BaseHash: "0000", HashKind: "sha1"})
	if err == nil {
		t.Fatal("want error on transient Stat failure")
	}
	if len(prov.uploaded) != 0 {
		t.Fatalf("uploaded despite unverifiable remote: %v", prov.uploaded)
	}
}

// Unchanged content (hash skip) + transient Stat failure:
// nothing to upload; fail instead of re-uploading stale
// bytes over a possibly-changed remote.
func TestUploadHashSkipStatTransientFailure(t *testing.T) {
	content := []byte("same content")
	sum := sha1.Sum(content)
	prov := &statFailProvider{statErr: fmt.Errorf("drive: 429 rate limit")}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	local := stageLocal(t, content)
	_, err := svc.UploadFile(context.Background(), "mnt-1", "docs/a.txt", local,
		int64(len(content)),
		UploadOpts{BaseVersion: "v1", BaseHash: hex.EncodeToString(sum[:]), HashKind: "sha1"})
	if err == nil {
		t.Fatal("want error on transient Stat failure")
	}
	if len(prov.uploaded) != 0 {
		t.Fatalf("re-uploaded unchanged content: %v", prov.uploaded)
	}
}

// Progress must move during the upload, not only at
// completion: a 1 MiB plain upload reports intermediate
// byte counts.
func TestUploadReportsIntermediateProgress(t *testing.T) {
	prov := &statFailProvider{statErr: fmt.Errorf("mock: 404 not found")}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	content := make([]byte, 1<<20)
	local := stageLocal(t, content)
	var reports []int64
	_, err := svc.UploadFile(context.Background(), "mnt-1", "big.bin", local,
		int64(len(content)),
		UploadOpts{Progress: func(done, _ int64) { reports = append(reports, done) }})
	if err != nil {
		t.Fatal(err)
	}
	intermediate := false
	for _, d := range reports {
		if d > 0 && d < int64(len(content)) {
			intermediate = true
		}
	}
	if !intermediate {
		t.Fatalf("no intermediate progress reports: %v", reports)
	}
	if len(reports) == 0 || reports[len(reports)-1] != int64(len(content)) {
		t.Fatalf("final progress = %v, want %d", reports, len(content))
	}
}
