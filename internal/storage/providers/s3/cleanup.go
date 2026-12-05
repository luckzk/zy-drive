// SPDX-License-Identifier: MPL-2.0

package s3

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/luckzk/zy-drive/internal/storage"
)

// Cleanup: aborting abandoned multipart uploads (v0.68.0, P1-5).
//
// Where the residue comes from: an S3 multipart upload keeps its
// already-uploaded parts — and their storage charge — until the
// upload is completed or aborted. Two paths leave one behind:
//
//   - the resumable path (resume.go) deliberately never aborts:
//     aborting would throw resumable work away, and a later
//     attempt resumes from the parts the server still holds;
//   - the plain transfer-manager path aborts on failure, but
//     only when the process lives to see the failure — a crash,
//     a VM reclaim, or a kill -9 leaves the upload orphaned with
//     no local session row pointing at it.
//
// So the residue cannot be cleaned at upload failure/cancel time
// (that would break resume), and it needs a sweep instead. The
// sweep has two entries, both best-effort and both visible:
//
//   - periodic: sync.Runner.ExecuteWithPolicy calls it once per
//     sync run on the destination provider (the Agent runs sync
//     jobs on a schedule, which is the periodic cadence; desktop
//     runs sweep the same way). A failed sweep is logged and
//     never fails the run.
//   - manual: App.CleanupIncompleteUploads /
//     DesktopService.CleanupIncompleteUploads, for on-demand
//     cleanup from the mount. The result counts are returned so
//     the UI can say how many were cleaned and which failed.
//
// Aborting is safe against live resume sessions: the next
// attempt for an aborted UploadId gets NoSuchUpload from
// ListParts, deletes the local session row, and starts fresh
// (resume.go already handles exactly that). It costs at most a
// re-upload, never data loss. The 7-day age gate exists so the
// sweep never touches an upload the user might still be
// resuming, not because aborting would be unsafe.

// DefaultIncompleteUploadAge is how old an incomplete multipart
// upload must be before the sweep aborts it: 7 days, the same age
// the sync spool sweep uses (internal/sync/spool.go). A
// resumable upload interrupted yesterday is still a live session
// the user may retry; a week-old one is abandoned.
const DefaultIncompleteUploadAge = 7 * 24 * time.Hour

// CleanupIncompleteUploads implements
// storage.IncompleteUploadCleaner: it lists the multipart uploads
// still open under this mount's prefix and aborts the ones older
// than olderThan (<= 0 means DefaultIncompleteUploadAge).
// Uploads the server reports without an initiation time are
// skipped, not aborted — their age cannot be proved. A failed
// abort is logged AND recorded in Failed, and the sweep carries
// on with the rest; only a failed listing is a hard error.
func (p *Provider) CleanupIncompleteUploads(ctx context.Context, olderThan time.Duration) (storage.IncompleteUploadCleanup, error) {
	var res storage.IncompleteUploadCleanup
	if olderThan <= 0 {
		olderThan = DefaultIncompleteUploadAge
	}
	cutoff := time.Now().Add(-olderThan)
	prefix := p.prefix
	if prefix != "" {
		// Keys under this mount are prefix + "/" + ref; a bare
		// prefix would also match a sibling prefix ("photos"
		// matches "photos2/").
		prefix += "/"
	}
	paginator := s3.NewListMultipartUploadsPaginator(p.client, &s3.ListMultipartUploadsInput{
		Bucket: aws.String(p.bucket),
		Prefix: aws.String(prefix),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return res, p.wrap("CleanupIncompleteUploads", err)
		}
		for _, u := range page.Uploads {
			key := aws.ToString(u.Key)
			id := aws.ToString(u.UploadId)
			if key == "" || id == "" {
				continue
			}
			res.Found++
			initiated := aws.ToTime(u.Initiated)
			if initiated.IsZero() || initiated.After(cutoff) {
				res.Skipped++
				continue
			}
			if err := p.abortMultipart(ctx, key, id); err != nil {
				reason := fmt.Sprintf("%s：%v", key, err)
				log.Printf("s3: abort incomplete upload key=%s uploadId=%s: %v", key, id, err)
				res.Failed = append(res.Failed, reason)
				continue
			}
			res.Aborted++
		}
	}
	return res, nil
}

// abortMultipart aborts one open upload. An upload the server
// already forgot (NoSuchUpload — a concurrent abort, or a
// completed upload racing the listing) counts as success:
// there is nothing left to abort.
func (p *Provider) abortMultipart(ctx context.Context, key, uploadID string) error {
	_, err := p.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(p.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	if err != nil && isNoSuchUpload(err) {
		return nil
	}
	return p.wrapErr("CleanupIncompleteUploads", err)
}

var _ storage.IncompleteUploadCleaner = (*Provider)(nil)
