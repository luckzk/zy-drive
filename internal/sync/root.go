// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// PrefixedProvider wraps a provider so every ref is resolved under
// a job's sync root. Scan keys are relative to the sync root (see
// Scan), so execution must re-attach the root: a plan item "/a.txt"
// for a job whose source root is "/photos" reads
// "/photos/a.txt" from the provider.
//
// root may be "" or "/" (pass-through), a cloud path ("/photos"),
// or a local pseudo-mount ref ("local:///home/u/photos" — the
// scheme is stripped, the absolute path is the prefix).
func PrefixedProvider(p storage.Provider, rootRef string) storage.Provider {
	root := strings.TrimPrefix(rootRef, "local://")
	root = strings.TrimPrefix(root, "local:")
	root = strings.Trim(root, "/")
	if root == "" {
		return p
	}
	return &prefixedProvider{inner: p, root: root}
}

type prefixedProvider struct {
	inner storage.Provider
	root  string
}

func (p *prefixedProvider) join(ref string) string {
	return "/" + p.root + "/" + strings.Trim(ref, "/")
}

func (p *prefixedProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return p.inner.List(ctx, p.join(ref))
}
func (p *prefixedProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	return p.inner.Stat(ctx, p.join(ref))
}
func (p *prefixedProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	return p.inner.OpenRead(ctx, p.join(ref))
}
func (p *prefixedProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	return p.inner.Upload(ctx, p.join(ref), r, size)
}
func (p *prefixedProvider) Mkdir(ctx context.Context, ref string) error {
	return p.inner.Mkdir(ctx, p.join(ref))
}
func (p *prefixedProvider) Rename(ctx context.Context, src, dst string) error {
	return p.inner.Rename(ctx, p.join(src), p.join(dst))
}
func (p *prefixedProvider) Delete(ctx context.Context, ref string) error {
	return p.inner.Delete(ctx, p.join(ref))
}
func (p *prefixedProvider) Caps() domain.Caps { return p.inner.Caps() }

// ResumeState / UploadResumable forward the resumable-upload
// interface (v0.49.0): without these, the wrapper would hide the
// inner driver's ResumableUploader from the sync runner's type
// assertion, and every sync copy would silently fall back to
// plain Upload. The session is keyed by the joined ref, so the
// persisted session matches the real destination path. When the
// inner driver has no resumable upload, UploadResumable degrades
// to plain Upload reading the same bytes (callers gate on Caps
// first, so this is only a safety net) and ResumeState reports
// nothing confirmed.
func (p *prefixedProvider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if ru, ok := p.inner.(storage.ResumableUploader); ok {
		return ru.ResumeState(ctx, p.join(ref), size)
	}
	return 0, nil
}
func (p *prefixedProvider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	if ru, ok := p.inner.(storage.ResumableUploader); ok {
		return ru.UploadResumable(ctx, p.join(ref), rs, size)
	}
	return p.inner.Upload(ctx, p.join(ref), rs, size)
}

// ListRecursive forwards the recursive-listing interface
// (v0.72.62) under the joined root, like ResumeState above:
// without it the wrapper would hide the inner driver's
// RecursiveLister from a type assertion. Returned paths are
// full display paths including the root prefix, matching
// what List through this wrapper returns. When the inner
// driver has no recursive listing it reports
// ErrNotImplemented and the scan falls back to the walk.
func (p *prefixedProvider) ListRecursive(ctx context.Context, ref string) ([]domain.Node, error) {
	if rl, ok := p.inner.(storage.RecursiveLister); ok {
		return rl.ListRecursive(ctx, p.join(ref))
	}
	return nil, storage.ErrNotImplemented
}

// ListRecursivePaged forwards the paged recursive listing
// under the joined root, page hook unchanged; an inner
// driver with only the plain form still serves it (the hook
// simply never fires between pages it does not expose).
func (p *prefixedProvider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	if pl, ok := p.inner.(storage.PagedRecursiveLister); ok {
		return pl.ListRecursivePaged(ctx, p.join(ref), page)
	}
	if rl, ok := p.inner.(storage.RecursiveLister); ok {
		return rl.ListRecursive(ctx, p.join(ref))
	}
	return nil, storage.ErrNotImplemented
}

var _ storage.Provider = (*prefixedProvider)(nil)
var _ storage.ResumableUploader = (*prefixedProvider)(nil)
var _ storage.RecursiveLister = (*prefixedProvider)(nil)
var _ storage.PagedRecursiveLister = (*prefixedProvider)(nil)

// FileRootProvider wraps a provider whose sync root is a single
// file. Plan item paths are relative to the sync root; for a file
// root the only meaningful item is the file itself, so every ref
// resolves to the root file. This is the execution counterpart of
// Scan seeding a file root by basename: without it PrefixedProvider
// would join the root and the basename ("/a.iso/a.iso") and read a
// path that does not exist.
func FileRootProvider(p storage.Provider, rootRef string) storage.Provider {
	return &fileRootProvider{inner: p, root: rootRef}
}

type fileRootProvider struct {
	inner storage.Provider
	root  string
}

func (p *fileRootProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	n, err := p.inner.Stat(ctx, p.root)
	if err != nil {
		return nil, err
	}
	return []domain.Node{n}, nil
}
func (p *fileRootProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	return p.inner.Stat(ctx, p.root)
}
func (p *fileRootProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	return p.inner.OpenRead(ctx, p.root)
}
func (p *fileRootProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	return p.inner.Upload(ctx, p.root, r, size)
}
func (p *fileRootProvider) Mkdir(ctx context.Context, ref string) error {
	return fmt.Errorf("sync: cannot create a folder under a file sync root")
}
func (p *fileRootProvider) Rename(ctx context.Context, src, dst string) error {
	return fmt.Errorf("sync: cannot rename inside a file sync root")
}
func (p *fileRootProvider) Delete(ctx context.Context, ref string) error {
	return p.inner.Delete(ctx, p.root)
}
func (p *fileRootProvider) Caps() domain.Caps { return p.inner.Caps() }

// ResumeState / UploadResumable forward like PrefixedProvider's,
// resolving every ref to the root file (the same rule Upload
// follows for a file root).
func (p *fileRootProvider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if ru, ok := p.inner.(storage.ResumableUploader); ok {
		return ru.ResumeState(ctx, p.root, size)
	}
	return 0, nil
}
func (p *fileRootProvider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	if ru, ok := p.inner.(storage.ResumableUploader); ok {
		return ru.UploadResumable(ctx, p.root, rs, size)
	}
	return p.inner.Upload(ctx, p.root, rs, size)
}

var _ storage.Provider = (*fileRootProvider)(nil)
var _ storage.ResumableUploader = (*fileRootProvider)(nil)

// RootedProvider wraps a provider for a job's sync root, picking
// the wrapper that matches what the root actually is: a file root
// gets FileRootProvider (every ref is the file itself), a folder
// root gets PrefixedProvider (refs resolve under the folder). A
// Stat failure — or a zero node that names nothing — falls back to
// PrefixedProvider, the old behaviour, so a root a driver cannot
// Stat still runs exactly as before.
func RootedProvider(ctx context.Context, p storage.Provider, rootRef string) storage.Provider {
	if node, err := p.Stat(ctx, rootRef); err == nil && !node.IsDir && node.Name != "" {
		return FileRootProvider(p, rootRef)
	}
	return PrefixedProvider(p, rootRef)
}
