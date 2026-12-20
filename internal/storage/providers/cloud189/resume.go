// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// resume.go — ResumableUploader for 189 multipart uploads
// (plan §2.7/§5 Phase 4), following Drime's resume.go and
// Drive's fingerprint pattern:
//
// The first attempt creates a server session (initMultiUpload)
// and persists it in SQLite together with every finished part
// number and the MD5 of the bytes that were sent. A later
// attempt (same mount, same ref, same size) loads that session,
// asks the server how many bytes it already holds
// (getUploadFileStatus), re-hashes the local ranges of those
// parts, and uploads only the parts that are missing or whose
// local bytes changed. On success the session row is deleted;
// on failure it stays, so the next attempt resumes again — the
// session is never aborted by this path.
//
// The fingerprint (size + source mtime + SHA-256 of the first
// 1 MiB) guards the resume: a file edited in place between
// attempts fingerprints differently, and the session is
// discarded instead of resumed. The per-part MD5 check is the
// second line of defence — it catches edits beyond the first
// 1 MiB, which the fingerprint cannot see — and it is also what
// makes the commit hashes safe: on a resumed session the
// whole-file MD5 is recomputed from the current bytes before
// commit, because a change in a not-yet-uploaded part is
// invisible to verification but would still break the commit's
// fileMd5.

// singlePartMax is the largest single-part file: at or below
// one CAS slice (10 MiB) there is nothing to resume — a failed
// part is re-sent whole either way — so UploadResumable falls
// back to plain Upload.
const singlePartMax = 10 << 20

// metaFileMD5 / metaSliceMD5 are the Session.Meta keys for the
// commit hashes, recorded at session creation from the
// hashes computed for the rapid check.
const (
	metaFileMD5  = "fileMd5"
	metaSliceMD5 = "sliceMd5"
)

// errUploadSessionGone marks a server-side upload session the
// server no longer knows: the local row is discarded and a
// fresh session is created. The old server-side upload is left
// to expire on its own; nothing is ever deleted from the server
// by this path.
var errUploadSessionGone = errors.New("cloud189: 上传会话已过期")

// sessionIDFor derives the local session id from (mount, ref,
// size): the same file retried after a restart finds the same
// session. The id is only a local key; the server session is
// RemoteID (uploadFileId).
func sessionIDFor(mountID, ref string, size int64) string {
	h := sha256.Sum256([]byte(mountID + "\x00" + ref + "\x00" + strconv.FormatInt(size, 10)))
	return "cloud189-" + hex.EncodeToString(h[:])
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

// getUploadFileStatus is GET {API}/getUploadFileStatus.action
// (family: /family/file/getFamilyFileStatus.action + familyId)
// (plan §2.7): the server's byte cursor for an upload session —
// dataSize + size (the reference's GetSize). A business error
// means the server no longer knows the session:
// errUploadSessionGone. A transport failure passes through so
// the caller can keep the local session and fail the attempt.
//
// NOTE (mock-level assumption, Phase 6 probe): this endpoint
// belongs to the old createUploadFile flow in the reference;
// that a multipart uploadFileId answers here is unproven
// against a real account. If it does not, ResumeState and
// UploadResumable must fall back to trusting the local part
// record instead of the server cursor.
func (p *Provider) getUploadFileStatus(ctx context.Context, uploadFileID string) (int64, error) {
	q := url.Values{
		"uploadFileId": {uploadFileID},
		"resumePolicy": {"1"},
	}
	statusPath := "/getUploadFileStatus.action"
	if p.family {
		// Family: /family/file/getFamilyFileStatus.action
		// with familyId (plan §2.7).
		statusPath = "/family/file/getFamilyFileStatus.action"
		q.Set("familyId", p.familyID)
	}
	var resp GetUploadFileStatusResp
	if _, err := p.api.get(ctx, statusPath, q, &resp); err != nil {
		if isBusinessError(err) {
			return 0, errUploadSessionGone
		}
		return 0, err
	}
	return resp.DataSize + resp.Size, nil
}

// fingerprint builds the resume fingerprint of the source file:
// upload.ComputeFingerprint(size, modTime, head). The mtime
// comes from Stat when the source can report one (*os.File, and
// the app layer's counting source, which forwards Stat to the
// file it wraps); a source that cannot Stat falls back to the
// zero time — the head hash (first 1 MiB) plus the per-part MD5
// verification still catch any same-size edit. The head is read
// with Seek+Read on purpose, not ReadAt: the app layer wraps
// the source in a counting source that counts only ReadAt toward
// progress and the limiter, and a fingerprint read must not move
// the progress bar or consume the rate budget. The original
// offset is restored before returning.
func (p *Provider) fingerprint(rs storage.SeekableSource, size int64) (string, error) {
	cur, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", err
	}
	defer func() { _, _ = rs.Seek(cur, io.SeekStart) }()
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	headSize := size
	if headSize > 1<<20 {
		headSize = 1 << 20
	}
	head := make([]byte, headSize)
	if _, err := io.ReadFull(rs, head); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	var modTime time.Time
	if st, ok := rs.(interface{ Stat() (os.FileInfo, error) }); ok {
		if fi, serr := st.Stat(); serr == nil {
			modTime = fi.ModTime()
		}
		// A Stat failure is not fatal: the fingerprint falls
		// back to size + head hash.
	}
	return upload.ComputeFingerprint(size, modTime, head), nil
}

// seekOnlyReaderAt adapts a SeekableSource to io.ReaderAt via
// Seek+Read, never ReadAt: the app layer wraps the source in a
// counting source that counts only ReadAt toward upload
// progress and the split rates. The hash pass is a local disk
// read — through ReadAt it counted the whole file as uploaded
// at disk speed before the first part PUT, and the real PUTs
// then counted nothing (high-water mark already at size).
// Sequential use only (hashParts reads parts in order).
type seekOnlyReaderAt struct{ rs storage.SeekableSource }

func (a seekOnlyReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if _, err := a.rs.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(a.rs, p)
}

// verifyUploadedPrefix keeps only the whole parts that the
// server reports as received AND whose local bytes still hash
// to the MD5 recorded when they were sent. received is the
// server's byte cursor; only whole parts count (a partial
// trailing part is never confirmed). The walk stops at the
// first part that fails either check, so everything after it is
// re-uploaded from its part boundary: the cursor is a
// contiguous prefix, and a failed part means the prefix ends
// there. The returned map is part number -> "" (189 reports no
// per-part etag; ResetDone only needs the keys).
func (p *Provider) verifyUploadedPrefix(rs storage.SeekableSource, s *upload.Session, received int64) (map[int]string, error) {
	done := make(map[int]string)
	whole := int(received / s.PartSize)
	if whole > len(s.Parts) {
		whole = len(s.Parts)
	}
	for i := 0; i < whole; i++ {
		part := s.Parts[i]
		if part.MD5 == "" {
			break // a hash this driver did not record: cannot verify, re-upload
		}
		// Seek+Read on purpose, not SectionReader: the app
		// layer wraps the source in a counting source that
		// counts only ReadAt toward progress and the limiter.
		// Verification reads are local disk reads — they must
		// not move the progress bar or consume the rate
		// budget. (The part loop below reads through
		// SectionReader, i.e. ReadAt, and is counted.)
		if _, err := rs.Seek(int64(i)*s.PartSize, io.SeekStart); err != nil {
			return nil, p.wrap("Upload", err)
		}
		h := md5.New()
		if _, err := io.CopyN(h, rs, part.Size); err != nil {
			return nil, p.wrap("Upload", err)
		}
		if hex.EncodeToString(h.Sum(nil)) != part.MD5 {
			break // local bytes changed since this part was sent
		}
		done[part.Number] = ""
	}
	return done, nil
}

// validStoredSession reports whether a persisted session may be
// reconciled with the server at all. A row that fails any check
// is stale: the caller deletes it and starts fresh. Rows
// without a fingerprint (written before fingerprints existed)
// skip that check and rely on the server query + per-part MD5
// verification, as before.
func validStoredSession(s *upload.Session, size, sliceSize int64, fingerprint string) bool {
	if s == nil || !s.IsResumable() {
		return false
	}
	if s.Provider != "" && s.Provider != "cloud189" {
		return false
	}
	if s.RemoteID == "" || s.TotalSize != size || s.PartSize != sliceSize || !s.PartsValid() {
		return false
	}
	if s.Fingerprint != "" && fingerprint != "" && s.Fingerprint != fingerprint {
		return false
	}
	return true
}

// ResumeState reports how many bytes are already confirmed
// uploaded for (ref, size), from the persisted session reconciled
// with the server cursor. 0 means "nothing to resume" (no store,
// no session, a changed file, or an expired server session) —
// never an error for a missing session. A transient status-query
// failure falls back to the local record: the sync runner treats
// this as best-effort progress seeding.
func (p *Provider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if p.store == nil || p.mountID == "" || size < 0 {
		return 0, nil
	}
	s, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return 0, p.wrap("Upload", err)
	}
	if s == nil || s.RemoteID == "" {
		return 0, nil
	}
	fp := ""
	// No fingerprint to compare: ResumeState has no source to
	// read, so the changed-file check cannot run here — it runs
	// in UploadResumable, which holds the source. The empty
	// fingerprint skips that check in validStoredSession.
	if !validStoredSession(s, size, casSliceSize(size), fp) {
		return 0, nil
	}
	uploaded, err := p.getUploadFileStatus(ctx, s.RemoteID)
	switch {
	case err == nil:
		whole := int(uploaded / s.PartSize)
		if whole > len(s.Parts) {
			whole = len(s.Parts)
		}
		var n int64
		for i := 0; i < whole; i++ {
			n += s.Parts[i].Size
		}
		return n, nil
	case errors.Is(err, errUploadSessionGone):
		// The server forgot the session: forget the row too,
		// so the next attempt starts fresh.
		_ = p.store.DeleteSession(p.mountID, ref, size)
		return 0, nil
	default:
		return s.DoneBytes(), nil
	}
}

// UploadResumable implements storage.ResumableUploader for 189.
// It uploads only the parts that are not already confirmed on
// the server, resuming a persisted session when one exists.
// Small files (one part), unknown sizes, and mounts without a
// resume store fall back to plain Upload (fresh session, abort
// on failure) — resume is only meaningful for multi-part files
// from a seekable source with a store to remember them in.
func (p *Provider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	// Pre-flight refusal (Phase 6 small fix 1): same cap as
	// Upload — the multi-part path below bypasses Upload, so
	// it needs its own gate, before any session is created.
	if size > maxFileSize {
		return domain.Node{}, p.wrap("Upload", errFileTooLarge)
	}
	if size < 0 || size <= singlePartMax || p.store == nil || p.mountID == "" {
		return p.Upload(ctx, ref, rs, size)
	}
	parentRef, name := splitParentRef(ref)
	if name == "" || name == "/" || name == "." {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("cloud189: 文件名无效：%q", ref))
	}
	parentID, err := p.resolve(ctx, "Upload", parentRef)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	sliceSize := casSliceSize(size)

	unlock := p.resumeLock(ref)
	defer unlock()

	fp, err := p.fingerprint(rs, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}

	// Load the persisted session, if any, and reconcile it with
	// the server. The server's byte cursor is the truth for
	// "what is stored"; the local MD5s are the truth for "the
	// bytes are still the same".
	var s *upload.Session
	resumed := false
	stored, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if stored != nil {
		if !validStoredSession(stored, size, sliceSize, fp) {
			// Stale row (a changed file, an interrupted
			// create that never got a server session, or a
			// part size from an older build): forget it and
			// start fresh below.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		} else {
			uploaded, err := p.getUploadFileStatus(ctx, stored.RemoteID)
			switch {
			case errors.Is(err, errUploadSessionGone):
				// Session expired server-side: forget it and
				// start fresh below. The old server upload is
				// left to expire on its own.
				_ = p.store.DeleteSession(p.mountID, ref, size)
			case err != nil:
				// Transient failure (network, 5xx, 429): keep
				// the local session and fail the attempt —
				// retrying later is cheaper than rebuilding
				// from scratch.
				return domain.Node{}, err
			default:
				done, err := p.verifyUploadedPrefix(rs, stored, uploaded)
				if err != nil {
					return domain.Node{}, err
				}
				// The verified set is the ONLY truth now: a
				// part the server has but whose bytes changed,
				// and a part the local record claims but the
				// server lost, both go back to not-done and are
				// re-uploaded below. (Merely adding the verified
				// flags would keep the stale Done flags from the
				// loaded row — exactly the silent-corruption
				// case the MD5 check exists to prevent.)
				stored.ResetDone(done)
				if err := p.store.SaveSession(p.mountID, stored); err != nil {
					return domain.Node{}, p.wrap("Upload", err)
				}
				s = stored
				resumed = true
			}
		}
	}

	var fileMD5, sliceMD5 string
	if s == nil {
		// Fresh session: hash once (the rapid check needs the
		// hashes), then try rapid before creating any session
		// row — a hit means there is nothing to resume.
		var partMD5s [][]byte
		fileMD5, partMD5s, err = hashParts(ctx, seekOnlyReaderAt{rs}, size, sliceSize)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		sliceMD5 = sliceMD5Hex(partMD5s)
		init, err := p.initMultiUpload(ctx, parentID, name, size, sliceSize, "", "")
		if err != nil {
			return domain.Node{}, err
		}
		if init.Data.FileDataExists == 1 {
			node, err := p.commitMultiUpload(ctx, init.Data.UploadFileID, "", "")
			if err != nil {
				return domain.Node{}, err
			}
			node.Ref = cleanRef(ref)
			node.Path = cleanRef(ref)
			p.cacheID(cleanRef(ref), node.StableID)
			return node, nil
		}
		if node, hit, err := p.tryRapidCommit(ctx, init.Data.UploadFileID, fileMD5, sliceMD5); err != nil {
			return domain.Node{}, err
		} else if hit {
			node.Ref = cleanRef(ref)
			node.Path = cleanRef(ref)
			p.cacheID(cleanRef(ref), node.StableID)
			return node, nil
		}
		ns, err := upload.NewSession(sessionIDFor(p.mountID, ref, size), ref, size, sliceSize)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		ns.RemoteID = init.Data.UploadFileID
		ns.Provider = "cloud189"
		ns.Fingerprint = fp
		ns.SetMeta(metaFileMD5, fileMD5)
		ns.SetMeta(metaSliceMD5, sliceMD5)
		if err := p.store.SaveSession(p.mountID, ns); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		s = ns
	} else {
		// Resumed session: the commit hashes come from the
		// stored meta when present; a row without them (an
		// older build) recomputes them before commit below.
		if v, ok := s.MetaValue(metaFileMD5); ok {
			fileMD5, _ = v.(string)
		}
		if v, ok := s.MetaValue(metaSliceMD5); ok {
			sliceMD5, _ = v.(string)
		}
	}

	// Upload the missing parts, one at a time: the MD5 of each
	// part is recorded BEFORE its PUT and persisted, so a crash
	// between PUT and MarkDone still leaves a verifiable
	// record; after each successful PUT the session is saved
	// again, so a crash loses at most the part in flight.
	// Sequential, not the 3-worker pool: the session
	// bookkeeping must not race (Drime does the same).
	for _, part := range s.Parts {
		if part.Done {
			continue
		}
		if err := ctx.Err(); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		chunk := make([]byte, part.Size)
		sr := io.NewSectionReader(rs, int64(part.Number-1)*sliceSize, part.Size)
		if _, err := io.ReadFull(sr, chunk); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		sum := md5.Sum(chunk)
		md5hex := hex.EncodeToString(sum[:])
		s.SetPartMD5(part.Number, md5hex)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if err := p.uploadPartWithRetry(ctx, s.RemoteID, part.Number, sum[:], bytes.NewReader(chunk), 0, part.Size); err != nil {
			return domain.Node{}, err
		}
		s.MarkUploaded(part.Number, "", md5hex)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
	}

	// Commit. On a resumed session the file may have changed
	// between attempts in parts the server had not confirmed
	// yet — verification cannot see those — so the hashes are
	// recomputed from the current bytes before commit. A fresh
	// session uses the hashes computed at the start of this
	// attempt (a mid-upload change fails safe at commit with an
	// md5 mismatch, never a corrupt file).
	if resumed || fileMD5 == "" || sliceMD5 == "" {
		var partMD5s [][]byte
		fileMD5, partMD5s, err = hashParts(ctx, seekOnlyReaderAt{rs}, size, sliceSize)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		sliceMD5 = sliceMD5Hex(partMD5s)
	}
	node, err := p.commitMultiUpload(ctx, s.RemoteID, fileMD5, sliceMD5)
	if err != nil {
		// The session stays persisted: the next attempt resumes
		// from here. Never abort — the server still has the
		// parts, and aborting would throw the work away.
		return domain.Node{}, err
	}
	_ = p.store.DeleteSession(p.mountID, ref, size)
	node.Ref = cleanRef(ref)
	node.Path = cleanRef(ref)
	p.cacheID(cleanRef(ref), node.StableID)
	return node, nil
}

// Compile-time check: the provider implements
// storage.ResumableUploader (and the Caps flip in Phase 4
// claims it — AssertCapsMatchInterfaces pins the pair).
var _ storage.ResumableUploader = (*Provider)(nil)
