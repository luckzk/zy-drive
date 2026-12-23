// SPDX-License-Identifier: MPL-2.0
package vault

import (
	"context"
	"fmt"
	"io"
	"mime"
	"path"
	"strings"
	"sync"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Provider wraps an underlying storage.Provider rooted at a vault
// folder and presents the plaintext view: refs are vault-relative
// slash paths ("" is the vault root, "dir/a.txt" below it — the
// same style the path-based drivers use), names and content are
// decrypted on the fly, and every write lands as ciphertext.
// Browsing, preview, the player and the transfer queue reuse it
// without knowing encryption exists.
//
// A Provider built with an empty master key is locked: every
// operation fails with ErrLocked (Caps still answers, it needs
// no key).
type Provider struct {
	under      storage.Provider
	root       string // underlying ref of the vault folder
	masterKey  []byte
	rootDirID  []byte
	contentKey []byte
	nameKey    []byte

	mu       sync.Mutex
	dirCache map[string][]byte // plaintext dir path -> directory ID
}

var (
	_ storage.Provider     = (*Provider)(nil)
	_ storage.RangedReader = (*Provider)(nil)
)

// NewProvider builds the plaintext view over under rooted at
// rootPath (an underlying-driver ref). masterKey/rootDirID come
// from unlocking the vault config; an empty masterKey yields a
// locked provider.
func NewProvider(under storage.Provider, rootPath string, masterKey, rootDirID []byte) (*Provider, error) {
	p := &Provider{
		under:     under,
		root:      strings.TrimSuffix(rootPath, "/"),
		dirCache:  map[string][]byte{},
		rootDirID: append([]byte(nil), rootDirID...),
	}
	if len(masterKey) == 0 {
		return p, nil
	}
	if len(masterKey) != masterKeyLen {
		return nil, fmt.Errorf("vault: master key length %d", len(masterKey))
	}
	contentKey, err := ContentWrapKey(masterKey)
	if err != nil {
		return nil, err
	}
	nameKey, err := FilenameKey(masterKey)
	if err != nil {
		return nil, err
	}
	p.masterKey = append([]byte(nil), masterKey...)
	p.contentKey = contentKey
	p.nameKey = nameKey
	return p, nil
}

func (p *Provider) locked() error {
	if len(p.masterKey) == 0 {
		return ErrLocked
	}
	return nil
}

// Caps follows the underlying driver for mkdir/rename/delete and
// delete-to-trash; everything that would need the cloud to see
// plaintext (share, search, delta, thumbnail, versions,
// server-side copy, resumable upload, trash list, presigned URL,
// Finder mount) is off.
func (p *Provider) Caps() domain.Caps {
	c := p.under.Caps()
	return domain.Caps{
		CanMkdir:      c.CanMkdir,
		CanRename:     c.CanRename,
		CanDelete:     c.CanDelete,
		DeleteToTrash: c.DeleteToTrash,
		MaxFileSize:   c.MaxFileSize,
	}
}

// normalizeRef cleans a plaintext ref: "" (or "/") is the root,
// segments are validated.
func normalizeRef(ref string) (string, error) {
	ref = strings.Trim(strings.TrimSpace(ref), "/")
	if ref == "" {
		return "", nil
	}
	for _, seg := range strings.Split(ref, "/") {
		if err := ValidateSegment(seg); err != nil {
			return "", err
		}
	}
	return ref, nil
}

func joinUnder(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func splitParent(ref string) (parent, name string) {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return "", ref
}

// resolveDir maps a plaintext directory path to its ciphertext
// path and directory ID, walking segment by segment: each
// segment's ciphertext name is computed from the parent ID, then
// the child's own ID is read from its zy-dirid (cached per
// provider instance). Renaming a directory therefore never
// changes the AAD of anything inside it.
func (p *Provider) resolveDir(ctx context.Context, plainDir string) (string, []byte, error) {
	cipherPath := p.root
	dirID := p.rootDirID
	if plainDir == "" {
		return cipherPath, dirID, nil
	}
	cur := ""
	for _, seg := range strings.Split(plainDir, "/") {
		enc, err := EncryptName(p.nameKey, dirID, seg, true)
		if err != nil {
			return "", nil, err
		}
		cipherPath = joinUnder(cipherPath, enc)
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		p.mu.Lock()
		cached, ok := p.dirCache[cur]
		p.mu.Unlock()
		if ok {
			dirID = cached
			continue
		}
		id, err := p.readDirID(ctx, cipherPath)
		if err != nil {
			return "", nil, err
		}
		p.mu.Lock()
		p.dirCache[cur] = id
		p.mu.Unlock()
		dirID = id
	}
	return cipherPath, dirID, nil
}

func (p *Provider) readDirID(ctx context.Context, cipherDir string) ([]byte, error) {
	rc, err := p.under.OpenRead(ctx, joinUnder(cipherDir, DirIDName))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	body, err := io.ReadAll(io.LimitReader(rc, 4096))
	if err != nil {
		return nil, err
	}
	return DecryptDirID(p.contentKey, string(body))
}

func (p *Provider) invalidateDirCache(plainPrefix string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.dirCache {
		if k == plainPrefix || strings.HasPrefix(k, plainPrefix+"/") {
			delete(p.dirCache, k)
		}
	}
}

// resolved is one plaintext node located on the underlying drive.
type resolved struct {
	cipherPath string
	isDir      bool
	node       domain.Node // underlying node (ciphertext metadata)
}

// resolveNode locates a file or directory: the parent directory
// resolves first, then the file form of the name is tried before
// the directory form (the .zyv suffix distinguishes them).
func (p *Provider) resolveNode(ctx context.Context, plainRef string) (*resolved, error) {
	parent, name := splitParent(plainRef)
	parentCipher, parentID, err := p.resolveDir(ctx, parent)
	if err != nil {
		return nil, err
	}
	encFile, err := EncryptName(p.nameKey, parentID, name, false)
	if err != nil {
		return nil, err
	}
	filePath := joinUnder(parentCipher, encFile)
	if node, err := p.under.Stat(ctx, filePath); err == nil && !node.IsDir {
		return &resolved{cipherPath: filePath, isDir: false, node: node}, nil
	}
	encDir, err := EncryptName(p.nameKey, parentID, name, true)
	if err != nil {
		return nil, err
	}
	dirPath := joinUnder(parentCipher, encDir)
	node, err := p.under.Stat(ctx, dirPath)
	if err != nil {
		return nil, err
	}
	if !node.IsDir {
		return nil, fmt.Errorf("vault: %q is not a folder", plainRef)
	}
	return &resolved{cipherPath: dirPath, isDir: true, node: node}, nil
}

// plainNode renders an underlying ciphertext node as the
// plaintext node the rest of the app sees.
func (p *Provider) plainNode(plainRef, plainName string, isDir bool, under domain.Node) domain.Node {
	n := domain.Node{
		Ref:       plainRef,
		Path:      "/" + plainRef,
		Name:      plainName,
		IsDir:     isDir,
		Size:      -1,
		ModTime:   under.ModTime,
		CreatedAt: under.CreatedAt,
	}
	if plainRef == "" {
		n.Path = "/"
	}
	if !isDir {
		if size, err := PlaintextSize(under.Size); err == nil {
			n.Size = size
		} else {
			// A foreign/corrupt object: show an approximate size
			// rather than hiding the entry; opening it reports
			// the corruption properly.
			n.Size = under.Size - HeaderSize - chunkTagSize
			if n.Size < 0 {
				n.Size = 0
			}
		}
		n.Mime = mime.TypeByExtension(path.Ext(plainName))
	}
	return n
}

// List returns the decrypted children of a directory. The marker
// files (zy-vault.json, zy-dirid) are filtered out, as are
// entries whose names do not decrypt under this directory
// (foreign files dropped into the vault folder, e.g. .DS_Store —
// one stray file must not make the whole vault unlistable).
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	if err := p.locked(); err != nil {
		return nil, err
	}
	plainDir, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	cipherDir, dirID, err := p.resolveDir(ctx, plainDir)
	if err != nil {
		return nil, err
	}
	children, err := p.under.List(ctx, cipherDir)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Node, 0, len(children))
	for _, child := range children {
		if child.Name == ConfigName || child.Name == DirIDName {
			continue
		}
		name, err := DecryptName(p.nameKey, dirID, child.Name, child.IsDir)
		if err != nil {
			continue
		}
		childRef := name
		if plainDir != "" {
			childRef = plainDir + "/" + name
		}
		out = append(out, p.plainNode(childRef, name, child.IsDir, child))
	}
	return out, nil
}

// Stat returns plaintext metadata for one node.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if err := p.locked(); err != nil {
		return domain.Node{}, err
	}
	plainRef, err := normalizeRef(ref)
	if err != nil {
		return domain.Node{}, err
	}
	if plainRef == "" {
		node, err := p.under.Stat(ctx, p.root)
		if err != nil {
			return domain.Node{}, err
		}
		return p.plainNode("", "", true, node), nil
	}
	r, err := p.resolveNode(ctx, plainRef)
	if err != nil {
		return domain.Node{}, err
	}
	_, name := splitParent(plainRef)
	return p.plainNode(plainRef, name, r.isDir, r.node), nil
}

// OpenRead streams decrypted content.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	if err := p.locked(); err != nil {
		return nil, err
	}
	plainRef, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	if plainRef == "" {
		return nil, fmt.Errorf("vault: cannot read the vault root")
	}
	r, err := p.resolveNode(ctx, plainRef)
	if err != nil {
		return nil, err
	}
	if r.isDir {
		return nil, fmt.Errorf("vault: %q is a folder", plainRef)
	}
	rc, err := p.under.OpenRead(ctx, r.cipherPath)
	if err != nil {
		return nil, err
	}
	return NewDecryptReader(p.contentKey, rc), nil
}

// OpenReadRange serves a plaintext range, fetching only the
// ciphertext chunks it touches when the underlying driver
// supports ranged reads; otherwise it streams from the start and
// discards the prefix (still decrypting, so tampering in the
// prefix is caught too).
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	if err := p.locked(); err != nil {
		return nil, err
	}
	plainRef, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	if plainRef == "" {
		return nil, fmt.Errorf("vault: cannot read the vault root")
	}
	r, err := p.resolveNode(ctx, plainRef)
	if err != nil {
		return nil, err
	}
	if r.isDir {
		return nil, fmt.Errorf("vault: %q is a folder", plainRef)
	}
	if rr, ok := p.under.(storage.RangedReader); ok {
		fetch := func(off, length int64) ([]byte, error) {
			rc, err := rr.OpenReadRange(ctx, r.cipherPath, off, length)
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, length))
		}
		return NewRangeDecryptReader(p.contentKey, fetch, r.node.Size, offset, length)
	}
	// Fallback: full stream, discard to offset, limit to length.
	plainSize, err := PlaintextSize(r.node.Size)
	if err != nil {
		return nil, err
	}
	if offset < 0 || offset >= plainSize {
		return nil, fmt.Errorf("vault: range offset %d out of range for size %d", offset, plainSize)
	}
	rc, err := p.under.OpenRead(ctx, r.cipherPath)
	if err != nil {
		return nil, err
	}
	dec := NewDecryptReader(p.contentKey, rc)
	if _, err := io.CopyN(io.Discard, dec, offset); err != nil {
		_ = dec.Close()
		return nil, err
	}
	var reader io.Reader = dec
	if length >= 0 {
		reader = io.LimitReader(dec, length)
	}
	return struct {
		io.Reader
		io.Closer
	}{reader, dec}, nil
}

// Upload encrypts the stream and stores it under the ciphertext
// name. The parent directory must already exist in the vault.
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	if err := p.locked(); err != nil {
		return domain.Node{}, err
	}
	plainRef, err := normalizeRef(ref)
	if err != nil {
		return domain.Node{}, err
	}
	if plainRef == "" {
		return domain.Node{}, fmt.Errorf("vault: cannot upload over the vault root")
	}
	parent, name := splitParent(plainRef)
	parentCipher, parentID, err := p.resolveDir(ctx, parent)
	if err != nil {
		return domain.Node{}, err
	}
	enc, err := EncryptName(p.nameKey, parentID, name, false)
	if err != nil {
		return domain.Node{}, err
	}
	encReader, err := NewEncryptReader(p.contentKey, r, size)
	if err != nil {
		return domain.Node{}, err
	}
	cipherSize := int64(-1)
	if size >= 0 {
		cipherSize = CiphertextSize(size)
	}
	node, err := p.under.Upload(ctx, joinUnder(parentCipher, enc), encReader, cipherSize)
	if err != nil {
		return domain.Node{}, err
	}
	out := p.plainNode(plainRef, name, false, node)
	if size >= 0 {
		out.Size = size
	}
	return out, nil
}

// Mkdir creates an encrypted directory plus its zy-dirid. The
// parent must exist; an already-existing directory is an error
// (rewriting zy-dirid would orphan everything inside).
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	if err := p.locked(); err != nil {
		return err
	}
	plainRef, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	if plainRef == "" {
		return fmt.Errorf("vault: the vault root already exists")
	}
	parent, name := splitParent(plainRef)
	parentCipher, parentID, err := p.resolveDir(ctx, parent)
	if err != nil {
		return err
	}
	enc, err := EncryptName(p.nameKey, parentID, name, true)
	if err != nil {
		return err
	}
	cipherPath := joinUnder(parentCipher, enc)
	if _, err := p.under.Stat(ctx, cipherPath); err == nil {
		return fmt.Errorf("文件夹 %q 已存在", name)
	}
	if err := p.under.Mkdir(ctx, cipherPath); err != nil {
		return err
	}
	dirID, err := NewDirID()
	if err != nil {
		return err
	}
	body, err := EncryptDirID(p.contentKey, dirID)
	if err != nil {
		return err
	}
	if _, err := p.under.Upload(ctx, joinUnder(cipherPath, DirIDName), strings.NewReader(body), int64(len(body))); err != nil {
		// Best-effort rollback: a directory without zy-dirid is
		// unusable, so do not leave it behind.
		_ = p.under.Delete(ctx, cipherPath)
		return err
	}
	p.mu.Lock()
	p.dirCache[plainRef] = dirID
	p.mu.Unlock()
	return nil
}

// Rename moves/renames within the vault. The destination name is
// encrypted under the destination parent's directory ID, so a
// cross-directory move re-encrypts the name (the content and, for
// a directory, everything inside it are untouched).
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	if err := p.locked(); err != nil {
		return err
	}
	srcRef, err := normalizeRef(src)
	if err != nil {
		return err
	}
	dstRef, err := normalizeRef(dst)
	if err != nil {
		return err
	}
	if srcRef == "" || dstRef == "" {
		return fmt.Errorf("vault: cannot rename the vault root")
	}
	if srcRef == dstRef {
		return nil
	}
	if strings.HasPrefix(dstRef, srcRef+"/") {
		return fmt.Errorf("不能把文件夹移动到它自己里面")
	}
	r, err := p.resolveNode(ctx, srcRef)
	if err != nil {
		return err
	}
	dstParent, dstName := splitParent(dstRef)
	dstParentCipher, dstParentID, err := p.resolveDir(ctx, dstParent)
	if err != nil {
		return err
	}
	enc, err := EncryptName(p.nameKey, dstParentID, dstName, r.isDir)
	if err != nil {
		return err
	}
	if err := p.under.Rename(ctx, r.cipherPath, joinUnder(dstParentCipher, enc)); err != nil {
		return err
	}
	p.invalidateDirCache(srcRef)
	return nil
}

// Delete removes one file or directory (recursion, trash vs
// permanent, follows the underlying driver).
func (p *Provider) Delete(ctx context.Context, ref string) error {
	if err := p.locked(); err != nil {
		return err
	}
	plainRef, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	if plainRef == "" {
		return fmt.Errorf("vault: cannot delete the vault root")
	}
	r, err := p.resolveNode(ctx, plainRef)
	if err != nil {
		return err
	}
	if err := p.under.Delete(ctx, r.cipherPath); err != nil {
		return err
	}
	p.invalidateDirCache(plainRef)
	return nil
}
