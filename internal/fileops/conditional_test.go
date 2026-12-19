// SPDX-License-Identifier: MPL-2.0
package fileops

// A conditional write whose target vanished remotely
// (OneDrive: resolve 404s before the If-Match PUT) is the
// same conflict as a version mismatch: the local version
// lands as a conflict copy, never a silent resurrection
// under the original name and never a bare not-found task
// failure (plan §10 matrix).

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type condGoneProvider struct {
	uploaded map[string][]byte
}

func (p *condGoneProvider) Caps() domain.Caps {
	return domain.Caps{SupportsConditionalWrite: true, IDBased: true}
}
func (p *condGoneProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, nil
}
func (p *condGoneProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	return domain.Node{}, fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound)
}
func (p *condGoneProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}
func (p *condGoneProvider) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, _ := io.ReadAll(r)
	if p.uploaded == nil {
		p.uploaded = map[string][]byte{}
	}
	p.uploaded[ref] = data
	return domain.Node{Ref: ref, StableID: "copy-id", Name: ref[strings.LastIndex(ref, "/")+1:]}, nil
}
func (p *condGoneProvider) UploadConditional(_ context.Context, ref string, _ io.Reader, _ int64, _ string) (domain.Node, error) {
	return domain.Node{}, fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound)
}
func (p *condGoneProvider) Mkdir(context.Context, string) error { return nil }
func (p *condGoneProvider) Rename(context.Context, string, string) error {
	return nil
}
func (p *condGoneProvider) Delete(context.Context, string) error { return nil }

func TestUploadConditionalTargetGoneConflictCopy(t *testing.T) {
	prov := &condGoneProvider{}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	local := filepath.Join(t.TempDir(), "staged.txt")
	if err := os.WriteFile(local, []byte("local edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := svc.UploadFile(context.Background(), "mnt-1", "新夹/笔记.txt", local, 10,
		UploadOpts{BaseVersion: "etag-base", BaseHash: "0000", HashKind: "sha1"})
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if !res.ConflictCopy {
		t.Fatalf("result = %+v, want conflict copy", res)
	}
	if _, ok := prov.uploaded["新夹/笔记.txt"]; ok {
		t.Fatal("uploaded under original name (silent resurrection)")
	}
	found := false
	for ref := range prov.uploaded {
		if strings.HasPrefix(ref, "新夹/") && strings.Contains(ref, "conflict copy") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no conflict copy uploaded: %v", prov.uploaded)
	}
}
