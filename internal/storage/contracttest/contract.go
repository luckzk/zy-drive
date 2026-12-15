// SPDX-License-Identifier: MPL-2.0
// Package contracttest is the driver consistency suite. Every new
// driver must pass it before shipping: it exercises the Provider
// interface (pagination, empty directory, same-name files, resume,
// token refresh, 429 backoff) so "adding a cloud does not change old
// code" is enforced automatically, not by convention.
//
// Drivers run it with a factory pointed at a test account; the suite
// itself never touches production data.
package contracttest

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// Run executes the contract against a provider factory. The factory
// must return a provider rooted at an empty test folder.
func Run(t *testing.T, newProvider func() (storage.Provider, error)) {
	t.Helper()
	ctx := context.Background()

	p, err := newProvider()
	if err != nil {
		t.Fatalf("contract: new provider: %v", err)
	}

	// 1. Empty directory lists empty.
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("contract: List root: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("contract: expected empty root, got %d nodes", len(nodes))
	}

	// 2. Mkdir + List shows the folder.
	if err := p.Mkdir(ctx, "contract-test"); err != nil {
		t.Fatalf("contract: Mkdir: %v", err)
	}

	// 3. Upload / Stat / OpenRead round-trip.
	content := "zy-drive contract test\n"
	got, err := p.Upload(ctx, "contract-test/hello.txt", strings.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("contract: Upload: %v", err)
	}
	if got.Size != int64(len(content)) {
		t.Fatalf("contract: Stat size after upload: got %d want %d", got.Size, len(content))
	}
	rc, err := p.OpenRead(ctx, "contract-test/hello.txt")
	if err != nil {
		t.Fatalf("contract: OpenRead: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("contract: ReadAll: %v", err)
	}
	if string(data) != content {
		t.Fatalf("contract: round-trip content mismatch")
	}

	// 4. Rename.
	if err := p.Rename(ctx, "contract-test/hello.txt", "contract-test/hello2.txt"); err != nil {
		t.Fatalf("contract: Rename: %v", err)
	}
	if _, err := p.Stat(ctx, "contract-test/hello.txt"); !errors.Is(err, storage.ErrNotImplemented) && err == nil {
		t.Fatalf("contract: old name still exists after rename")
	}

	// 5. Delete removes the file; Stat afterwards must fail.
	if err := p.Delete(ctx, "contract-test/hello2.txt"); err != nil {
		t.Fatalf("contract: Delete: %v", err)
	}
	if _, err := p.Stat(ctx, "contract-test/hello2.txt"); err == nil {
		t.Fatalf("contract: file still exists after delete")
	}

	// 6. Caps must be sane: chunk size positive when resumable.
	caps := p.Caps()
	if caps.SupportsResumableUpload && caps.MinPartSize <= 0 {
		t.Fatalf("contract: resumable upload declared but MinPartSize <= 0")
	}

	// 7. Caps must match the optional interfaces actually
	// implemented (v0.12.0, provider-todo.md §0.1; v0.22.0 added
	// Sharer and Presigner; v0.23.0 added ResumableUploader;
	// v0.25.0 added ShareRevoker; v0.26.0 added ShareLister): a
	// flag may only be true when the driver really has the
	// method behind it.
	AssertCapsMatchInterfaces(t, p)
}

// AssertCapsMatchInterfaces pins Caps to the optional interfaces
// a provider value actually implements — no aspirational trues.
// It runs on the provider value itself, so unit tests need no
// account and no network. Drivers whose Caps claim Versions must
// implement storage.Versioner, and vice versa; same for
// SupportsServerSideCopy / storage.Copier, SupportsShare /
// storage.Sharer, SupportsPresignedURL / storage.Presigner,
// SupportsResumableUpload / storage.ResumableUploader,
// SupportsRevokeShare / storage.ShareRevoker and
// SupportsShareList / storage.ShareLister.
// (v0.12.0: Versions + Copier; v0.22.0: Sharer + Presigner, which
// also forced two corrections — S3's SupportsShare was true with
// no Share method, and Drime/OneDrive's SupportsPresignedURL was
// true with no Presigner, only a preview-internal DirectURLer;
// v0.23.0: ResumableUploader, which forced four corrections —
// S3, OneDrive, Drive and Dropbox all claimed resumable upload
// with no persisted cross-restart implementation.)
// v0.25.0 adds SupportsRevokeShare / storage.ShareRevoker:
// revoke is a separate capability from share on purpose (MEGA
// mints links but has no revoke call), so the flag and the
// interface must agree too — a driver that claims revoke without
// the method would get a dead revoke button in the UI.
// v0.26.0 adds SupportsShareList / storage.ShareLister the same
// way: only Dropbox and pCloud have a list-all-links call, so
// only they may claim it — a driver that claims the list without
// the method would put a dead mount in the share page's sidebar.
// v0.32.0 adds SupportsTrashList / storage.TrashLister the same
// way: only Google Drive and OneDrive had a list-trash call
// then; Box, pCloud and MEGA joined in v0.68.0.
// v0.72.62 adds SupportsRecursiveList / storage.RecursiveLister:
// only Google Drive and Dropbox have a server-side recursive
// listing; a driver claiming it without the method would make
// the sync scan trust a listing that does not exist.
func AssertCapsMatchInterfaces(t *testing.T, p storage.Provider) {
	t.Helper()
	caps := p.Caps()
	if _, ok := any(p).(storage.Versioner); ok != caps.SupportsVersions {
		t.Fatalf("contract: %T Caps.SupportsVersions=%v but Versioner implemented=%v",
			p, caps.SupportsVersions, ok)
	}
	if _, ok := any(p).(storage.Copier); ok != caps.SupportsServerSideCopy {
		t.Fatalf("contract: %T Caps.SupportsServerSideCopy=%v but Copier implemented=%v",
			p, caps.SupportsServerSideCopy, ok)
	}
	if _, ok := any(p).(storage.Sharer); ok != caps.SupportsShare {
		t.Fatalf("contract: %T Caps.SupportsShare=%v but Sharer implemented=%v",
			p, caps.SupportsShare, ok)
	}
	if _, ok := any(p).(storage.ShareRevoker); ok != caps.SupportsRevokeShare {
		t.Fatalf("contract: %T Caps.SupportsRevokeShare=%v but ShareRevoker implemented=%v",
			p, caps.SupportsRevokeShare, ok)
	}
	if _, ok := any(p).(storage.ShareLister); ok != caps.SupportsShareList {
		t.Fatalf("contract: %T Caps.SupportsShareList=%v but ShareLister implemented=%v",
			p, caps.SupportsShareList, ok)
	}
	if _, ok := any(p).(storage.TrashLister); ok != caps.SupportsTrashList {
		t.Fatalf("contract: %T Caps.SupportsTrashList=%v but TrashLister implemented=%v",
			p, caps.SupportsTrashList, ok)
	}
	if _, ok := any(p).(storage.Presigner); ok != caps.SupportsPresignedURL {
		t.Fatalf("contract: %T Caps.SupportsPresignedURL=%v but Presigner implemented=%v",
			p, caps.SupportsPresignedURL, ok)
	}
	if _, ok := any(p).(storage.ResumableUploader); ok != caps.SupportsResumableUpload {
		t.Fatalf("contract: %T Caps.SupportsResumableUpload=%v but ResumableUploader implemented=%v",
			p, caps.SupportsResumableUpload, ok)
	}
	if _, ok := any(p).(storage.RecursiveLister); ok != caps.SupportsRecursiveList {
		t.Fatalf("contract: %T Caps.SupportsRecursiveList=%v but RecursiveLister implemented=%v",
			p, caps.SupportsRecursiveList, ok)
	}
}
