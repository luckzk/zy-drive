// SPDX-License-Identifier: MPL-2.0
package fileops

// Conflict-copy preservation (2026-12-29 audit batch):
// timestamped + sequence-numbered names so a second
// conflict never overwrites the first preserved copy, and
// ForceConflictCopy for the cloud-deleted-then-locally-
// edited save (tombstoned item row).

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
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type conflictProvider struct {
	files map[string][]byte
}

func (p *conflictProvider) Caps() domain.Caps { return domain.Caps{} }
func (p *conflictProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, nil
}
func (p *conflictProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	b, ok := p.files[ref]
	if !ok {
		return domain.Node{}, fmt.Errorf("mock: no such file %s: %w", ref, storage.ErrNotFound)
	}
	return domain.Node{Ref: ref, Name: ref[strings.LastIndex(ref, "/")+1:],
		Size: int64(len(b)), Version: "v-" + ref}, nil
}
func (p *conflictProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}
func (p *conflictProvider) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, _ := io.ReadAll(r)
	if p.files == nil {
		p.files = map[string][]byte{}
	}
	p.files[ref] = data
	return domain.Node{Ref: ref, StableID: "id-" + ref,
		Name: ref[strings.LastIndex(ref, "/")+1:], Size: int64(len(data))}, nil
}
func (p *conflictProvider) Mkdir(context.Context, string) error { return nil }
func (p *conflictProvider) Rename(context.Context, string, string) error {
	return nil
}
func (p *conflictProvider) Delete(context.Context, string) error { return nil }

func stageConflictLocal(t *testing.T, content string) string {
	t.Helper()
	local := filepath.Join(t.TempDir(), "staged.txt")
	if err := os.WriteFile(local, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return local
}

// A taken conflict-copy name (same second) increments the
// sequence instead of overwriting the preserved copy.
func TestUploadConflictCopySequenceSkipsTakenName(t *testing.T) {
	prov := &conflictProvider{files: map[string][]byte{
		"docs/a.txt": []byte("remote-newer"),
	}}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	// Pre-place copies under every name the next second
	// could pick, so the sequence path is exercised
	// deterministically.
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(time.Second)} {
		prov.files[ConflictCopyRef("docs/a.txt", at)] = []byte("preserved-1")
		prov.files[ConflictCopyRefN("docs/a.txt", at, 2)] = []byte("preserved-2")
	}
	local := stageConflictLocal(t, "local edit")
	res, err := svc.UploadFile(context.Background(), "mnt-1", "docs/a.txt", local, 10,
		UploadOpts{BaseVersion: "v-old", BaseHash: "0000", HashKind: "sha1"})
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if !res.ConflictCopy {
		t.Fatalf("result = %+v, want conflict copy", res)
	}
	if got := string(prov.files["docs/a.txt"]); got != "remote-newer" {
		t.Fatalf("remote original overwritten: %q", got)
	}
	found := ""
	for ref, data := range prov.files {
		if strings.Contains(ref, "conflict copy") && string(data) == "local edit" {
			found = ref
		}
		if string(data) == "preserved-1" || string(data) == "preserved-2" {
			continue
		}
	}
	if !strings.Contains(found, " 3)") {
		t.Fatalf("new copy landed at %q, want sequence 3 (files: %v)", found, prov.files)
	}
	preserved := 0
	for _, data := range prov.files {
		if strings.HasPrefix(string(data), "preserved-") {
			preserved++
		}
	}
	if preserved != 4 {
		t.Fatalf("earlier preserved copies overwritten: %v", prov.files)
	}
}

// Cloud deleted (tombstoned) + local edit: preserved as a
// conflict copy even though the remote is simply gone and
// there is no base version to compare.
func TestUploadForceConflictCopyAfterRemoteDelete(t *testing.T) {
	prov := &conflictProvider{files: map[string][]byte{}}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	local := stageConflictLocal(t, "edit after delete")
	res, err := svc.UploadFile(context.Background(), "mnt-1", "docs/a.txt", local, 17,
		UploadOpts{ForceConflictCopy: true})
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if !res.ConflictCopy {
		t.Fatalf("result = %+v, want conflict copy", res)
	}
	if _, ok := prov.files["docs/a.txt"]; ok {
		t.Fatal("resurrected under the original name")
	}
	found := false
	for ref, data := range prov.files {
		if strings.Contains(ref, "conflict copy") && string(data) == "edit after delete" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no conflict copy preserved: %v", prov.files)
	}
}

// Cloud deleted + content provably unchanged: nothing to
// preserve, the delete stands, no copy is created.
func TestUploadForceConflictCopyUnchangedSkips(t *testing.T) {
	prov := &conflictProvider{files: map[string][]byte{}}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	content := []byte("same content")
	sum := sha1.Sum(content)
	local := stageConflictLocal(t, string(content))
	res, err := svc.UploadFile(context.Background(), "mnt-1", "docs/a.txt", local,
		int64(len(content)),
		UploadOpts{BaseHash: hex.EncodeToString(sum[:]), HashKind: "sha1",
			ForceConflictCopy: true})
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if !res.Skipped || res.ConflictCopy {
		t.Fatalf("result = %+v, want skipped, no copy", res)
	}
	if len(prov.files) != 0 {
		t.Fatalf("unchanged tombstoned file recreated: %v", prov.files)
	}
}
