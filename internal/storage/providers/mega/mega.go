// SPDX-License-Identifier: MPL-2.0
// Package mega implements storage.Provider for MEGA using the
// github.com/t3rm1n4l/go-mega client library behind a small
// internal interface (megaClient). MEGA is not a standard REST
// API: it is a private encrypted protocol (api.mega.co.nz) where
// the client derives keys from the password, decrypts the master
// key, and encrypts/decrypts every file chunk with AES-CTR
// client-side — hand-rolling that protocol would be both a
// security risk and a maintenance burden, so the driver wraps the
// maintained library the same way the S3 driver wraps
// aws-sdk-go-v2.
//
// The library itself is only referenced from adapter_mega.go.
// This file is untagged and depends only on the megaClient
// interface, so the whole driver logic — List, Upload, Download,
// resolve, search — is compiled and tested against a fake client
// (mega_test.go). The real adapter compiles against
// github.com/t3rm1n4l/go-mega, pinned to the same commit Alist
// and rclone use (c6acd6a, 2026-07-17).
//
// Auth: email + password (optionally a 2FA code), or a saved
// session. After a successful password login the driver exports
// the session (session ID + master key) via storage.SessionExporter;
// the app stores it encrypted at rest (never the password) and
// the driver logs in with LoginWithKeys on restart. The session
// export is what makes MEGA usable without re-entering the
// password on every start.
//
// Uploads are chunked (≤ 1 MiB per chunk, AES-CTR encrypted by
// the library) but the upload session is NOT persisted: a failed
// upload restarts from zero (SupportsResumableUpload is false).
// Resume was verified infeasible, not merely unimplemented
// (v0.23.0, go-mega c6acd6a source read): the `u` command's only
// answer is the upload URL (UploadResp = {p: url} — no session
// id, no expiry, no query endpoint); NewUpload mints a fresh
// random ukey per call, so a rebuilt Upload object encrypts with
// a different key and its chunks/MACs cannot combine with the
// old ones; and Finish() needs the in-memory-only chunk MAC chain
// plus the completion handle returned in a chunk POST body, with
// no getter, no serialisation, and no rebuild constructor — all
// of it unexported. There is also no server-side "list uploaded
// chunks" to reconcile against, so any "resume" would be fake.
// Persisting the ukey to work around this would also violate the
// rule that session Meta never holds key material.
// Downloads stream chunk by chunk through a seekable reader, so
// preview Range requests can seek without re-downloading from
// the start.
//
// There is no server-side search in the library: Search walks
// the tree from the root and matches names client-side. That is
// O(tree) and can be slow on very large accounts; it is honest
// and correct, and the limitation is documented here.
//
// Trash (v0.68.0) — verified against the go-mega source, not
// assumed from other providers:
//   - Delete is a move to the Rubbish Bin: go-mega's
//     Delete(node, false) is literally Move(node, FS.trash),
//     and Delete(node, true) sends the `d` command, which
//     destroys the node (and, for a folder, its subtree).
//     The driver's Delete already moved to trash; this file
//     only adds the listing / restore / destroy half.
//   - A node record carries only its CURRENT parent handle
//     (`p`); moving it to the trash rewrites that handle, and
//     the server keeps no original parent — so a trashed
//     node's original path is unrecoverable (MEGA's own
//     MEGAsync issue #551: there is no "restore to original
//     location" for rubbish-bin contents; the desktop app's
//     SyncDebris restore works only because the app itself
//     tracks its sync folders). Restore therefore always
//     moves the node to the Cloud Drive root, and
//     RestoreTrash always reports restoredToRoot=true.
//   - There is no deletion timestamp either: a node's
//     timestamp is its creation time, which must not be
//     presented as "deleted at" — ListTrash leaves DeletedAt
//     zero ("not reported") and OriginalPath "".
//   - Ref is the node handle (Hash()): stable across renames,
//     and the only handle that survives the move to trash —
//     display paths cannot address a trashed node, because
//     resolve() walks from the root and the trash is not
//     under it. Restore / destroy look the node up by handle
//     (FS.HashLookup) and refuse to act on a node that is not
//     a child of the Rubbish Bin.
package mega

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Node type constants, mirroring go-mega's.
const (
	nodeFile   = 0
	nodeFolder = 1
	nodeRoot   = 2
	nodeInbox  = 3
	nodeTrash  = 4
)

// megaNode is one MEGA file-system node.
type megaNode interface {
	Type() int // 0 file, 1 folder, 2 root, 3 inbox, 4 trash
	Name() string
	Size() int64
	Time() time.Time
	Hash() string
}

// megaDownload is one in-progress MEGA download.
type megaDownload interface {
	Chunks() int
	ChunkLocation(id int) (position int64, size int, err error)
	DownloadChunk(id int) ([]byte, error)
	Finish() error
}

// megaUpload is one in-progress MEGA upload.
type megaUpload interface {
	Chunks() int
	ChunkLocation(id int) (position int64, size int, err error)
	UploadChunk(id int, chunk []byte) error
	Finish() (megaNode, error)
}

// megaClient is the minimal surface the driver needs from the
// MEGA client library. The method names and signatures mirror
// github.com/t3rm1n4l/go-mega exactly, so the tagged adapter is
// a thin forwarding layer (see adapter_mega.go).
type megaClient interface {
	Login(email, password string) error
	MultiFactorLogin(email, password, code string) error
	LoginWithKeys(sessionID string, masterKey []byte) error
	// Session returns the exported session (ID + master key) for
	// storage at rest, so restarts can use LoginWithKeys.
	Session() (sessionID string, masterKey []byte)
	Quota() (used, total uint64, err error)
	Root() megaNode
	Trash() megaNode
	Children(n megaNode) ([]megaNode, error)
	Lookup(root megaNode, names []string) ([]megaNode, error)
	Download(n megaNode) (megaDownload, error)
	Upload(parent megaNode, name string, size int64) (megaUpload, error)
	CreateDir(parent megaNode, name string) (megaNode, error)
	Rename(n megaNode, name string) error
	Move(n megaNode, parent megaNode) error
	Delete(n megaNode, destroy bool) error
	Share(n megaNode) (string, error)
}

// Provider is a MEGA-backed storage.Provider. One instance per
// Mount (never a per-type singleton): each account has its own
// client and its own session.
//
// The driver keeps NO path -> node cache of its own: the library
// maintains the FS tree in memory (its mutations — Upload,
// CreateDir, Rename, Move, Delete — update the tree), so
// PathLookup is already a cheap in-memory walk.
type Provider struct {
	client megaClient
}

// newProvider builds a Provider around an already-logged-in
// client. Tests use it with a fake client; the tagged New
// (adapter_mega.go) logs in first and then calls it.
func newProvider(client megaClient) *Provider {
	return &Provider{client: client}
}

// ExportSession implements storage.SessionExporter: the session
// ID plus the base64 master key, for the app to store encrypted
// at rest. The password is never exported.
func (p *Provider) ExportSession(ctx context.Context) (sessionID, secret string, err error) {
	id, key := p.client.Session()
	if id == "" || len(key) == 0 {
		return "", "", fmt.Errorf("mega: no session to export (not logged in?)")
	}
	return id, base64.StdEncoding.EncodeToString(key), nil
}

// Caps declares MEGA capabilities.
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsServerSideCopy: false,
		SupportsVersions:       false,
		SupportsShare:          true,
		SupportsRevokeShare:    false,
		// SupportsSearch is false even though the driver has a
		// Search method: that method is a client-side walk of
		// the in-memory tree, not server-side search, and
		// Caps.SupportsSearch means server-side search (see
		// domain.Caps). Caps is the single source for
		// "local-only": the search backend and the Settings page
		// must read it instead of keeping their own per-provider
		// lists, and the Inspector's capability list reads it
		// too — so MEGA no longer shows "服务端搜索" there
		// while Settings says "仅本地索引".
		SupportsSearch:          false,
		SupportsDelta:           false,
		SupportsThumbnail:       false,
		SupportsResumableUpload: false, // chunked, but the session is not persisted — and cannot be: go-mega's Upload holds a per-call random key + in-memory MAC chain with no rebuild path and MEGA exposes no part-list query (v0.23.0 verified, see package comment)
		SupportsTrashList:       true,  // v0.68.0, trash page: Rubbish Bin children + Move-to-root restore + Delete(destroy=true)
		SupportsEncryption:      true,  // MEGA encrypts everything client-side by design
		SupportsStorageClass:    false,
		SupportsPresignedURL:    false,
		// SupportsPreserveModTime stays false (v0.72.56): go-mega
		// has no mtime entry point — NewUpload(parent, name, size)
		// takes no time and node attributes are not surfaced (see
		// nodeToDomain) — so ModTime is the server-set node
		// creation (upload) time.
		SupportsPreserveModTime: false,
		IDBased:                 true,
		MaxFileSize:             0, // no documented limit
		MinPartSize:             0,
		MaxPathLen:              255,
	}
}

// --- path <-> node ---

func splitRef(ref string) (parent, name string) {
	ref = strings.Trim(ref, "/")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return "", ref
}

// resolve returns the node for a display path. "" and "/" are
// the root. The lookup walks the library's in-memory FS tree
// (PathLookup), so a rename made outside ZyDrive is picked up
// immediately.
func (p *Provider) resolve(ctx context.Context, ref string) (megaNode, error) {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return p.client.Root(), nil
	}
	parts := strings.Split(ref, "/")
	nodes, err := p.client.Lookup(p.client.Root(), parts)
	if err != nil {
		// A Lookup failure is a transport/auth error, not
		// evidence the path is missing — report it as-is so
		// callers never mistake a blip for "not found" (the
		// old code folded both cases into one message).
		return nil, p.wrap("List", err)
	}
	if len(nodes) != len(parts) {
		return nil, p.wrap("List", fmt.Errorf("mega: no such file or folder: %q: %w", ref, storage.ErrNotFound))
	}
	return nodes[len(nodes)-1], nil
}

func nodeToDomain(n megaNode, ref string) domain.Node {
	d := domain.Node{
		Ref: ref,
		// go-mega's Node hash IS the server node handle (the `h`
		// field from the API, used as the FS lookup key), so it
		// survives a rename — unlike the path-based ref.
		StableID: n.Hash(),
		Path:     "/" + strings.Trim(ref, "/"),
		Name:     n.Name(),
		IsDir:    n.Type() == nodeFolder || n.Type() == nodeRoot,
		Size:     -1,
		Mime:     mimeOf(n.Name()),
		Extra:    map[string]string{"megaHash": n.Hash()},
	}
	if !d.IsDir {
		d.Size = n.Size()
	}
	if t := n.Time(); !t.IsZero() {
		d.ModTime = t
		// MEGA's node timestamp IS the creation time of the node
		// (the file's own mtime lives in its attributes, which
		// go-mega does not surface), so it is also the CreatedAt.
		// ModTime keeps the same value as before: changing what
		// ModTime means would move sync comparisons, which is
		// out of scope for this change.
		d.CreatedAt = t.Format(time.RFC3339)
	}
	if ref == "" {
		d.Path = "/"
		d.Name = ""
	}
	return d
}

func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return &storage.ProviderError{Op: op, Provider: "mega", Err: err}
}

// --- Provider interface ---

// List returns the children of a folder. "" (or "/") is the root.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	n, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if n.Type() != nodeFolder && n.Type() != nodeRoot {
		return nil, p.wrap("List", fmt.Errorf("mega: %q is not a folder", ref))
	}
	children, err := p.client.Children(n)
	if err != nil {
		return nil, p.wrap("List", err)
	}
	base := strings.Trim(ref, "/")
	var out []domain.Node
	for _, c := range children {
		// The root's own children exclude the Inbox/Trash nodes
		// the library keeps in the tree: they are MEGA system
		// folders, not user files.
		if c.Type() == nodeInbox || c.Type() == nodeTrash {
			continue
		}
		child := c.Name()
		if base != "" {
			child = base + "/" + child
		}
		out = append(out, nodeToDomain(c, child))
	}
	return out, nil
}

// Stat returns one entry. The root reports a directory with
// unknown size.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return domain.Node{Ref: "", Path: "/", IsDir: true, Size: -1, Extra: map[string]string{}}, nil
	}
	n, err := p.resolve(ctx, ref)
	if err != nil {
		return domain.Node{}, err
	}
	return nodeToDomain(n, ref), nil
}

// OpenRead streams a file, chunk by chunk, through a seekable
// reader (chunk ≤ 1 MiB; seeking re-fetches only the chunk that
// contains the offset). The caller must close it.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	n, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if n.Type() != nodeFile {
		return nil, p.wrap("OpenRead", fmt.Errorf("mega: %q is not a file", ref))
	}
	dl, err := p.client.Download(n)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	r, err := newDownloadReader(ctx, dl, n.Size())
	if err != nil {
		_ = dl.Finish()
		return nil, p.wrap("OpenRead", err)
	}
	return r, nil
}

// OpenReadRange implements storage.RangedReader (Phase 3).
// go-mega fetches each chunk by its own byte range
// (DownloadChunk fetches <start>-<end> off the download URL),
// and the driver's downloadReader seeks at chunk granularity —
// so a ranged read seeks straight to offset and serves at most
// length bytes without downloading the prefix. The server
// traffic is chunk-granular (whole ≤ 1 MiB chunks are fetched
// and decrypted), but no byte before offset is ever returned to
// the caller. Close calls Finish, which returns nil for a
// partial download, so a ranged read does not surface a
// spurious MAC error.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	n, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if n.Type() != nodeFile {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("mega: %q is not a file", ref))
	}
	size := n.Size()
	if offset < 0 || offset >= size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("mega: offset %d out of range for size %d", offset, size))
	}
	if length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("mega: length %d must be positive", length))
	}
	if offset+length > size {
		length = size - offset
	}
	dl, err := p.client.Download(n)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	r, err := newDownloadReader(ctx, dl, size)
	if err != nil {
		_ = dl.Finish()
		return nil, p.wrap("OpenReadRange", err)
	}
	pos, err := r.Seek(offset, io.SeekStart)
	if err != nil {
		_ = r.Close()
		return nil, p.wrap("OpenReadRange", err)
	}
	if pos != offset {
		_ = r.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("mega: seek to %d landed at %d", offset, pos))
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(r, length), r}, nil
}

var _ storage.RangedReader = (*Provider)(nil)

// Upload writes a file in chunks (≤ 1 MiB each, AES-CTR
// encrypted by the library). The reader is consumed in order;
// a seekable source is not required. A failed upload restarts
// from zero — the session is not persisted (see Caps).
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	if size < 0 {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("mega: upload size is required"))
	}
	parent, name := splitRef(ref)
	parentNode, err := p.resolve(ctx, parent)
	if err != nil {
		return domain.Node{}, err
	}
	if parentNode.Type() != nodeFolder && parentNode.Type() != nodeRoot {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("mega: %q is not a folder", parent))
	}
	up, err := p.client.Upload(parentNode, name, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	for i := 0; i < up.Chunks(); i++ {
		if err := ctx.Err(); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		_, chunkSize, err := up.ChunkLocation(i)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		chunk := make([]byte, chunkSize)
		if _, err := io.ReadFull(r, chunk); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if err := up.UploadChunk(i, chunk); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
	}
	node, err := up.Finish()
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	return nodeToDomain(node, ref), nil
}

// Mkdir creates a folder. An existing folder is not an error.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return nil
	}
	if _, err := p.resolve(ctx, ref); err == nil {
		return nil
	}
	parent, name := splitRef(ref)
	parentNode, err := p.resolve(ctx, parent)
	if err != nil {
		return err
	}
	if _, err := p.client.CreateDir(parentNode, name); err != nil {
		return p.wrap("Mkdir", err)
	}
	return nil
}

// Rename moves and/or renames a file or folder.
func (p *Provider) Rename(ctx context.Context, oldRef, newRef string) error {
	oldRef = strings.Trim(oldRef, "/")
	newRef = strings.Trim(newRef, "/")
	if oldRef == "" || newRef == "" || oldRef == newRef {
		return p.wrap("Rename", fmt.Errorf("mega: invalid rename %q -> %q", oldRef, newRef))
	}
	n, err := p.resolve(ctx, oldRef)
	if err != nil {
		return err
	}
	newParent, newName := splitRef(newRef)
	if newParent != "" {
		if _, err := p.resolve(ctx, newParent); err != nil {
			return err
		}
	}
	if err := p.client.Rename(n, newName); err != nil {
		return p.wrap("Rename", err)
	}
	oldParent, _ := splitRef(oldRef)
	if newParent != oldParent {
		newParentNode, err := p.resolve(ctx, newParent)
		if err != nil {
			return err
		}
		if err := p.client.Move(n, newParentNode); err != nil {
			return p.wrap("Rename", err)
		}
	}
	return nil
}

// Delete moves a file or folder to trash (destroy=false).
func (p *Provider) Delete(ctx context.Context, ref string) error {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return p.wrap("Delete", fmt.Errorf("mega: cannot delete the root"))
	}
	n, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	if err := p.client.Delete(n, false); err != nil {
		return p.wrap("Delete", err)
	}
	return nil
}

// --- optional interfaces: trash ---

var _ storage.TrashLister = (*Provider)(nil)

// ListTrash implements storage.TrashLister (v0.68.0, trash page):
// the children of the Rubbish Bin node (FS.GetTrash). Ref is
// the node handle — display paths cannot address a trashed
// node, because resolve() walks from the root and the trash is
// not under it. DeletedAt stays zero and OriginalPath stays
// "": MEGA reports no deletion timestamp (a node's timestamp
// is its creation time) and no original parent (see the
// package comment) — the UI must say "not reported", never
// invent either value.
func (p *Provider) ListTrash(ctx context.Context) ([]storage.TrashItem, error) {
	trash := p.client.Trash()
	if trash == nil {
		return nil, p.wrap("ListTrash", fmt.Errorf("mega: rubbish bin not found"))
	}
	children, err := p.client.Children(trash)
	if err != nil {
		return nil, p.wrap("ListTrash", err)
	}
	var out []storage.TrashItem
	for _, c := range children {
		// The bin's children are files and folders; any system
		// node that shows up here is not a trashed file.
		if c.Type() != nodeFile && c.Type() != nodeFolder {
			continue
		}
		it := storage.TrashItem{
			Ref:   c.Hash(),
			Name:  c.Name(),
			IsDir: c.Type() == nodeFolder,
			Size:  -1,
		}
		if !it.IsDir {
			it.Size = c.Size()
		}
		out = append(out, it)
	}
	return out, nil
}

// trashNode finds one trashed node by its handle among the
// Rubbish Bin's children. A handle that is not in the trash —
// live, already restored, permanently deleted, or never
// existed — is ErrNotFound: RestoreTrash and
// DeleteTrashForever must never act on a node outside the
// trash, where a Move would stray-move a live file and a
// destroy would delete one.
func (p *Provider) trashNode(ctx context.Context, op, ref string) (megaNode, error) {
	trash := p.client.Trash()
	if trash == nil {
		return nil, p.wrap(op, fmt.Errorf("mega: rubbish bin not found"))
	}
	children, err := p.client.Children(trash)
	if err != nil {
		return nil, p.wrap(op, err)
	}
	for _, c := range children {
		if c.Hash() == ref {
			return c, nil
		}
	}
	return nil, p.wrap(op, fmt.Errorf("mega: no such trashed item: %q: %w", ref, storage.ErrNotFound))
}

// RestoreTrash implements storage.TrashLister: Move the node
// to the Cloud Drive root. There is no "restore to original
// location" on MEGA — the original parent is unrecoverable
// (see the package comment) — so restoredToRoot is always
// true, and the UI toasts the root sentence every time.
func (p *Provider) RestoreTrash(ctx context.Context, ref string) (bool, error) {
	n, err := p.trashNode(ctx, "RestoreTrash", ref)
	if err != nil {
		return false, err
	}
	if err := p.client.Move(n, p.client.Root()); err != nil {
		return false, p.wrap("RestoreTrash", err)
	}
	return true, nil
}

// DeleteTrashForever implements storage.TrashLister: Delete
// with destroy=true sends the `d` command, which destroys
// the node (and, for a folder, its subtree) for good.
// Irreversible; the app layer asks the user to confirm first.
func (p *Provider) DeleteTrashForever(ctx context.Context, ref string) error {
	n, err := p.trashNode(ctx, "DeleteTrashForever", ref)
	if err != nil {
		return err
	}
	if err := p.client.Delete(n, true); err != nil {
		return p.wrap("DeleteTrashForever", err)
	}
	return nil
}

// Search walks the tree from the root and matches names
// client-side (the library exposes no server-side search).
// Folder matches are skipped: the file browser searches files.
func (p *Provider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	q := strings.ToLower(query)
	var out []domain.Node
	var walk func(ctx context.Context, n megaNode, ref string) error
	walk = func(ctx context.Context, n megaNode, ref string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		children, err := p.client.Children(n)
		if err != nil {
			return p.wrap("Search", err)
		}
		for _, c := range children {
			if c.Type() == nodeInbox || c.Type() == nodeTrash {
				continue
			}
			child := c.Name()
			if ref != "" {
				child = ref + "/" + child
			}
			if c.Type() == nodeFile {
				if strings.Contains(strings.ToLower(c.Name()), q) {
					out = append(out, nodeToDomain(c, child))
				}
			} else if c.Type() == nodeFolder {
				// Folders match by name too (not just files):
				// an empty folder would otherwise never show up.
				if strings.Contains(strings.ToLower(c.Name()), q) {
					out = append(out, nodeToDomain(c, child))
				}
				if err := walk(ctx, c, child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(ctx, p.client.Root(), ""); err != nil {
		return nil, err
	}
	return out, nil
}

// Quota returns (used, total) in bytes.
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	u, t, err := p.client.Quota()
	if err != nil {
		return 0, 0, p.wrap("Quota", err)
	}
	return int64(u), int64(t), nil
}

// Share implements storage.Sharer: returns a public link for a
// file (with the key, so the recipient can actually open it).
// MEGA links do not expire, so ExpiresAt stays zero. There is
// deliberately no RevokeShare: go-mega exposes Link but no
// disable-export (its api_request is unexported), so a MEGA link
// can only be removed from MEGA's own web UI.
func (p *Provider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	n, err := p.resolve(ctx, ref)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	if n.Type() != nodeFile {
		return storage.ShareInfo{}, p.wrap("Share", fmt.Errorf("mega: cannot share a folder"))
	}
	link, err := p.client.Share(n)
	if err != nil {
		return storage.ShareInfo{}, p.wrap("Share", err)
	}
	return storage.ShareInfo{URL: link}, nil
}

// mimeOf guesses a MIME type from the extension (MEGA metadata
// does not carry one).
func mimeOf(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".md":
		return "text/plain"
	case ".zip":
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}
