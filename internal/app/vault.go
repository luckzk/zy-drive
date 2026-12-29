// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/vault"
)

// End-to-end encrypted vaults (v0.70.0, docs/e2e-vault-design.md).
// A vault is a folder on any mount holding only ciphertext; the
// registry row (cache.vaults) records mount + path, and the
// master key exists only wrapped in the folder's zy-vault.json
// and — while unlocked — in App memory (vaultUnlocked, zeroed on
// lock). An unlocked vault is addressed everywhere else as the
// synthetic mount id "vault:<id>" (ProviderFor / MountByID in
// mounts.go), so browse, preview, player and transfers work on
// it unchanged.

const vaultMountPrefix = "vault:"

// vaultUnlocked is the in-memory unlocked state of one vault.
type vaultUnlocked struct {
	masterKey []byte
	rootDirID []byte
}

// VaultInfo is one registered vault as the sidebar shows it.
type VaultInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MountID   string `json:"mountId"`
	MountName string `json:"mountName"`
	Path      string `json:"path"`
	Unlocked  bool   `json:"unlocked"`
	CreatedAt int64  `json:"createdAt"`
}

// CreateVaultInput creates a vault folder under ParentPath on a
// mount. FolderName is the (plaintext, visible on the cloud)
// folder name and doubles as the vault's display name.
type CreateVaultInput struct {
	MountID    string `json:"mountId"`
	ParentPath string `json:"parentPath"`
	FolderName string `json:"folderName"`
	Passphrase string `json:"passphrase"`
}

// CreateVaultResult carries the new vault plus the recovery code,
// shown once for the user to save.
type CreateVaultResult struct {
	Vault        *VaultInfo `json:"vault"`
	RecoveryCode string     `json:"recoveryCode"`
}

// AddExistingVaultInput registers a vault folder that already
// exists on a mount (created on another device). Name may be
// empty, defaulting to the folder's last path segment.
type AddExistingVaultInput struct {
	MountID string `json:"mountId"`
	Path    string `json:"path"`
	Name    string `json:"name"`
}

func vaultMountID(id string) string { return vaultMountPrefix + id }

func parseVaultMountID(mountID string) (string, bool) {
	if strings.HasPrefix(mountID, vaultMountPrefix) {
		return strings.TrimPrefix(mountID, vaultMountPrefix), true
	}
	return "", false
}

// normalizeVaultPath cleans an underlying-mount folder ref for
// storage and comparison: no trailing slash, no duplicate
// slashes. A leading slash is kept (local mounts use absolute
// paths); comparisons trim it on both sides.
func normalizeVaultPath(p string) string {
	p = strings.TrimSpace(p)
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

func joinVaultPath(parent, name string) string {
	parent = normalizeVaultPath(parent)
	if parent == "" {
		return name
	}
	if parent == "/" {
		return "/" + name
	}
	return parent + "/" + name
}

// pathWithin reports whether child equals parent or lives under
// it (slash-boundary aware, leading slash ignored).
func pathWithin(child, parent string) bool {
	child = strings.Trim(normalizeVaultPath(child), "/")
	parent = strings.Trim(normalizeVaultPath(parent), "/")
	if parent == "" {
		return true
	}
	return child == parent || strings.HasPrefix(child, parent+"/")
}

func (a *App) vaultInfo(row *cache.VaultRow) *VaultInfo {
	info := &VaultInfo{
		ID: row.ID, Name: row.Name, MountID: row.MountID,
		Path: row.Path, CreatedAt: row.CreatedAt,
	}
	if h, ok := a.Mount(row.MountID); ok && h.Mount != nil {
		info.MountName = h.Mount.DisplayName
	}
	a.vaultMu.Lock()
	_, info.Unlocked = a.vaultUnlocked[row.ID]
	a.vaultMu.Unlock()
	return info
}

// ListVaults returns every registered vault, oldest first.
func (a *App) ListVaults() []*VaultInfo {
	rows, err := a.DB.ListVaults()
	if err != nil {
		log.Printf("vault: list: %v", err)
		return []*VaultInfo{}
	}
	out := make([]*VaultInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, a.vaultInfo(row))
	}
	return out
}

func (a *App) getVaultRow(id string) (*cache.VaultRow, error) {
	row, err := a.DB.GetVault(id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("app: 找不到这个保险库，它可能已被移除")
	}
	return row, nil
}

// checkVaultOverlap rejects a target that sits inside a
// registered vault on the same mount, or that would contain one
// (vaults never nest). An exact duplicate is reported by the
// caller with its own wording when allowExactDuplicateMsg.
func (a *App) checkVaultOverlap(mountID, target string) error {
	rows, err := a.DB.ListVaults()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.MountID != mountID {
			continue
		}
		if pathWithin(target, row.Path) || pathWithin(row.Path, target) {
			if strings.Trim(normalizeVaultPath(target), "/") == strings.Trim(normalizeVaultPath(row.Path), "/") {
				return fmt.Errorf("app: 这个文件夹已经是保险库「%s」了", row.Name)
			}
			return fmt.Errorf("app: 保险库里不能再嵌保险库，请换个位置")
		}
	}
	return nil
}

func newVaultID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "vlt-" + hex.EncodeToString(b[:]), nil
}

func (a *App) registerVault(name, mountID, path string) (*cache.VaultRow, error) {
	id, err := newVaultID()
	if err != nil {
		return nil, err
	}
	row := &cache.VaultRow{
		ID: id, Name: name, MountID: mountID, Path: path,
		CreatedAt: time.Now().Unix(),
	}
	if err := a.DB.InsertVault(row); err != nil {
		return nil, err
	}
	return row, nil
}

func (a *App) setVaultUnlocked(id string, masterKey, rootDirID []byte) {
	a.vaultMu.Lock()
	defer a.vaultMu.Unlock()
	if a.vaultUnlocked == nil {
		a.vaultUnlocked = map[string]*vaultUnlocked{}
	}
	if old, ok := a.vaultUnlocked[id]; ok {
		zeroBytes(old.masterKey)
	}
	a.vaultUnlocked[id] = &vaultUnlocked{
		masterKey: append([]byte(nil), masterKey...),
		rootDirID: append([]byte(nil), rootDirID...),
	}
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// readVaultConfig fetches and parses zy-vault.json from the
// vault folder on its mount.
func (a *App) readVaultConfig(ctx context.Context, row *cache.VaultRow) (*vault.Config, storage.Provider, error) {
	p, err := a.ProviderFor(row.MountID)
	if err != nil {
		return nil, nil, err
	}
	rc, err := p.OpenRead(ctx, joinVaultPath(row.Path, vault.ConfigName))
	if err != nil {
		return nil, nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 64*1024))
	if err != nil {
		return nil, nil, err
	}
	cfg, err := vault.ParseConfig(data)
	if err != nil {
		return nil, nil, err
	}
	return cfg, p, nil
}

func writeVaultConfig(ctx context.Context, p storage.Provider, path string, cfg *vault.Config) error {
	data, err := cfg.Marshal()
	if err != nil {
		return err
	}
	_, err = p.Upload(ctx, joinVaultPath(path, vault.ConfigName), bytes.NewReader(data), int64(len(data)))
	return err
}

const minVaultPassphraseLen = 8

func checkVaultPassphrase(passphrase string) error {
	if len([]rune(passphrase)) < minVaultPassphraseLen {
		return fmt.Errorf("app: 口令至少 %d 位", minVaultPassphraseLen)
	}
	return nil
}

// CreateVault creates a vault in a new (or existing empty) folder
// and leaves it unlocked. The recovery code is returned once.
func (a *App) CreateVault(ctx context.Context, in CreateVaultInput) (*CreateVaultResult, error) {
	if err := checkVaultPassphrase(in.Passphrase); err != nil {
		return nil, err
	}
	folderName := strings.TrimSpace(in.FolderName)
	if err := vault.ValidateSegment(folderName); err != nil {
		return nil, fmt.Errorf("app: 文件夹名不合法")
	}
	if _, isVault := parseVaultMountID(in.MountID); isVault {
		return nil, fmt.Errorf("app: 保险库里不能再嵌保险库，请换个位置")
	}
	p, err := a.ProviderFor(in.MountID)
	if err != nil {
		return nil, err
	}
	target := joinVaultPath(in.ParentPath, folderName)
	if err := a.checkVaultOverlap(in.MountID, target); err != nil {
		return nil, err
	}
	// Existing folder must be empty (which also proves there is
	// no zy-vault.json in it); a missing folder is created. A
	// List error is taken as "does not exist yet" — drivers
	// disagree on how a missing folder fails, and Mkdir then
	// surfaces the real error if the path is unusable.
	if children, err := p.List(ctx, target); err == nil {
		if len(children) > 0 {
			return nil, fmt.Errorf("app: 目标文件夹不是空的，保险库只能建在空文件夹里")
		}
	} else if err := p.Mkdir(ctx, target); err != nil {
		return nil, fmt.Errorf("app: %s", humanCloudError("新建保险库文件夹", providerKindOf(a, in.MountID), err))
	}
	cfg, masterKey, recoveryCode, err := vault.NewVault(in.Passphrase)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(masterKey)
	if err := writeVaultConfig(ctx, p, target, cfg); err != nil {
		return nil, fmt.Errorf("app: %s", humanCloudError("写入保险库文件", providerKindOf(a, in.MountID), err))
	}
	row, err := a.registerVault(folderName, in.MountID, target)
	if err != nil {
		return nil, err
	}
	rootDirID, err := cfg.RootDirIDBytes()
	if err != nil {
		return nil, err
	}
	a.invalidateContentCache(in.MountID, target)
	a.setVaultUnlocked(row.ID, masterKey, rootDirID)
	return &CreateVaultResult{Vault: a.vaultInfo(row), RecoveryCode: recoveryCode}, nil
}

// AddExistingVault registers a vault folder created elsewhere.
// It stays locked until UnlockVault.
func (a *App) AddExistingVault(ctx context.Context, in AddExistingVaultInput) (*VaultInfo, error) {
	if _, isVault := parseVaultMountID(in.MountID); isVault {
		return nil, fmt.Errorf("app: 保险库里不能再嵌保险库，请换个位置")
	}
	path := normalizeVaultPath(in.Path)
	if err := a.checkVaultOverlap(in.MountID, path); err != nil {
		return nil, err
	}
	// Prove it really is a vault folder before registering.
	probe := &cache.VaultRow{MountID: in.MountID, Path: path}
	if _, _, err := a.readVaultConfig(ctx, probe); err != nil {
		if storage.IsNotFound(err) {
			return nil, fmt.Errorf("app: 这个文件夹里没有 %s，不是保险库文件夹", vault.ConfigName)
		}
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = path
		if i := strings.LastIndex(strings.TrimSuffix(path, "/"), "/"); i >= 0 {
			name = path[i+1:]
		}
		if name == "" {
			name = "保险库"
		}
	}
	row, err := a.registerVault(name, in.MountID, path)
	if err != nil {
		return nil, err
	}
	a.invalidateContentCache(in.MountID, path)
	return a.vaultInfo(row), nil
}

// UnlockVault unwraps the master key with the passphrase (or the
// recovery code when useRecovery) and holds it in memory.
func (a *App) UnlockVault(ctx context.Context, id, secret string, useRecovery bool) error {
	row, err := a.getVaultRow(id)
	if err != nil {
		return err
	}
	cfg, _, err := a.readVaultConfig(ctx, row)
	if err != nil {
		return err
	}
	var masterKey []byte
	if useRecovery {
		masterKey, err = cfg.UnlockWithRecoveryCode(secret)
	} else {
		masterKey, err = cfg.UnlockWithPassphrase(secret)
	}
	if err != nil {
		return err
	}
	defer zeroBytes(masterKey)
	rootDirID, err := cfg.RootDirIDBytes()
	if err != nil {
		return err
	}
	a.setVaultUnlocked(id, masterKey, rootDirID)
	return nil
}

// LockVault drops the in-memory master key (zeroed). Locking an
// already-locked vault is a no-op.
func (a *App) LockVault(id string) error {
	if _, err := a.getVaultRow(id); err != nil {
		return err
	}
	a.vaultMu.Lock()
	if entry, ok := a.vaultUnlocked[id]; ok {
		zeroBytes(entry.masterKey)
		delete(a.vaultUnlocked, id)
	}
	a.vaultMu.Unlock()
	return nil
}

// RemoveVault deletes the registration and locks the vault. The
// folder on the cloud is not touched.
func (a *App) RemoveVault(id string) error {
	if err := a.LockVault(id); err != nil {
		return err
	}
	return a.DB.DeleteVault(id)
}

// ChangeVaultPassphrase verifies the old passphrase and re-wraps
// the master key under the new one. File ciphertext is untouched;
// the unlocked state (if any) is unchanged.
func (a *App) ChangeVaultPassphrase(ctx context.Context, id, oldPass, newPass string) error {
	if err := checkVaultPassphrase(newPass); err != nil {
		return err
	}
	row, err := a.getVaultRow(id)
	if err != nil {
		return err
	}
	cfg, p, err := a.readVaultConfig(ctx, row)
	if err != nil {
		return err
	}
	masterKey, err := cfg.UnlockWithPassphrase(oldPass)
	if err != nil {
		return err
	}
	defer zeroBytes(masterKey)
	if err := cfg.ChangePassphrase(masterKey, newPass); err != nil {
		return err
	}
	return writeVaultConfig(ctx, p, row.Path, cfg)
}

// RegenerateVaultRecoveryCode verifies the passphrase, replaces
// the recovery wrap, and returns the new code (the old one stops
// working).
func (a *App) RegenerateVaultRecoveryCode(ctx context.Context, id, passphrase string) (string, error) {
	row, err := a.getVaultRow(id)
	if err != nil {
		return "", err
	}
	cfg, p, err := a.readVaultConfig(ctx, row)
	if err != nil {
		return "", err
	}
	masterKey, err := cfg.UnlockWithPassphrase(passphrase)
	if err != nil {
		return "", err
	}
	defer zeroBytes(masterKey)
	code, err := cfg.RegenerateRecoveryCode(masterKey)
	if err != nil {
		return "", err
	}
	if err := writeVaultConfig(ctx, p, row.Path, cfg); err != nil {
		return "", err
	}
	return code, nil
}

// vaultProviderFor builds the plaintext provider for a synthetic
// vault mount id. Locked vaults fail with vault.ErrLocked so the
// UI can prompt for the passphrase.
func (a *App) vaultProviderFor(id string) (storage.Provider, error) {
	row, err := a.getVaultRow(id)
	if err != nil {
		return nil, err
	}
	a.vaultMu.Lock()
	entry, ok := a.vaultUnlocked[id]
	var masterKey, rootDirID []byte
	if ok {
		masterKey = append([]byte(nil), entry.masterKey...)
		rootDirID = append([]byte(nil), entry.rootDirID...)
	}
	a.vaultMu.Unlock()
	if !ok {
		return nil, vault.ErrLocked
	}
	defer zeroBytes(masterKey)
	under, err := a.ProviderFor(row.MountID)
	if err != nil {
		return nil, err
	}
	return vault.NewProvider(under, row.Path, masterKey, rootDirID)
}

// vaultMountByID synthesizes the Mount for a vault id. Caps come
// from the vault provider over the underlying mount when that
// mount is loaded (locked or not — Caps needs no key).
func (a *App) vaultMountByID(id string) (*domain.Mount, error) {
	row, err := a.getVaultRow(id)
	if err != nil {
		return nil, err
	}
	m := &domain.Mount{
		ID:          vaultMountID(id),
		DisplayName: row.Name,
		Provider:    domain.ProviderKind("vault"),
		RootRef:     "",
		Status:      domain.MountOK,
		CreatedAt:   time.Unix(row.CreatedAt, 0).UTC(),
		UpdatedAt:   time.Unix(row.CreatedAt, 0).UTC(),
	}
	if under, err := a.ProviderFor(row.MountID); err == nil {
		if vp, err := vault.NewProvider(under, row.Path, nil, nil); err == nil {
			m.Caps = vp.Caps()
		}
	}
	return m, nil
}
