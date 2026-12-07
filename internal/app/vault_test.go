// SPDX-License-Identifier: MPL-2.0
package app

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

// vaultMemFS is a full in-memory path-style provider (the
// existing memProvider only implements Stat/OpenRead, which the
// vault flow outgrows).
type vaultMemFS struct {
	files map[string][]byte
	dirs  map[string]bool
}

func newVaultMemFS() *vaultMemFS {
	return &vaultMemFS{files: map[string][]byte{}, dirs: map[string]bool{"": true}}
}

func vaultMemClean(ref string) string { return strings.Trim(ref, "/") }

func vaultMemParent(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i]
	}
	return ""
}

func (m *vaultMemFS) node(ref string) domain.Node {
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

func (m *vaultMemFS) List(ctx context.Context, ref string) ([]domain.Node, error) {
	ref = vaultMemClean(ref)
	if !m.dirs[ref] {
		return nil, fmt.Errorf("mem: no such dir %q: %w", ref, storage.ErrNotFound)
	}
	var out []domain.Node
	for d := range m.dirs {
		if d != ref && vaultMemParent(d) == ref {
			out = append(out, m.node(d))
		}
	}
	for f := range m.files {
		if vaultMemParent(f) == ref {
			out = append(out, m.node(f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *vaultMemFS) Stat(ctx context.Context, ref string) (domain.Node, error) {
	ref = vaultMemClean(ref)
	if _, ok := m.files[ref]; ok || m.dirs[ref] {
		return m.node(ref), nil
	}
	return domain.Node{}, fmt.Errorf("mem: no such %q: %w", ref, storage.ErrNotFound)
}

func (m *vaultMemFS) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	data, ok := m.files[vaultMemClean(ref)]
	if !ok {
		return nil, fmt.Errorf("mem: no such file %q: %w", ref, storage.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *vaultMemFS) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	data, ok := m.files[vaultMemClean(ref)]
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

func (m *vaultMemFS) mkdirAll(ref string) {
	for ref != "" {
		m.dirs[ref] = true
		ref = vaultMemParent(ref)
	}
}

func (m *vaultMemFS) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	ref = vaultMemClean(ref)
	data, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	m.mkdirAll(vaultMemParent(ref))
	m.files[ref] = data
	return m.node(ref), nil
}

func (m *vaultMemFS) Mkdir(ctx context.Context, ref string) error {
	m.mkdirAll(vaultMemClean(ref))
	return nil
}

func (m *vaultMemFS) Rename(ctx context.Context, src, dst string) error {
	src, dst = vaultMemClean(src), vaultMemClean(dst)
	if data, ok := m.files[src]; ok {
		m.mkdirAll(vaultMemParent(dst))
		m.files[dst] = data
		delete(m.files, src)
		return nil
	}
	if m.dirs[src] {
		m.mkdirAll(vaultMemParent(dst))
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

func (m *vaultMemFS) Delete(ctx context.Context, ref string) error {
	ref = vaultMemClean(ref)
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

func (m *vaultMemFS) Caps() domain.Caps {
	return domain.Caps{CanMkdir: true, CanRename: true, CanDelete: true, SupportsShare: true}
}

var _ storage.Provider = (*vaultMemFS)(nil)

func setupVaultApp(t *testing.T) (*App, *vaultMemFS) {
	t.Helper()
	a := newTestApp(t)
	fs := newVaultMemFS()
	a.setHandle("m1", MountHandle{
		Mount:    &domain.Mount{ID: "m1", DisplayName: "测试盘", Provider: domain.ProviderS3, Status: domain.MountOK},
		Provider: fs,
	})
	return a, fs
}

func TestVaultFullFlow(t *testing.T) {
	ctx := context.Background()
	a, fs := setupVaultApp(t)

	// Short passphrase and unknown mount are rejected.
	if _, err := a.CreateVault(ctx, CreateVaultInput{MountID: "m1", FolderName: "v", Passphrase: "short"}); err == nil {
		t.Fatalf("short passphrase accepted")
	}
	if _, err := a.CreateVault(ctx, CreateVaultInput{MountID: "nope", FolderName: "v", Passphrase: "long enough"}); err == nil {
		t.Fatalf("unknown mount accepted")
	}

	res, err := a.CreateVault(ctx, CreateVaultInput{
		MountID: "m1", ParentPath: "backups", FolderName: "myvault", Passphrase: "passphrase-123",
	})
	if err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	if res.RecoveryCode == "" || res.Vault == nil || !res.Vault.Unlocked {
		t.Fatalf("create result %+v", res)
	}
	if res.Vault.MountName != "测试盘" || res.Vault.Path != "backups/myvault" {
		t.Fatalf("vault info %+v", res.Vault)
	}
	id := res.Vault.ID
	if _, ok := fs.files["backups/myvault/zy-vault.json"]; !ok {
		t.Fatalf("zy-vault.json not written; files %v", fs.files)
	}
	// Duplicate and nested creation are rejected.
	if _, err := a.CreateVault(ctx, CreateVaultInput{MountID: "m1", ParentPath: "backups", FolderName: "myvault", Passphrase: "passphrase-123"}); err == nil {
		t.Fatalf("duplicate vault accepted")
	}
	if _, err := a.CreateVault(ctx, CreateVaultInput{MountID: "m1", ParentPath: "backups/myvault", FolderName: "inner", Passphrase: "passphrase-123"}); err == nil {
		t.Fatalf("nested vault accepted")
	}
	if _, err := a.AddExistingVault(ctx, AddExistingVaultInput{MountID: "m1", Path: "backups/myvault"}); err == nil {
		t.Fatalf("duplicate AddExistingVault accepted")
	}
	if _, err := a.AddExistingVault(ctx, AddExistingVaultInput{MountID: "m1", Path: "backups"}); err == nil {
		t.Fatalf("non-vault folder accepted as existing vault")
	}

	// Synthetic mount resolves and browses as plaintext.
	mount, err := a.MountByID("vault:" + id)
	if err != nil || mount.DisplayName != "myvault" || mount.RootRef != "" || mount.Caps.SupportsShare {
		t.Fatalf("MountByID %+v, %v", mount, err)
	}
	p, err := a.ProviderFor("vault:" + id)
	if err != nil {
		t.Fatalf("ProviderFor: %v", err)
	}
	content := bytes.Repeat([]byte("vault-content-"), 10000)
	if _, err := p.Upload(ctx, "hello.txt", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("vault Upload: %v", err)
	}
	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("vault Mkdir: %v", err)
	}
	children, err := p.List(ctx, "")
	if err != nil || len(children) != 2 {
		t.Fatalf("vault List %+v, %v", children, err)
	}
	rc, err := p.OpenRead(ctx, "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("vault download mismatch err %v", err)
	}
	rr, ok := p.(storage.RangedReader)
	if !ok {
		t.Fatalf("vault provider is not a RangedReader")
	}
	rc, err = rr.OpenReadRange(ctx, "hello.txt", 50000, 4000)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content[50000:54000]) {
		t.Fatalf("vault range mismatch err %v", err)
	}
	if err := p.Rename(ctx, "hello.txt", "docs/moved.txt"); err != nil {
		t.Fatalf("vault cross-dir rename: %v", err)
	}
	if err := p.Delete(ctx, "docs/moved.txt"); err != nil {
		t.Fatalf("vault Delete: %v", err)
	}

	// Lock: ProviderFor refuses with the exact prompt.
	if err := a.LockVault(id); err != nil {
		t.Fatalf("LockVault: %v", err)
	}
	if _, err := a.ProviderFor("vault:" + id); err == nil || err.Error() != "保险库已锁定，请先解锁" {
		t.Fatalf("locked ProviderFor err = %v", err)
	}
	if infos := a.ListVaults(); len(infos) != 1 || infos[0].Unlocked {
		t.Fatalf("ListVaults after lock %+v", infos)
	}
	// Wrong passphrase, then recovery-code unlock.
	if err := a.UnlockVault(ctx, id, "wrong passphrase", false); err == nil || !strings.Contains(err.Error(), "口令不正确") {
		t.Fatalf("wrong passphrase err = %v", err)
	}
	if err := a.UnlockVault(ctx, id, res.RecoveryCode, true); err != nil {
		t.Fatalf("recovery unlock: %v", err)
	}
	if _, err := a.ProviderFor("vault:" + id); err != nil {
		t.Fatalf("ProviderFor after recovery unlock: %v", err)
	}

	// Change passphrase + regenerate recovery code.
	if err := a.ChangeVaultPassphrase(ctx, id, "wrong passphrase", "new passphrase 456"); err == nil {
		t.Fatalf("change with wrong old passphrase accepted")
	}
	if err := a.ChangeVaultPassphrase(ctx, id, "passphrase-123", "new passphrase 456"); err != nil {
		t.Fatalf("ChangeVaultPassphrase: %v", err)
	}
	newCode, err := a.RegenerateVaultRecoveryCode(ctx, id, "new passphrase 456")
	if err != nil || newCode == "" || newCode == res.RecoveryCode {
		t.Fatalf("RegenerateVaultRecoveryCode = %q, %v", newCode, err)
	}
	if err := a.LockVault(id); err != nil {
		t.Fatal(err)
	}
	if err := a.UnlockVault(ctx, id, res.RecoveryCode, true); err == nil {
		t.Fatalf("old recovery code still works")
	}
	if err := a.UnlockVault(ctx, id, "new passphrase 456", false); err != nil {
		t.Fatalf("unlock with new passphrase: %v", err)
	}

	// Remove only unregisters; re-adding the same folder works.
	if err := a.RemoveVault(id); err != nil {
		t.Fatalf("RemoveVault: %v", err)
	}
	if infos := a.ListVaults(); len(infos) != 0 {
		t.Fatalf("ListVaults after remove %+v", infos)
	}
	if _, ok := fs.files["backups/myvault/zy-vault.json"]; !ok {
		t.Fatalf("RemoveVault touched cloud files")
	}
	info, err := a.AddExistingVault(ctx, AddExistingVaultInput{MountID: "m1", Path: "backups/myvault"})
	if err != nil {
		t.Fatalf("AddExistingVault: %v", err)
	}
	if info.Name != "myvault" || info.Unlocked {
		t.Fatalf("re-added vault %+v", info)
	}
	if err := a.UnlockVault(ctx, info.ID, newCode, true); err != nil {
		t.Fatalf("unlock re-added vault with new recovery code: %v", err)
	}
}

func TestVaultCreateInNonEmptyFolderRejected(t *testing.T) {
	ctx := context.Background()
	a, fs := setupVaultApp(t)
	fs.mkdirAll("occupied")
	fs.files["occupied/plain.txt"] = []byte("hi")
	if _, err := a.CreateVault(ctx, CreateVaultInput{
		MountID: "m1", ParentPath: "", FolderName: "occupied", Passphrase: "passphrase-123",
	}); err == nil {
		t.Fatalf("vault in non-empty folder accepted")
	}
	// Existing empty folder is fine.
	fs.mkdirAll("empty")
	if _, err := a.CreateVault(ctx, CreateVaultInput{
		MountID: "m1", ParentPath: "", FolderName: "empty", Passphrase: "passphrase-123",
	}); err != nil {
		t.Fatalf("vault in empty folder: %v", err)
	}
}
