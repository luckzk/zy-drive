// SPDX-License-Identifier: MPL-2.0

package onedrive

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// Resume: UploadResumable + ResumeState for OneDrive upload
// sessions (v0.23.0).
//
// How it works: the first attempt creates a Graph upload session
// and persists it in SQLite together with every finished 5 MiB
// part. A later attempt (same mount, same ref, same size) loads
// that session, asks the server where it stands (GET the
// uploadUrl -> nextExpectedRanges), rebuilds the Done set from
// the server's answer, and uploads only the parts the server
// does not have yet. On success the session row is deleted; on
// failure it stays, so the next attempt resumes again — the
// session is never aborted by this path (Graph has no abort for
// upload sessions; a dead one simply expires server-side).
//
// OneDrive reports no per-range hash, so the driver records its
// own: the SHA-256 of every part is computed from the local range
// BEFORE its chunk PUT and persisted in the session row, and a
// resumed session only trusts a server-held part when the local
// range still hashes to the recorded value (see
// verifyServerParts). A part whose bytes changed, or that was
// recorded before hashes existed, is never trusted — the session
// is discarded and rebuilt from scratch rather than completing
// a mix of old and new bytes. The fingerprint (size + mtime +
// SHA-256 of the first 1 MiB, see upload.ComputeFingerprint) is
// the cheap first gate; the per-part hashes are the second, and
// the 409 recovery additionally compares the whole-file SHA-1
// against the server item's file.hashes.sha1Hash.
//
// The uploadUrl is a pre-authenticated URL — bearer-equivalent.
// It is stored in Session.RemoteID only: it is never logged and
// never put in Meta. expirationDateTime is stored twice: parsed
// in Session.ExpiresAt (the resume gate — a past expiry means
// "delete the row and start fresh") and raw in
// Meta["expirationDateTime"]. Every accepted chunk extends the
// session server-side, and the server sends a fresh
// expirationDateTime with each 202 and each status GET, so the
// persisted expiry is refreshed from it; the session only
// expires after a period with no activity.

// sessionIDFor derives the local session id from (mount, ref,
// size): the same file retried after a restart finds the same
// session. The id is only a local key; the server session is
// RemoteID (the uploadUrl).
func sessionIDFor(mountID, ref string, size int64) string {
	h := sha256.Sum256([]byte(mountID + "\x00" + ref + "\x00" + strconv.FormatInt(size, 10)))
	return "onedrive-" + hex.EncodeToString(h[:])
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

// cacheID records a finished item's driveItem id for ref, so a
// later Stat/List resolves without a path-addressing round-trip.
func (p *Provider) cacheID(ref string, node domain.Node) {
	if id := node.Extra["onedriveId"]; id != "" {
		p.mu.Lock()
		p.idMap[cleanRef(ref)] = id
		p.mu.Unlock()
	}
}

// ResumeState reports how many bytes are already confirmed
// uploaded for (ref, size), from the persisted session. 0 means
// "nothing to resume" (no store, no session, an empty one, or a
// session this driver could not resume) — never an error for a
// missing session.
func (p *Provider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if p.store == nil || p.mountID == "" || size < 0 {
		return 0, nil
	}
	s, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return 0, p.wrap("Upload", err)
	}
	if s == nil {
		return 0, nil
	}
	// Only a session this driver could resume counts toward
	// progress: another driver's row, a stale part size, a
	// finished/abandoned row, or a past expiry all report 0.
	if s.Provider != "" && s.Provider != "onedrive" {
		return 0, nil
	}
	if !s.IsResumable() || s.TotalSize != size || s.PartSize != chunkSize {
		return 0, nil
	}
	if s.ExpiresAt != nil && time.Now().After(*s.ExpiresAt) {
		return 0, nil
	}
	return s.DoneBytes(), nil
}

// UploadResumable implements storage.ResumableUploader for
// OneDrive, stamping the source mtime from the context
// (v0.72.56) on the finished item: a fresh session carries it
// in the createUploadSession item, a resumed one may predate
// it, so applyUploadModTime runs on every success (no-op when
// the node already reads the source time back).
func (p *Provider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	node, err := p.uploadResumable(ctx, ref, rs, size)
	if err != nil {
		return domain.Node{}, err
	}
	return p.applyUploadModTime(ctx, node)
}

// uploadResumable is the resumable engine behind
// UploadResumable. It uploads only the parts that are not already
// confirmed on the server, resuming a persisted session when one
// exists. Small files (<= 4 MiB), unknown sizes, and mounts
// without a resume store fall back to plain Upload — resume is
// only meaningful for large files from a seekable source with a
// store to remember them in. The 4 MiB boundary is Microsoft's
// own guidance for the simple PUT ceiling (a single PUT accepts
// up to 250 MB, but Graph's guidance draws the line at 4 MiB),
// so it is legitimately different from the 5 MiB drivers — the
// boundary is still "<= small" (see R8).
func (p *Provider) uploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	if size < 0 || size <= simpleUploadLimit || p.store == nil || p.mountID == "" {
		return p.Upload(ctx, ref, rs, size)
	}
	if err := checkPath(ref); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	parentRef, name := splitRef(ref)
	if name == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: cannot upload to %q: no file name", ref))
	}
	parentID, err := p.resolve(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}

	unlock := p.resumeLock(ref)
	defer unlock()

	// The fingerprint guards the resume against a file edited in
	// place between attempts: same size, different bytes must
	// never mix old ranges with new ones.
	fp, err := p.fingerprintOf(rs, size)
	if err != nil {
		return domain.Node{}, err
	}

	// Load the persisted session, if any, and reconcile it with
	// the server. The server's nextExpectedRanges is the truth
	// for "what is stored"; the local Done flags are rebuilt
	// from it, never trusted on their own.
	var s *upload.Session
	var serverOffset int64
	stored, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if stored != nil {
		switch {
		case stored.Provider != "" && stored.Provider != "onedrive":
			// Another driver's session (a mount re-created
			// under a different cloud with the same id):
			// never resume it.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		case !stored.IsResumable() || stored.RemoteID == "" ||
			stored.TotalSize != size || stored.PartSize != chunkSize:
			// Stale row (an interrupted create that never got
			// a server session, a part size from an older
			// build, or a finished/abandoned row): forget it
			// and start fresh below.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		case stored.ExpiresAt != nil && time.Now().After(*stored.ExpiresAt):
			// The server-side session is past its
			// expirationDateTime: forget it and start fresh
			// below, without even asking the server.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		case stored.Fingerprint != "" && stored.Fingerprint != fp:
			// The file changed between attempts (same size,
			// different bytes): the stored ranges belong to
			// the old bytes and must never be completed with
			// the new ones.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		default:
			st, dead, err := p.queryUploadSession(ctx, stored.RemoteID)
			switch {
			case err != nil:
				// Transient failure (network, 5xx, 429): keep
				// the local session and fail the attempt —
				// retrying later is cheaper than rebuilding
				// from scratch.
				return domain.Node{}, err
			case dead:
				// Session expired server-side: forget it and
				// start fresh below. The old server session
				// is left to expire on its own; nothing is
				// ever deleted from the server by this path.
				_ = p.store.DeleteSession(p.mountID, ref, size)
			default:
				p.refreshExpiry(stored, st.expiration)
				done, changed, verr := p.verifyServerParts(rs, stored, st.nextExpected)
				if verr != nil {
					return domain.Node{}, verr
				}
				if changed {
					// A server-held part no longer hashes to
					// what was sent (the file changed between
					// attempts, or the row predates per-part
					// hashes): the stored ranges belong to the
					// old bytes and must never be completed
					// with the new ones. Discard the session
					// and start fresh below.
					_ = p.store.DeleteSession(p.mountID, ref, size)
					break
				}
				stored.ResetDone(done)
				if err := p.store.SaveSession(p.mountID, stored); err != nil {
					return domain.Node{}, p.wrap("Upload", err)
				}
				s = stored
				serverOffset = st.nextExpected
			}
		}
	}

	var conflicts, restarts int
	for {
		if err := ctx.Err(); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if s == nil {
			ns, err := p.createPersistedSession(ctx, parentID, name, ref, size, fp)
			if err != nil {
				return domain.Node{}, err
			}
			s = ns
			serverOffset = 0
		}
		part := firstNotDonePart(s)
		if part == nil {
			// Every part is marked done but no completion was
			// ever seen in this attempt: the server already
			// holds all bytes (a previous attempt's final
			// chunk landed but its answer was lost). Verify
			// the target and finish — or start over when it
			// is not really there.
			if node, ok := p.verifyTargetComplete(ctx, ref, rs, s, size); ok {
				p.cacheID(ref, node)
				_ = p.store.DeleteSession(p.mountID, ref, size)
				return node, nil
			}
			if restarts >= maxSessionRestarts {
				return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: upload session reports all bytes received but the file is not complete on OneDrive: no fresh-session restart is left"))
			}
			restarts++
			_ = p.store.DeleteSession(p.mountID, ref, size)
			s = nil
			continue
		}
		partStart := int64(part.Number-1) * chunkSize
		partEnd := partStart + part.Size
		sendFrom := partStart
		if serverOffset > partStart && serverOffset < partEnd {
			// The server already holds the head of this part
			// (a previous attempt's chunk landed against a
			// mid-part offset): send only the unwritten tail.
			sendFrom = serverOffset
		}
		// When serverOffset has run past this whole part, the
		// server holds the part but it is NOT marked done:
		// its bytes failed verification (or were never
		// verified), so the server's copy must not be
		// trusted. Re-send the full part from its start
		// instead of marking it done without sending.
		last := partEnd >= size
		chunk := make([]byte, partEnd-sendFrom)
		sr := io.NewSectionReader(rs, sendFrom, partEnd-sendFrom)
		if _, err := io.ReadFull(sr, chunk); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		// Record the SHA-256 of the whole part BEFORE its PUT
		// (persisted, so a crash between PUT and MarkDone
		// still leaves a verifiable record). The hash covers
		// the full part range even when only the tail is sent
		// — the bytes are re-read from the source with
		// Seek+Read, which the app layer leaves uncounted —
		// so a later attempt can verify the server-held part
		// against the local bytes instead of trusting the
		// server's byte ranges alone.
		partHash, herr := p.hashPartRange(rs, partStart, part.Size)
		if herr != nil {
			return domain.Node{}, herr
		}
		s.SetPartHash(part.Number, upload.HashSHA256, partHash)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		it, done, exp, err := p.putChunk(ctx, s.RemoteID, sendFrom, chunk, size, last)
		if err != nil {
			var conflict *chunkConflictError
			var gone *chunkSessionGoneError
			isConflict := errors.As(err, &conflict)
			isGone := !isConflict && errors.As(err, &gone)
			if !isConflict && !isGone {
				// Any other failure (5xx, network): the
				// session row stays persisted, so the next
				// attempt resumes from here. Never abort —
				// the server still has the parts, and
				// aborting would throw the work away.
				return domain.Node{}, err
			}
			// 1. The file may already be complete on the
			// server: a retried chunk PUT can conflict after
			// its first attempt landed and completed the file
			// but the response was lost. Verify before
			// anything else.
			if node, ok := p.verifyTargetComplete(ctx, ref, rs, s, size); ok {
				p.cacheID(ref, node)
				_ = p.store.DeleteSession(p.mountID, ref, size)
				return node, nil
			}
			conflicts++
			if conflicts > maxChunkConflicts {
				return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: chunk upload at offset %d failed repeatedly (%d recoveries spent)", sendFrom, maxChunkConflicts))
			}
			// 2. A 404/410 from the chunk PUT already says the
			// session is gone: no status query can revive it.
			if isGone {
				if restarts >= maxSessionRestarts {
					return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: upload session is gone (chunk PUT returned 404/410): no fresh-session restart is left"))
				}
				restarts++
				_ = p.store.DeleteSession(p.mountID, ref, size)
				s = nil
				continue
			}
			// 3. Ask the live session where it stands and
			// resume from there with the SAME session.
			st, dead, qerr := p.queryUploadSession(ctx, s.RemoteID)
			if qerr != nil {
				return domain.Node{}, qerr
			}
			if dead {
				if restarts >= maxSessionRestarts {
					return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: upload session expired during upload: no fresh-session restart is left"))
				}
				restarts++
				_ = p.store.DeleteSession(p.mountID, ref, size)
				s = nil
				continue
			}
			p.refreshExpiry(s, st.expiration)
			done, changed, verr := p.verifyServerParts(rs, s, st.nextExpected)
			if verr != nil {
				return domain.Node{}, verr
			}
			if changed {
				// A server-held part no longer hashes to what
				// was sent: the file changed mid-upload. The
				// stored ranges belong to the old bytes —
				// discard the session and restart fresh
				// rather than completing a mix.
				if restarts >= maxSessionRestarts {
					return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: uploaded parts no longer match the local file: no fresh-session restart is left"))
				}
				restarts++
				_ = p.store.DeleteSession(p.mountID, ref, size)
				s = nil
				continue
			}
			s.ResetDone(done)
			serverOffset = st.nextExpected
			if err := p.store.SaveSession(p.mountID, s); err != nil {
				return domain.Node{}, p.wrap("Upload", err)
			}
			continue
		}
		p.refreshExpiry(s, exp)
		if done {
			if it.Size != size {
				return domain.Node{}, p.wrap("Upload", fmt.Errorf(
					"onedrive: size mismatch after upload: OneDrive says %d, local is %d",
					it.Size, size))
			}
			node := it.node(ref)
			p.cacheID(ref, node)
			_ = p.store.DeleteSession(p.mountID, ref, size)
			return node, nil
		}
		s.MarkDone(part.Number, "")
		serverOffset = partEnd
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
	}
}

// createPersistedSession creates a server upload session and
// persists it before the first chunk goes out, so an interrupt
// at any point leaves a resumable row. The uploadUrl is stored
// in RemoteID only — never logged, never put in Meta (it is a
// pre-authenticated URL). expirationDateTime is stored twice:
// parsed in ExpiresAt (the resume gate) and raw in
// Meta["expirationDateTime"] (the server value, for diagnosis).
func (p *Provider) createPersistedSession(ctx context.Context, parentID, name, ref string, size int64, fp string) (*upload.Session, error) {
	uploadURL, expiresAt, rawExpiry, err := p.createUploadSession(ctx, parentID, name)
	if err != nil {
		return nil, err
	}
	ns, err := upload.NewSession(sessionIDFor(p.mountID, ref, size), ref, size, chunkSize)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	ns.RemoteID = uploadURL
	ns.Provider = "onedrive"
	ns.Fingerprint = fp
	if expiresAt != nil {
		ns.ExpiresAt = expiresAt
		ns.SetMeta("expirationDateTime", rawExpiry)
	}
	if err := p.store.SaveSession(p.mountID, ns); err != nil {
		return nil, p.wrap("Upload", err)
	}
	return ns, nil
}

// firstNotDonePart returns the first part not yet confirmed done,
// or nil when every part is done. Parts are uploaded in order, so
// the done set is always a prefix.
func firstNotDonePart(s *upload.Session) *upload.PartState {
	for i := range s.Parts {
		if !s.Parts[i].Done {
			return &s.Parts[i]
		}
	}
	return nil
}

// hashPartRange returns the SHA-256 of one whole part range of
// the source. The read uses Seek+Read, which the app layer's
// resumableReader leaves uncounted (only ReadAt counts toward
// progress), and the position is left at the end of the range —
// callers read parts through SectionReader (ReadAt), so no
// restore is needed.
func (p *Provider) hashPartRange(rs storage.SeekableSource, start, size int64) (string, error) {
	if _, err := rs.Seek(start, io.SeekStart); err != nil {
		return "", p.wrap("Upload", err)
	}
	h := sha256.New()
	if _, err := io.CopyN(h, rs, size); err != nil {
		return "", p.wrap("Upload", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyServerParts rebuilds the Done set from the server's
// nextExpectedRanges, trusting a part ONLY when the server holds
// all of its bytes AND the local range still hashes (SHA-256) to
// the value recorded when the part was sent. It returns the
// verified done map and whether any server-held part failed
// verification (changed bytes, or a row written before per-part
// hashes existed): changed=true means the session must be
// discarded and rebuilt, never resumed — the server's copy of
// that part is old bytes. The server's ranges are the truth for
// "what is stored"; the local hashes are the truth for "the
// bytes are still the same".
func (p *Provider) verifyServerParts(rs storage.SeekableSource, s *upload.Session, expected int64) (map[int]string, bool, error) {
	done := make(map[int]string, len(s.Parts))
	changed := false
	for _, part := range s.Parts {
		end := int64(part.Number-1)*chunkSize + part.Size
		if end > expected {
			continue
		}
		if part.MD5 == "" || part.HashAlgo != upload.HashSHA256 {
			// No local record of what was sent: unverified
			// means untrusted, never trust.
			changed = true
			continue
		}
		sum, err := p.hashPartRange(rs, int64(part.Number-1)*chunkSize, part.Size)
		if err != nil {
			return nil, false, err
		}
		if sum != part.MD5 {
			// Local bytes changed since this part was sent.
			changed = true
			continue
		}
		done[part.Number] = ""
	}
	return done, changed, nil
}

// refreshExpiry records a fresh expirationDateTime from the server
// (a 202 chunk answer or a status GET): every chunk extends the
// session, so the persisted expiry must follow the server, or a
// later attempt would discard a still-valid session. A nil
// expiration leaves the stored value alone.
func (p *Provider) refreshExpiry(s *upload.Session, exp *time.Time) {
	if exp == nil {
		return
	}
	s.ExpiresAt = exp
	s.SetMeta("expirationDateTime", exp.Format(time.RFC3339))
}

// fingerprintHeadSize is how much of the file's head the resume
// fingerprint hashes (see upload.ComputeFingerprint): the first
// 1 MiB. Hashing only the head keeps the check cheap on
// multi-gigabyte files.
const fingerprintHeadSize = 1 << 20

// fingerprintOf computes the resume fingerprint of the source
// (size + mtime + SHA-256 of the first 1 MiB). The mtime comes
// from Stat when the source can report one (*os.File, and the
// app layer's resumableReader, which forwards Stat to the file
// it wraps — so the queue path's mtime is real, not the zero
// time); a source that cannot Stat falls back to the zero time,
// and the fingerprint still covers size + head hash. The head
// read uses Seek+Read, which the app layer's resumableReader
// deliberately leaves uncounted (only ReadAt counts toward
// progress), and the position is restored afterwards.
func (p *Provider) fingerprintOf(rs storage.SeekableSource, size int64) (string, error) {
	var modTime time.Time
	if st, ok := rs.(interface{ Stat() (os.FileInfo, error) }); ok {
		if fi, err := st.Stat(); err == nil {
			modTime = fi.ModTime()
		}
		// A Stat failure is not fatal: the fingerprint falls
		// back to size + head hash (still catches a same-size
		// edit inside the first megabyte).
	}
	headSize := fingerprintHeadSize
	if size < int64(headSize) {
		headSize = int(size)
	}
	head := make([]byte, headSize)
	if headSize > 0 {
		if _, err := rs.Seek(0, io.SeekStart); err != nil {
			return "", p.wrap("Upload", err)
		}
		if _, err := io.ReadFull(rs, head); err != nil {
			return "", p.wrap("Upload", err)
		}
		if _, err := rs.Seek(0, io.SeekStart); err != nil {
			return "", p.wrap("Upload", err)
		}
	}
	return upload.ComputeFingerprint(size, modTime, head), nil
}

// sessionSHA1 returns the SHA-1 of the whole local file. It is
// what the 409 recovery compares against the server item's
// file.hashes.sha1Hash (verifyUploadComplete): a retried final
// chunk can only be declared "already complete" when the bytes
// on the server hash to the bytes on disk. The hash is ALWAYS
// recomputed with one sequential pass over the source — it is
// deliberately never cached in the session row: a cached value
// goes stale the moment the file is edited between attempts,
// and the next verification would then compare the server
// against the OLD bytes and report success for content that was
// never uploaded. The read uses Seek+Read, which the app
// layer's resumableReader leaves uncounted (only ReadAt counts
// toward progress), and the position is restored afterwards.
func (p *Provider) sessionSHA1(rs storage.SeekableSource, size int64) (string, error) {
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return "", p.wrap("Upload", err)
	}
	h := sha1.New()
	if _, err := io.Copy(h, rs); err != nil {
		return "", p.wrap("Upload", err)
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return "", p.wrap("Upload", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyTargetComplete checks whether the target already holds the
// complete file, for the 409 recovery path and for a resumed
// session whose parts are all marked done. The SHA-1 is the
// whole-file hash (recomputed or restored from the row), so the
// bytesRead gate of verifyUploadComplete is satisfied by
// construction. Any lookup failure means "not verified", never an
// error: the caller falls through to the session resume.
func (p *Provider) verifyTargetComplete(ctx context.Context, ref string, rs storage.SeekableSource, s *upload.Session, size int64) (domain.Node, bool) {
	sha1hex, err := p.sessionSHA1(rs, size)
	if err != nil {
		return domain.Node{}, false
	}
	return p.verifyUploadComplete(ctx, ref, size, sha1hex, size)
}
