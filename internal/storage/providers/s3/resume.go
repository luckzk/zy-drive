// SPDX-License-Identifier: MPL-2.0

package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// Resume: UploadResumable + ResumeState for S3 multipart uploads
// (v0.23.0).
//
// How it works: the first attempt creates a server multipart
// upload (CreateMultipartUpload) and persists its UploadId in
// SQLite together with every finished part number, the ETag the
// server returned for it, and the MD5 of the bytes that were
// sent. A later attempt (same mount, same ref, same size) loads
// that session, asks the server which parts it still has
// (ListParts), re-hashes the local ranges of those parts, and
// uploads only the parts that are missing or whose bytes — local
// or server-side — changed. On success the session row is
// deleted; on failure it stays, so the next attempt resumes
// again. The session is never aborted by this path.
//
// S3 documents no expiry for a multipart UploadId, so ExpiresAt
// stays nil. An UploadId the server no longer knows (ListParts
// 404 NoSuchUpload) is treated as dead: the local session is
// deleted and a fresh upload is created, re-uploading every part.
// The old server-side upload is left to expire on its own;
// nothing is ever aborted or deleted server-side by this path,
// so an abandoned multipart upload keeps its already-uploaded
// parts (and their storage charge) until S3's own lifecycle
// rules — or the user — clean it up.
//
// Verification is two-sided. The server's part list is the truth
// for "what is stored", but it is trusted only when it agrees
// with the local record on BOTH counts: the part's size must
// match, the server ETag must equal the ETag recorded when the
// part was uploaded (an ETag that changed means the server's
// copy is no longer the bytes we sent), and the local range must
// still hash to the MD5 recorded at send time (a same-size local
// edit between attempts must never mix old parts with new ones).
// A part failing any check is re-uploaded. The MD5 check uses
// the hash recorded locally, never the server's ETag as a hash:
// for a multipart part the ETag IS an MD5 on S3/R2, but other
// S3-compatible stores may return something else, and the local
// hash works either way.

// sessionIDFor derives the local session id from (mount, ref,
// size): the same file retried after a restart finds the same
// session. The id is only a local key; the server session is
// RemoteID (the multipart UploadId).
func sessionIDFor(mountID, ref string, size int64) string {
	h := sha256.Sum256([]byte(mountID + "\x00" + ref + "\x00" + strconv.FormatInt(size, 10)))
	return "s3-" + hex.EncodeToString(h[:])
}

// resumeLock serialises UploadResumable per ref. The returned
// function releases the lock; callers must defer it.
func (p *Provider) resumeLock(ref string) func() {
	p.resumeMu.Lock()
	mu, ok := p.resumeLocks[ref]
	if !ok {
		mu = &sync.Mutex{}
		p.resumeLocks[ref] = mu
	}
	p.resumeMu.Unlock()
	mu.Lock()
	return func() { mu.Unlock() }
}

// isNoSuchUpload reports whether err is S3's "unknown multipart
// upload" failure: the server forgot the UploadId, so the local
// session is dead and a fresh upload must be created.
func isNoSuchUpload(err error) bool {
	var nsu *types.NoSuchUpload
	if errors.As(err, &nsu) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload"
}

// serverPart is one part ListParts reports the server holding.
type serverPart struct {
	ETag string
	Size int64
}

// listParts asks the server which parts of a multipart upload it
// still holds. The returned map is part number -> server ETag +
// size (both opaque for the complete call, except the size, which
// the verifier compares against the expected part size). A
// NoSuchUpload error means the server forgot the upload.
func (p *Provider) listParts(ctx context.Context, key, uploadID string) (map[int]serverPart, error) {
	paginator := s3.NewListPartsPaginator(p.client, &s3.ListPartsInput{
		Bucket:   aws.String(p.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	out := map[int]serverPart{}
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, p.wrap("Upload", err)
		}
		for _, pt := range page.Parts {
			n := int(aws.ToInt32(pt.PartNumber))
			if n > 0 {
				out[n] = serverPart{ETag: aws.ToString(pt.ETag), Size: aws.ToInt64(pt.Size)}
			}
		}
	}
	return out, nil
}

// verifyDoneParts keeps only the server-reported parts whose
// stored copy still matches on every count: same size, same
// ETag as recorded at upload time, and local bytes still hashing
// to the recorded MD5. Anything else is dropped and re-uploaded.
// The returned map is part number -> server ETag, for the
// complete call. Reads use Seek+Read on purpose, not
// SectionReader: the app layer wraps the source in a
// resumableReader that counts only ReadAt (the upload path)
// toward progress and the limiter. Verification reads are local
// disk reads — they must not move the progress bar or consume
// the rate budget. (The part loop below reads through
// SectionReader, i.e. ReadAt, and is counted.)
func (p *Provider) verifyDoneParts(rs storage.SeekableSource, s *upload.Session, server map[int]serverPart) (map[int]string, error) {
	done := make(map[int]string, len(server))
	for n, sp := range server {
		if n < 1 || n > len(s.Parts) {
			continue
		}
		part := s.Parts[n-1]
		if sp.Size != part.Size {
			// The server's part is not the size this part
			// should be — not the bytes we sent.
			continue
		}
		if part.ETag != "" && part.ETag != sp.ETag {
			// The server's copy changed since we uploaded
			// it (or it was never ours): re-upload.
			continue
		}
		if part.MD5 == "" {
			// No local record of what was sent (a session
			// from before hashes were recorded, or a
			// hand-edited row): unverified means re-upload,
			// never trust.
			continue
		}
		if part.HashAlgo != "" && part.HashAlgo != upload.HashMD5 {
			// A hash algorithm this driver never records
			// (a hand-edited row): unverified means
			// re-upload, never trust. The ETag is compared
			// through PartState.ETag above, never through
			// the hash field.
			continue
		}
		if _, err := rs.Seek(int64(n-1)*minPartSize, io.SeekStart); err != nil {
			return nil, p.wrap("Upload", err)
		}
		h := md5.New()
		if _, err := io.CopyN(h, rs, part.Size); err != nil {
			return nil, p.wrap("Upload", err)
		}
		if hex.EncodeToString(h.Sum(nil)) == part.MD5 {
			done[n] = sp.ETag
		}
		// Mismatch: the local file changed since this part was
		// uploaded (same size, different bytes) — re-upload it.
	}
	return done, nil
}

// createMultipart starts a server multipart upload and returns
// its UploadId.
func (p *Provider) createMultipart(ctx context.Context, key string) (string, error) {
	input := &s3.CreateMultipartUploadInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(key),
	}
	if ct := imageContentType(key); ct != "" {
		input.ContentType = aws.String(ct)
	}
	out, err := p.client.CreateMultipartUpload(ctx, input)
	if err != nil {
		return "", p.wrap("Upload", err)
	}
	id := aws.ToString(out.UploadId)
	if id == "" {
		return "", p.wrap("Upload", fmt.Errorf("s3: CreateMultipartUpload returned an empty UploadId"))
	}
	return id, nil
}

// uploadPart uploads one part and returns the ETag the server
// assigned it.
func (p *Provider) uploadPart(ctx context.Context, key, uploadID string, number int, chunk []byte) (string, error) {
	out, err := p.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:     aws.String(p.bucket),
		Key:        aws.String(key),
		UploadId:   aws.String(uploadID),
		PartNumber: aws.Int32(int32(number)),
		Body:       bytes.NewReader(chunk),
	})
	if err != nil {
		return "", p.wrap("Upload", err)
	}
	return aws.ToString(out.ETag), nil
}

// completeMultipart finishes the upload with the ETags of all
// parts, in part-number order. Every part must be done and carry
// an ETag; a missing one is a driver bug, not a server error.
func (p *Provider) completeMultipart(ctx context.Context, key string, s *upload.Session) error {
	parts := make([]types.CompletedPart, 0, len(s.Parts))
	for _, part := range s.Parts {
		if !part.Done {
			return p.wrap("Upload", fmt.Errorf("s3: cannot complete multipart upload: part %d not uploaded", part.Number))
		}
		if part.ETag == "" {
			return p.wrap("Upload", fmt.Errorf("s3: cannot complete multipart upload: part %d has no ETag", part.Number))
		}
		parts = append(parts, types.CompletedPart{
			ETag:       aws.String(part.ETag),
			PartNumber: aws.Int32(int32(part.Number)),
		})
	}
	_, err := p.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(p.bucket),
		Key:             aws.String(key),
		UploadId:        aws.String(s.RemoteID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	return p.wrapErr("Upload", err)
}

// ResumeState reports how many bytes are already confirmed
// uploaded for (ref, size), from the persisted session. 0 means
// "nothing to resume" (no store, no session, a foreign or
// non-resumable session, or an empty one) — never an error for a
// missing session.
func (p *Provider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if p.store == nil || p.mountID == "" || size < 0 {
		return 0, nil
	}
	s, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return 0, p.wrap("Upload", err)
	}
	if s == nil || !s.IsResumable() {
		return 0, nil
	}
	if s.Provider != "" && s.Provider != "s3" {
		return 0, nil
	}
	return s.DoneBytes(), nil
}

// UploadResumable implements storage.ResumableUploader for S3.
// It uploads only the parts that are not already confirmed on the
// server, resuming a persisted session when one exists. Small
// files (<= 5 MiB), unknown sizes, and mounts without a resume
// store fall back to plain Upload (transfer manager, no persisted
// session) — resume is only meaningful for large files from a
// seekable source with a store to remember them in. The 5 MiB
// boundary is the S3 multipart minimum part size: a file of
// exactly 5 MiB is a single part, and a single part has nothing
// to resume, so it takes the plain path like Drive's exactly-
// 5 MiB files do — the boundary is "<= small" on every driver
// whose limit is a part-size minimum (see R8).
func (p *Provider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	if size < 0 || size <= minPartSize || p.store == nil || p.mountID == "" {
		return p.Upload(ctx, ref, rs, size)
	}

	unlock := p.resumeLock(ref)
	defer unlock()

	key := p.key(ref)

	// Load the persisted session, if any, and reconcile it with
	// the server. The server's part list is the truth for "what
	// is stored"; the local ETags and MD5s are the truth for
	// "the bytes are still the same".
	var s *upload.Session
	stored, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if stored != nil {
		switch {
		case stored.Provider != "" && stored.Provider != "s3":
			// Another driver's session on the same key:
			// never resume it.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		case stored.RemoteID == "" || stored.TotalSize != size ||
			stored.PartSize != minPartSize || !stored.IsResumable():
			// Stale row (an interrupted create that never got
			// a server session, a part size from an older
			// build, or a finished/expired row): forget it
			// and start fresh below.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		case stored.ExpiresAt != nil && stored.ExpiresAt.Before(time.Now()):
			// S3 UploadIds do not expire, so this never
			// fires for rows this driver wrote; a row that
			// somehow carries a past expiry is dead all the
			// same — delete and start fresh, exactly like a
			// server-reported "unknown session".
			_ = p.store.DeleteSession(p.mountID, ref, size)
		default:
			server, err := p.listParts(ctx, key, stored.RemoteID)
			switch {
			case err != nil && isNoSuchUpload(err):
				// Session expired server-side: forget it and
				// start fresh below. The old server upload
				// is left to expire on its own — never abort.
				_ = p.store.DeleteSession(p.mountID, ref, size)
			case err != nil:
				// Transient failure (network, 5xx, 429):
				// keep the local session and fail the
				// attempt — retrying later is cheaper than
				// rebuilding from scratch.
				return domain.Node{}, err
			default:
				done, err := p.verifyDoneParts(rs, stored, server)
				if err != nil {
					return domain.Node{}, err
				}
				// The verified set is the ONLY truth now: a
				// part the server has but whose bytes changed,
				// and a part the local record claims but the
				// server lost, both go back to not-done and are
				// re-uploaded below.
				stored.ResetDone(done)
				if err := p.store.SaveSession(p.mountID, stored); err != nil {
					return domain.Node{}, p.wrap("Upload", err)
				}
				s = stored
			}
		}
	}

	if s == nil {
		uploadID, err := p.createMultipart(ctx, key)
		if err != nil {
			return domain.Node{}, err
		}
		ns, err := upload.NewSession(sessionIDFor(p.mountID, ref, size), ref, size, minPartSize)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		ns.RemoteID = uploadID
		ns.Provider = "s3" // v0.23.0: marks the owning driver in upload_sessions.provider
		// The UploadId is also mirrored in Meta, so a reader
		// that only has the blob can still recover it.
		// ExpiresAt stays nil: S3 multipart UploadIds do not
		// expire server-side.
		ns.SetMeta("uploadId", uploadID)
		if err := p.store.SaveSession(p.mountID, ns); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		s = ns
	}

	// Upload the missing parts. The MD5 of each part is recorded
	// BEFORE its PUT and persisted, so a crash between PUT and
	// MarkDone still leaves a verifiable record; after each
	// successful PUT the session is saved again, so a crash loses
	// at most the part in flight.
	for _, part := range s.Parts {
		if part.Done {
			continue
		}
		if err := ctx.Err(); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		chunk := make([]byte, part.Size)
		sr := io.NewSectionReader(rs, int64(part.Number-1)*minPartSize, part.Size)
		if _, err := io.ReadFull(sr, chunk); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		sum := md5.Sum(chunk)
		md5hex := hex.EncodeToString(sum[:])
		s.SetPartHash(part.Number, upload.HashMD5, md5hex)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		etag, err := p.uploadPart(ctx, key, s.RemoteID, part.Number, chunk)
		if err != nil {
			// The session stays persisted: the next attempt
			// resumes from here. Never abort — the server
			// still has the parts, and aborting would throw
			// the work away.
			return domain.Node{}, err
		}
		s.MarkUploaded(part.Number, etag, md5hex)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
	}

	if err := p.completeMultipart(ctx, key, s); err != nil {
		// The session stays persisted: the next attempt resumes
		// from here (all parts verified, complete retried).
		// Never abort.
		return domain.Node{}, err
	}
	// Complete is not proof on its own: verify the finished
	// object is really the whole file before deleting the
	// session and reporting success — a truncated completion
	// must fail here, not upload "successfully". On a mismatch
	// (or a Stat failure) the session stays persisted, so the
	// next attempt reconciles with the server (ListParts
	// answers NoSuchUpload for a completed upload) and starts
	// fresh instead of trusting the row.
	node, err := p.Stat(ctx, ref)
	if err != nil {
		return domain.Node{}, err
	}
	if node.Size != size {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"s3: size mismatch after complete: S3 says %d, local is %d",
			node.Size, size))
	}
	_ = p.store.DeleteSession(p.mountID, ref, size)
	return node, nil
}
