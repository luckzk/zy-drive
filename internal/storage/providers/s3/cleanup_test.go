// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/luckzk/zy-drive/internal/storage"
)

// cleanup_test.go — the v0.68.0 P1-5 work: aborting abandoned
// multipart uploads, and folder delete removing the contents
// (capability matrix §5.1). All tests run against the fake S3
// server in s3_test.go; no real bucket is touched.

// openUpload starts a server multipart upload for key and
// returns its UploadId. The upload holds no parts: an open
// upload with zero parts is still listed by
// ListMultipartUploads and still bills, which is exactly the
// residue the sweep cleans.
func openUpload(t *testing.T, p *Provider, key string) string {
	t.Helper()
	out, err := p.client.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload %s: %v", key, err)
	}
	return aws.ToString(out.UploadId)
}

// TestS3CleanupIncompleteUploadsAbortsOldOnly pins the age gate:
// uploads older than olderThan are aborted, a fresh one is left
// alone, and the result counts all three buckets.
func TestS3CleanupIncompleteUploadsAbortsOldOnly(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	if _, ok := any(p).(storage.IncompleteUploadCleaner); !ok {
		t.Fatal("s3 provider must implement storage.IncompleteUploadCleaner")
	}
	old1 := openUpload(t, p, "old1.bin")
	fresh := openUpload(t, p, "fresh.bin")
	old2 := openUpload(t, p, "old2.bin")
	now := time.Now()
	fake.setUploadInitiated(old1, now.Add(-10*24*time.Hour))
	fake.setUploadInitiated(fresh, now.Add(-time.Hour))
	fake.setUploadInitiated(old2, now.Add(-8*24*time.Hour))

	res, err := p.CleanupIncompleteUploads(ctx, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("CleanupIncompleteUploads: %v", err)
	}
	if res.Found != 3 || res.Aborted != 2 || res.Skipped != 1 || len(res.Failed) != 0 {
		t.Fatalf("cleanup result: %+v, want Found 3 Aborted 2 Skipped 1 Failed 0", res)
	}
	if got := fake.abortCount(); got != 2 {
		t.Fatalf("abort calls: got %d, want 2", got)
	}
	if live := fake.liveUploadIDs(); len(live) != 1 || live[0] != fresh {
		t.Fatalf("live uploads after cleanup: %v, want only %s", live, fresh)
	}
}

// TestS3CleanupIncompleteUploadsScopedToMountPrefix pins that a
// mount scoped to a prefix only cleans its own uploads: an old
// upload under a sibling prefix ("other/") must survive, and
// Found only counts what the listing returned.
func TestS3CleanupIncompleteUploadsScopedToMountPrefix(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3ProviderWithPrefix(t, srv.URL, "photos")
	ctx := t.Context()

	// The uploads are opened through a whole-bucket provider so
	// the sibling key really exists outside the mount prefix.
	whole := newTestS3Provider(t, srv.URL)
	mine := openUpload(t, whole, "photos/mine.bin")
	// A sibling prefix that shares the leading letters must not
	// match either ("photos" must not catch "photos2/").
	sibling := openUpload(t, whole, "photos2/sibling.bin")
	other := openUpload(t, whole, "other/other.bin")
	now := time.Now()
	for _, id := range []string{mine, sibling, other} {
		fake.setUploadInitiated(id, now.Add(-10*24*time.Hour))
	}

	res, err := p.CleanupIncompleteUploads(ctx, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("CleanupIncompleteUploads: %v", err)
	}
	if res.Found != 1 || res.Aborted != 1 || res.Skipped != 0 || len(res.Failed) != 0 {
		t.Fatalf("cleanup result: %+v, want Found 1 Aborted 1 Skipped 0 Failed 0", res)
	}
	if live := fake.liveUploadIDs(); len(live) != 2 || live[0] != sibling || live[1] != other {
		t.Fatalf("live uploads after cleanup: %v, want [%s %s]", live, sibling, other)
	}
}

// TestS3CleanupIncompleteUploadsAbortFailureReported pins the
// no-silent-failure rule: one abort failing must not stop the
// sweep, must be named in Failed, and the other upload must
// still be aborted.
func TestS3CleanupIncompleteUploadsAbortFailureReported(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	bad := openUpload(t, p, "bad.bin")
	good := openUpload(t, p, "good.bin")
	now := time.Now()
	fake.setUploadInitiated(bad, now.Add(-10*24*time.Hour))
	fake.setUploadInitiated(good, now.Add(-10*24*time.Hour))
	fake.failAbort = map[string]bool{bad: true}

	res, err := p.CleanupIncompleteUploads(ctx, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("CleanupIncompleteUploads must not fail the call on a per-upload abort failure: %v", err)
	}
	if res.Found != 2 || res.Aborted != 1 || len(res.Failed) != 1 {
		t.Fatalf("cleanup result: %+v, want Found 2 Aborted 1 Failed 1", res)
	}
	if !strings.Contains(res.Failed[0], "bad.bin") {
		t.Fatalf("Failed entry %q must name the key that failed", res.Failed[0])
	}
	if live := fake.liveUploadIDs(); len(live) != 1 || live[0] != bad {
		t.Fatalf("live uploads after cleanup: %v, want only %s", live, bad)
	}
}

// TestS3CleanupIncompleteUploadsEmpty pins the no-op: a bucket
// with no open uploads cleans nothing and fails nothing.
func TestS3CleanupIncompleteUploadsEmpty(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)

	res, err := p.CleanupIncompleteUploads(t.Context(), 0)
	if err != nil {
		t.Fatalf("CleanupIncompleteUploads: %v", err)
	}
	if res.Found != 0 || res.Aborted != 0 || res.Skipped != 0 || len(res.Failed) != 0 {
		t.Fatalf("cleanup result on an empty bucket: %+v, want all zero", res)
	}
}

// TestS3CleanupIncompleteUploadsZeroAgeMeansDefault pins that
// olderThan <= 0 takes the 7-day default, not "abort
// everything": an hour-old upload must survive a 0-age call.
func TestS3CleanupIncompleteUploadsZeroAgeMeansDefault(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	fresh := openUpload(t, p, "fresh.bin")
	fake.setUploadInitiated(fresh, time.Now().Add(-time.Hour))

	res, err := p.CleanupIncompleteUploads(ctx, 0)
	if err != nil {
		t.Fatalf("CleanupIncompleteUploads: %v", err)
	}
	if res.Found != 1 || res.Skipped != 1 || res.Aborted != 0 {
		t.Fatalf("cleanup result: %+v, want Found 1 Skipped 1 Aborted 0", res)
	}
	if live := fake.liveUploadIDs(); len(live) != 1 || live[0] != fresh {
		t.Fatalf("live uploads after cleanup: %v, want only %s", live, fresh)
	}
}

// TestS3DeleteFolderRemovesContents pins the §5.1 fix: deleting
// a folder removes the placeholder AND every object under the
// prefix, including nested ones — and nothing outside it.
func TestS3DeleteFolderRemovesContents(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	if err := p.Mkdir(ctx, "sub"); err != nil {
		t.Fatalf("Mkdir sub: %v", err)
	}
	for _, ref := range []string{"sub/a.txt", "sub/nested/b.txt", "top.txt"} {
		if _, err := p.Upload(ctx, ref, strings.NewReader("x"), 1); err != nil {
			t.Fatalf("Upload %s: %v", ref, err)
		}
	}
	if err := p.Delete(ctx, "sub"); err != nil {
		t.Fatalf("Delete sub: %v", err)
	}
	for _, ref := range []string{"sub", "sub/a.txt", "sub/nested/b.txt"} {
		if _, err := p.Stat(ctx, ref); err == nil {
			t.Fatalf("Stat %s: still exists after folder delete", ref)
		}
	}
	if _, err := p.Stat(ctx, "top.txt"); err != nil {
		t.Fatalf("Stat top.txt after folder delete: %v (a sibling must survive)", err)
	}
	if got := fake.deleteObjectsCount(); got != 1 {
		t.Fatalf("DeleteObjects calls: got %d, want 1 batch for the folder contents", got)
	}
}

// TestS3DeleteFileLeavesNamePrefixedSibling pins the prefix
// boundary: deleting "a.txt" must not touch "a.txt2" (a longer
// key that merely starts with the same letters), and the
// file-delete path must not call DeleteObjects at all.
func TestS3DeleteFileLeavesNamePrefixedSibling(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	for _, ref := range []string{"a.txt", "a.txt2"} {
		if _, err := p.Upload(ctx, ref, strings.NewReader("x"), 1); err != nil {
			t.Fatalf("Upload %s: %v", ref, err)
		}
	}
	if err := p.Delete(ctx, "a.txt"); err != nil {
		t.Fatalf("Delete a.txt: %v", err)
	}
	if _, err := p.Stat(ctx, "a.txt"); err == nil {
		t.Fatal("a.txt still exists after delete")
	}
	if _, err := p.Stat(ctx, "a.txt2"); err != nil {
		t.Fatalf("Stat a.txt2 after deleting a.txt: %v (a name-prefixed sibling must survive)", err)
	}
	if got := fake.deleteObjectsCount(); got != 0 {
		t.Fatalf("DeleteObjects calls: got %d, want 0 (a file delete is one DeleteObject)", got)
	}
}

// TestS3DeleteFileAndFolderShareKey pins the documented
// ambiguity: S3 lets a file "sub" and a folder "sub/" coexist,
// and deleting the ref removes both — the prefix wins when
// children exist.
func TestS3DeleteFileAndFolderShareKey(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	if _, err := p.Upload(ctx, "sub", strings.NewReader("x"), 1); err != nil {
		t.Fatalf("Upload sub (file): %v", err)
	}
	if _, err := p.Upload(ctx, "sub/inner.txt", strings.NewReader("x"), 1); err != nil {
		t.Fatalf("Upload sub/inner.txt: %v", err)
	}
	if err := p.Delete(ctx, "sub"); err != nil {
		t.Fatalf("Delete sub: %v", err)
	}
	for _, ref := range []string{"sub", "sub/inner.txt"} {
		if _, err := p.Stat(ctx, ref); err == nil {
			t.Fatalf("Stat %s: still exists after delete", ref)
		}
	}
}

// TestS3DeleteFolderReportsPartialFailure pins that a folder
// delete is never silently partial: when DeleteObjects reports
// a per-key failure, Delete fails naming the key, and the
// keys that could be deleted are still gone.
func TestS3DeleteFolderReportsPartialFailure(t *testing.T) {
	fake := newFakeS3()
	fake.failDeleteKeys = map[string]bool{"sub/stuck.txt": true}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	for _, ref := range []string{"sub/a.txt", "sub/stuck.txt"} {
		if _, err := p.Upload(ctx, ref, strings.NewReader("x"), 1); err != nil {
			t.Fatalf("Upload %s: %v", ref, err)
		}
	}
	err := p.Delete(ctx, "sub")
	if err == nil {
		t.Fatal("Delete of a folder with a failing child must fail")
	}
	if !strings.Contains(err.Error(), "sub/stuck.txt") {
		t.Fatalf("Delete error %q must name the failed key", err.Error())
	}
	if _, err := p.Stat(ctx, "sub/a.txt"); err == nil {
		t.Fatal("sub/a.txt still exists: the deletable child must still be deleted")
	}
	if _, err := p.Stat(ctx, "sub/stuck.txt"); err != nil {
		t.Fatal("sub/stuck.txt is gone: the failed child must stay")
	}
}

// TestS3DeleteRootRefused pins the guard: deleting the bucket
// root would list the whole mount as a prefix, so it is
// refused outright — and nothing is deleted.
func TestS3DeleteRootRefused(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	if _, err := p.Upload(ctx, "keep.txt", strings.NewReader("x"), 1); err != nil {
		t.Fatalf("Upload keep.txt: %v", err)
	}
	for _, ref := range []string{"", "/"} {
		if err := p.Delete(ctx, ref); err == nil {
			t.Fatalf("Delete(%q) must fail", ref)
		}
	}
	if _, err := p.Stat(ctx, "keep.txt"); err != nil {
		t.Fatalf("Stat keep.txt after refused root deletes: %v (nothing may be deleted)", err)
	}
}
