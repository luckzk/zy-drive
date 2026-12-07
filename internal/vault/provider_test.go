// SPDX-License-Identifier: MPL-2.0
package vault

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// memFS is an in-memory path-style provider standing in for a
// cloud mount.
type memFS struct {
	files map[string][]byte
	dirs  map[string]bool
}

func newMemFS() *memFS {
	return &memFS{files: map[string][]byte{}, dirs: map[string]bool{"": true}}
}

func cleanRef(ref string) string { return strings.Trim(ref, "/") }

func (m *memFS) node(ref string) domain.Node {
	name := ref
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		name = ref[i+1:]
	}
	n := domain.Node{Ref: ref, Path: "/" + ref, Name: name, Size: -1, ModTime: time.Unix(1700000000, 0)}
	if data, ok := m.files[ref]; ok {
		n.Size = int64(len(data))
	} else {
		n.IsDir = true
	}
	return n
}

func (m *memFS) List(ctx context.Context, ref string) ([]domain.Node, error) {
	ref = cleanRef(ref)
	if !m.dirs[ref] {
		return nil, fmt.Errorf("mem: no such dir %q: %w", ref, storage.ErrNotFound)
	}
	var out []domain.Node
	for d := range m.dirs {
		if d != ref && parentOf(d) == ref {
			out = append(out, m.node(d))
		}
	}
	for f := range m.files {
		if parentOf(f) == ref {
			out = append(out, m.node(f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func parentOf(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i]
	}
	return ""
}

func (m *memFS) Stat(ctx context.Context, ref string) (domain.Node, error) {
	ref = cleanRef(ref)
	if _, ok := m.files[ref]; ok || m.dirs[ref] {
		return m.node(ref), nil
	}
	return domain.Node{}, fmt.Errorf("mem: no such %q: %w", ref, storage.ErrNotFound)
}

func (m *memFS) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	data, ok := m.files[cleanRef(ref)]
	if !ok {
		return nil, fmt.Errorf("mem: no such file %q: %w", ref, storage.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *memFS) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	data, ok := m.files[cleanRef(ref)]
	if !ok {
		return nil, fmt.Errorf("mem: no such file %q: %w", ref, storage.ErrNotFound)
	}
	if offset < 0 || offset >= int64(len(data)) {
		return nil, fmt.Errorf("mem: offset out of range")
	}
	end := offset + length
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	return io.NopCloser(bytes.NewReader(data[offset:end])), nil
}

func (m *memFS) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	ref = cleanRef(ref)
	data, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	if size >= 0 && int64(len(data)) != size {
		return domain.Node{}, fmt.Errorf("mem: size mismatch %d != %d", len(data), size)
	}
	m.mkdirAll(parentOf(ref))
	m.files[ref] = data
	return m.node(ref), nil
}

func (m *memFS) mkdirAll(ref string) {
	for ref != "" {
		m.dirs[ref] = true
		ref = parentOf(ref)
	}
}

func (m *memFS) Mkdir(ctx context.Context, ref string) error {
	m.mkdirAll(cleanRef(ref))
	return nil
}

func (m *memFS) Rename(ctx context.Context, src, dst string) error {
	src, dst = cleanRef(src), cleanRef(dst)
	if data, ok := m.files[src]; ok {
		m.mkdirAll(parentOf(dst))
		m.files[dst] = data
		delete(m.files, src)
		return nil
	}
	if m.dirs[src] {
		m.mkdirAll(parentOf(dst))
		for d := range m.dirs {
			if d == src || strings.HasPrefix(d, src+"/") {
				m.dirs[dst+strings.TrimPrefix(d, src)] = true
				delete(m.dirs, d)
			}
		}
		for f, data := range m.files {
			if strings.HasPrefix(f, src+"/") {
				m.files[dst+strings.TrimPrefix(f, src)] = data
				delete(m.files, f)
			}
		}
		return nil
	}
	return fmt.Errorf("mem: no such %q: %w", src, storage.ErrNotFound)
}

func (m *memFS) Delete(ctx context.Context, ref string) error {
	ref = cleanRef(ref)
	if _, ok := m.files[ref]; ok {
		delete(m.files, ref)
		return nil
	}
	if m.dirs[ref] && ref != "" {
		for d := range m.dirs {
			if d == ref || strings.HasPrefix(d, ref+"/") {
				delete(m.dirs, d)
			}
		}
		for f := range m.files {
			if strings.HasPrefix(f, ref+"/") {
				delete(m.files, f)
			}
		}
		return nil
	}
	return fmt.Errorf("mem: no such %q: %w", ref, storage.ErrNotFound)
}

func (m *memFS) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsShare: true, SupportsSearch: true, SupportsVersions: true,
		SupportsServerSideCopy: true, SupportsResumableUpload: true,
		SupportsThumbnail: true, SupportsDelta: true,
	}
}

var (
	_ storage.Provider     = (*memFS)(nil)
	_ storage.RangedReader = (*memFS)(nil)
)

// noRangeFS hides OpenReadRange to exercise the fallback path.
type noRangeFS struct{ storage.Provider }

func newTestVaultProvider(t *testing.T, under storage.Provider) (*Provider, *memFS) {
	t.Helper()
	fs, _ := under.(*memFS)
	if fs == nil {
		fs = under.(noRangeFS).Provider.(*memFS)
	}
	cfg, master, _, err := NewVault("passphrase-123")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := cfg.Marshal()
	fs.mkdirAll("vault")
	fs.files["vault/"+ConfigName] = data
	rootDirID, _ := cfg.RootDirIDBytes()
	p, err := NewProvider(under, "vault", master, rootDirID)
	if err != nil {
		t.Fatal(err)
	}
	return p, fs
}

func TestProviderFlow(t *testing.T) {
	ctx := context.Background()
	p, fs := newTestVaultProvider(t, newMemFS())

	// Upload + list: plaintext names/sizes, markers filtered.
	content := bytes.Repeat([]byte("hello vault "), 10000) // > 64 KiB
	node, err := p.Upload(ctx, "a.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if node.Ref != "a.txt" || node.Name != "a.txt" || node.Size != int64(len(content)) {
		t.Fatalf("upload node %+v", node)
	}
	if err := p.Mkdir(ctx, "子文件夹"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := p.Mkdir(ctx, "子文件夹"); err == nil {
		t.Fatalf("duplicate Mkdir accepted")
	}
	if _, err := p.Upload(ctx, "子文件夹/b.bin", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("Upload nested: %v", err)
	}
	// A foreign plaintext file in the vault folder is skipped.
	fs.files["vault/.DS_Store"] = []byte("junk")

	children, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	names := map[string]domain.Node{}
	for _, c := range children {
		names[c.Name] = c
	}
	if len(children) != 2 || names["a.txt"].Size != int64(len(content)) || !names["子文件夹"].IsDir {
		t.Fatalf("root listing %+v", children)
	}
	// Nothing plaintext leaks to the underlying store.
	for ref := range fs.files {
		if strings.Contains(ref, "a.txt") || strings.Contains(ref, "子文件夹") {
			t.Fatalf("plaintext name leaked: %s", ref)
		}
	}

	// Download decrypts byte-identical.
	rc, err := p.OpenRead(ctx, "子文件夹/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("OpenRead mismatch err %v", err)
	}
	// Ranged read.
	rc, err = p.OpenReadRange(ctx, "a.txt", 100000, 5000)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content[100000:105000]) {
		t.Fatalf("OpenReadRange mismatch err %v", err)
	}
	if _, err := p.OpenReadRange(ctx, "a.txt", int64(len(content)), 1); err == nil {
		t.Fatalf("range past EOF accepted")
	}
	// Stat.
	st, err := p.Stat(ctx, "a.txt")
	if err != nil || st.Size != int64(len(content)) || st.Path != "/a.txt" {
		t.Fatalf("Stat %+v, %v", st, err)
	}
	if st, err := p.Stat(ctx, ""); err != nil || !st.IsDir {
		t.Fatalf("Stat root %+v, %v", st, err)
	}

	// Same-dir rename, then cross-dir move (name re-encrypted).
	if err := p.Rename(ctx, "a.txt", "改名.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := p.Rename(ctx, "改名.txt", "子文件夹/moved.txt"); err != nil {
		t.Fatalf("cross-dir Rename: %v", err)
	}
	children, err = p.List(ctx, "子文件夹")
	if err != nil || len(children) != 2 {
		t.Fatalf("List subdir %+v, %v", children, err)
	}
	rc, err = p.OpenRead(ctx, "子文件夹/moved.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, content) {
		t.Fatalf("moved file content mismatch")
	}
	// Directory rename keeps children readable (dir ID stable).
	if err := p.Rename(ctx, "子文件夹", "新名字"); err != nil {
		t.Fatalf("dir Rename: %v", err)
	}
	children, err = p.List(ctx, "新名字")
	if err != nil || len(children) != 2 {
		t.Fatalf("List renamed dir %+v, %v", children, err)
	}
	if err := p.Rename(ctx, "新名字", "新名字/inner"); err == nil {
		t.Fatalf("move into itself accepted")
	}

	// Delete.
	if err := p.Delete(ctx, "新名字/moved.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.Stat(ctx, "新名字/moved.txt"); err == nil {
		t.Fatalf("deleted file still stats")
	}
	if err := p.Delete(ctx, ""); err == nil {
		t.Fatalf("delete root accepted")
	}

	// Caps: write caps follow underlying, plaintext-needing caps off.
	caps := p.Caps()
	if !caps.CanMkdir || !caps.CanRename || !caps.CanDelete || !caps.DeleteToTrash {
		t.Fatalf("caps write side %+v", caps)
	}
	if caps.SupportsShare || caps.SupportsSearch || caps.SupportsVersions ||
		caps.SupportsServerSideCopy || caps.SupportsResumableUpload ||
		caps.SupportsThumbnail || caps.SupportsDelta || caps.SupportsShareList ||
		caps.SupportsRevokeShare || caps.SupportsTrashList {
		t.Fatalf("caps should be off: %+v", caps)
	}
}

func TestProviderRangeFallbackNoRangedReader(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestVaultProvider(t, noRangeFS{newMemFS()})
	content := bytes.Repeat([]byte("0123456789"), 30000)
	if _, err := p.Upload(ctx, "big.bin", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	rc, err := p.OpenReadRange(ctx, "big.bin", 200000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content[200000:201000]) {
		t.Fatalf("fallback range mismatch err %v", err)
	}
}

func TestProviderLocked(t *testing.T) {
	ctx := context.Background()
	p, err := NewProvider(newMemFS(), "vault", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.List(ctx, ""); err != ErrLocked {
		t.Fatalf("locked List err = %v", err)
	}
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("x"), 1); err != ErrLocked {
		t.Fatalf("locked Upload err = %v", err)
	}
	if err := p.Mkdir(ctx, "d"); err != ErrLocked {
		t.Fatalf("locked Mkdir err = %v", err)
	}
	_ = p.Caps() // must not panic while locked
}
