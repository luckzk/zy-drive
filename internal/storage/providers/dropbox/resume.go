// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// Resume: UploadResumable + ResumeState for Dropbox upload
// sessions (v0.23.0).
//
// Dropbox sessions are a sequential byte stream, not a part
// list: append_v2 takes (session_id, offset) and the server
// only accepts the exact next byte. There is no "list uploaded
// parts" call, so the server's view of a session is learned
// from its errors: an append at the wrong offset fails with 409
// incorrect_offset carrying the authoritative correct_offset,
// and an unknown or expired session fails with not_found (or
// closed, once finished). The driver therefore persists
// (session_id, confirmed offset, per-part SHA-256) in SQLite
// and reconciles against those errors on every attempt.
//
// Session lifetime: Dropbox staff state that upload sessions
// expire 48 hours after start; the API spec docstrings still
// say 7 days. 48 hours is the conservative figure — expiring
// early only costs a rebuild — so a new session is stamped
// ExpiresAt = start + 48h and a past ExpiresAt is deleted and
// rebuilt without waiting for the server to say not_found.
//
// Same-size edits between attempts are caught by the per-part
// hash, not by a fingerprint: SeekableSource carries no mtime,
// so Session.Fingerprint is left empty and every already-
// uploaded part is re-hashed from the local file before it is
// trusted (verifyDonePrefix). A part is 4 MiB, exactly one
// Dropbox content-hash block, so the per-part hash IS the
// block SHA-256 (HashDropbox); the whole-file content hash is
// SHA-256 over the concatenated block hashes, which is what
// alreadyCommitted compares against Stat before finishing —
// the guard against "finish response lost but the file was
// committed", the Dropbox form of the OneDrive 409 case.
//
// A failed attempt never aborts anything: the local row stays
// and the server session is left alone (Dropbox has no abort
// endpoint). The only rows ever deleted are a session that
// succeeded, one the server forgot, one past its 48h stamp,
// or one whose bytes provably no longer match the file.

// sessionTTL is the upload-session lifetime stamped on a new
// session (see the header note: 48h per Dropbox staff, the
// spec docstrings' 7 days is the stale figure).
const sessionTTL = 48 * time.Hour

const providerName = "dropbox"

// sessionIDFor derives the local session id from (mount, ref,
// size): the same file retried after a restart finds the same
// session. The id is only a local key; the server session is
// RemoteID (session_id).
func sessionIDFor(mountID, ref string, size int64) string {
	h := sha256.Sum256([]byte(mountID + "\x00" + ref + "\x00" + strconv.FormatInt(size, 10)))
	return "dropbox-" + hex.EncodeToString(h[:])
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

// incorrectOffset extracts the server's authoritative offset
// from an incorrect_offset error: append_v2 reports it flat,
// finish wraps it in lookup_failed (see readError). The value
// is how many bytes the server has actually collected for
// this session.
func incorrectOffset(err error) (int64, bool) {
	var ae *apiError
	if !errors.As(err, &ae) {
		return 0, false
	}
	if ae.hasCorrectOffset {
		return ae.correctOffset, true
	}
	return 0, false
}

// sessionGone reports whether err means the server no longer
// knows the session: not_found (expired after 48h, or never
// existed) or closed (already finished/committed).
func sessionGone(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	tag := ae.tag
	if tag == "lookup_failed" {
		tag = ae.nestedTag
	}
	return tag == "not_found" || tag == "closed"
}

// partSHA256 is the Dropbox content-hash block hash of one
// 4 MiB part: SHA-256 of the part bytes.
func partSHA256(chunk []byte) string {
	sum := sha256.Sum256(chunk)
	return hex.EncodeToString(sum[:])
}

// contentHashOfSession rebuilds the whole-file Dropbox content
// hash from the recorded per-part hashes (SHA-256 over the
// concatenated per-block SHA-256s, developers/reference/
// content-hash). "" when any part lacks a recorded
// dropbox-content-hash: unverified, never trusted as proof
// that the target file is our committed upload.
func contentHashOfSession(s *upload.Session) string {
	h := sha256.New()
	for _, part := range s.Parts {
		if part.MD5 == "" || (part.HashAlgo != "" && part.HashAlgo != upload.HashDropbox) {
			return ""
		}
		raw, err := hex.DecodeString(part.MD5)
		if err != nil || len(raw) != sha256.Size {
			return ""
		}
		h.Write(raw)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loadResumableSession returns the stored session for (ref,
// size) when it is usable, or (nil, nil) when there is none
// or it must be forgotten. A stale row is deleted here so the
// caller can simply start fresh when it gets nil.
func (p *Provider) loadResumableSession(ref string, size int64) (*upload.Session, error) {
	stored, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	if stored == nil {
		return nil, nil
	}
	discard := func() (*upload.Session, error) {
		_ = p.store.DeleteSession(p.mountID, ref, size)
		return nil, nil
	}
	switch {
	case !stored.IsResumable():
		// done/expired/abandoned rows never resume.
		return discard()
	case stored.Provider != "" && stored.Provider != providerName:
		// Another driver's session (a mount id reused, or a
		// hand-moved row): never resume another driver's bytes.
		return discard()
	case stored.RemoteID == "" || stored.TotalSize != size || stored.PartSize != chunkSize:
		// An interrupted create that never got a server
		// session, or a part size from an older build.
		return discard()
	case stored.ExpiresAt != nil && !time.Now().Before(*stored.ExpiresAt):
		// Past the 48h window: delete the row and rebuild
		// without waiting for the server to say not_found.
		return discard()
	default:
		return stored, nil
	}
}

// verifyDonePrefix re-hashes the locally recorded done prefix
// and returns how many leading bytes are still trustworthy.
// The first part whose bytes no longer match its recorded
// hash (same-size edit between attempts) truncates the prefix
// there: that part and everything after it are re-uploaded.
// Verification reads are local disk reads through ReadAt —
// they must not move any progress accounting, which only
// counts the upload path.
func (p *Provider) verifyDonePrefix(rs storage.SeekableSource, s *upload.Session) (int64, error) {
	var verified int64
	done := map[int]string{}
	for _, part := range s.Parts {
		if !part.Done {
			break // the done set is a prefix; stop at the first gap
		}
		if part.MD5 == "" || (part.HashAlgo != "" && part.HashAlgo != upload.HashDropbox) {
			break // unverified means re-upload, never trust
		}
		chunk := make([]byte, part.Size)
		if _, err := rs.Seek(verified, io.SeekStart); err != nil {
			return 0, p.wrap("Upload", err)
		}
		if _, err := io.ReadFull(rs, chunk); err != nil {
			return 0, p.wrap("Upload", err)
		}
		if partSHA256(chunk) != part.MD5 {
			break // local bytes changed since this part was sent
		}
		done[part.Number] = part.ETag
		verified += part.Size
	}
	if verified != s.DoneBytes() {
		s.ResetDone(done)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return 0, p.wrap("Upload", err)
		}
	}
	return verified, nil
}

// reconcileOffset moves the session to the server's
// authoritative byte count after an incorrect_offset error.
// prior is a copy of the session's parts as loaded at the
// start of this attempt (before uploadRemainder recorded any
// new hashes) — see the server-ahead case below. It returns
// the offset to continue from and whether the session must be
// abandoned for a fresh one.
//
//   - correct behind our confirmed offset: a part we marked
//     done never landed. Rewind, mark the tail not-done, and
//     re-send it; the local hashes are kept and re-recorded
//     on re-send.
//   - correct ahead of our confirmed offset: the bytes in
//     between arrived in an earlier append whose response was
//     lost. Trust them only when the local bytes still hash
//     to the hash recorded when those bytes were sent. Which
//     hash that is matters: uploadRemainder records the new
//     hash BEFORE each append, so the live record already
//     holds the new bytes' hash when the file changed under
//     us — comparing against it would bless the server's
//     stale bytes. The snapshot decides instead: a hash from
//     a previous attempt must still match the local bytes
//     (a changed file then shows up as a mismatch and forces
//     a rebuild); a part with no snapshot hash was first sent
//     in this attempt, so the server can only have gotten
//     those bytes from this attempt's append, and the live
//     hash is the record to check. Either way a mismatch —
//     or a part with no verifiable hash at all — means the
//     bytes already in the session are stale, and the session
//     is append-only, so those bytes can never be repaired by
//     appending: abandon it (rebuild=true).
//   - correct is rounded down to a part boundary: a mid-part
//     offset means a foreign writer touched the session (our
//     appends are always whole parts); the partial part is
//     re-sent whole, or the session is abandoned when the
//     rounded value cannot be reconciled.
func (p *Provider) reconcileOffset(rs storage.SeekableSource, s *upload.Session, correct int64, prior []upload.PartState) (int64, bool, error) {
	if correct < 0 || correct > s.TotalSize {
		return 0, false, p.wrap("Upload", fmt.Errorf("dropbox: server correct_offset %d is outside [0, %d]", correct, s.TotalSize))
	}
	target := correct - correct%chunkSize
	doneOffset := s.DoneBytes()
	if target == doneOffset {
		if correct == doneOffset {
			// The server agrees with our confirmed offset yet
			// still answered incorrect_offset: nothing to
			// reconcile to — surfacing this as an error beats
			// looping on the same append forever.
			return 0, false, p.wrap("Upload", fmt.Errorf("dropbox: server correct_offset %d equals the confirmed offset but the append was rejected", correct))
		}
		// Mid-part: a partial part we never sent whole.
		return 0, true, nil
	}
	if target < doneOffset {
		done := map[int]string{}
		var upto int64
		for _, part := range s.Parts {
			if upto+part.Size > target {
				break
			}
			if part.Done {
				done[part.Number] = part.ETag
			}
			upto += part.Size
		}
		s.ResetDone(done)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return 0, false, p.wrap("Upload", err)
		}
		return target, false, nil
	}
	done := map[int]string{}
	var upto int64
	for _, part := range s.Parts {
		if upto+part.Size > target {
			break
		}
		if part.Done {
			done[part.Number] = part.ETag
			upto += part.Size
			continue
		}
		// The server claims bytes for a part we have not
		// confirmed. Which hash proves the server's bytes
		// are still the local bytes is decided by the
		// snapshot (see the header note): a hash from a
		// previous attempt, or — when the part was first
		// sent in this attempt — the hash recorded just
		// now. A hash in any other algorithm is not a
		// Dropbox content-hash block and cannot verify.
		want := ""
		if part.Number-1 < len(prior) {
			prev := prior[part.Number-1]
			if prev.HashAlgo != "" && prev.HashAlgo != upload.HashDropbox {
				return 0, true, nil
			}
			want = prev.MD5
		}
		if want == "" {
			if part.HashAlgo != "" && part.HashAlgo != upload.HashDropbox {
				return 0, true, nil
			}
			want = part.MD5
		}
		if want == "" {
			return 0, true, nil
		}
		chunk := make([]byte, part.Size)
		if _, err := rs.Seek(upto, io.SeekStart); err != nil {
			return 0, false, p.wrap("Upload", err)
		}
		if _, err := io.ReadFull(rs, chunk); err != nil {
			return 0, false, p.wrap("Upload", err)
		}
		if partSHA256(chunk) != want {
			return 0, true, nil
		}
		done[part.Number] = part.ETag
		upto += part.Size
	}
	s.ResetDone(done)
	if err := p.store.SaveSession(p.mountID, s); err != nil {
		return 0, false, p.wrap("Upload", err)
	}
	return upto, false, nil
}

// alreadyCommitted checks whether the target file is already
// our finished upload: same size AND the same Dropbox content
// hash (rebuilt from the recorded per-part hashes). Any Stat
// failure means "not proven committed" — the caller finishes
// normally, and a finish on an already-closed session answers
// `closed`, which the caller also routes back through here.
// Never an error for a missing or mismatched file: that is the
// normal "not committed yet" case.
func (p *Provider) alreadyCommitted(ctx context.Context, ref string, s *upload.Session) (domain.Node, bool) {
	want := contentHashOfSession(s)
	if want == "" {
		return domain.Node{}, false
	}
	node, err := p.Stat(ctx, ref)
	if err != nil {
		return domain.Node{}, false
	}
	if node.IsDir || node.Size != s.TotalSize || node.Hash == "" || node.Hash != want {
		return domain.Node{}, false
	}
	return node, true
}

// startResumableSession starts a server session and persists
// it before any byte is sent, so a crash right after start
// still resumes into the same session.
func (p *Provider) startResumableSession(ctx context.Context, ref string, size int64) (*upload.Session, error) {
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/upload_session/start",
		map[string]any{"close": false}, nil)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, p.wrap("Upload", p.readError(resp))
	}
	var start struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&start); err != nil {
		return nil, p.wrap("Upload", err)
	}
	if start.SessionID == "" {
		return nil, p.wrap("Upload", fmt.Errorf("dropbox: upload_session/start returned no session_id"))
	}
	expires := time.Now().Add(sessionTTL)
	s, err := upload.NewSession(sessionIDFor(p.mountID, ref, size), ref, size, chunkSize)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	s.RemoteID = start.SessionID
	s.Provider = providerName // v0.23.0: marks the owning driver in upload_sessions.provider
	s.ExpiresAt = &expires
	s.Status = upload.SessionActive
	if err := p.store.SaveSession(p.mountID, s); err != nil {
		return nil, p.wrap("Upload", err)
	}
	return s, nil
}

// uploadRemainder uploads every part from offset on, then
// finishes the session. Each part's hash is recorded BEFORE
// its append and persisted, so a crash between append and
// MarkDone still leaves a verifiable record; after each
// successful append the session is saved again, so a crash
// loses at most the part in flight. incorrect_offset and
// session-gone errors are returned as-is: the caller
// reconciles them (re-reads the server's offset, rewinds,
// or rebuilds) instead of this function guessing.
//
// When every byte is already uploaded, finish may have been
// lost on a previous attempt (response dropped after the
// server committed): Stat first, and only finish when the
// file is not already there with our bytes.
func (p *Provider) uploadRemainder(ctx context.Context, ref string, rs storage.SeekableSource, s *upload.Session, offset int64) (domain.Node, error) {
	size := s.TotalSize
	for offset < size {
		n := int(offset/chunkSize) + 1
		if n < 1 || n > len(s.Parts) {
			return domain.Node{}, p.wrap("Upload", fmt.Errorf("dropbox: offset %d is outside the session parts", offset))
		}
		part := s.Parts[n-1]
		chunk := make([]byte, part.Size)
		sr := io.NewSectionReader(rs, offset, part.Size)
		if _, err := io.ReadFull(sr, chunk); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		hash := partSHA256(chunk)
		s.SetPartHash(n, upload.HashDropbox, hash)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if err := p.sessionAppend(ctx, s.RemoteID, offset, chunk, false); err != nil {
			return domain.Node{}, err
		}
		s.MarkUploaded(n, "", hash)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		offset += part.Size
	}

	if node, ok := p.alreadyCommitted(ctx, ref, s); ok {
		_ = p.store.DeleteSession(p.mountID, ref, size)
		return node, nil
	}
	// All bytes appended; finish with an empty body at the
	// final offset (the last part went up through append, so
	// nothing is left to send with the commit).
	node, err := p.sessionFinish(ctx, ref, s.RemoteID, size, nil)
	if err != nil {
		return domain.Node{}, err
	}
	_ = p.store.DeleteSession(p.mountID, ref, size)
	return node, nil
}

// ResumeState reports how many bytes are already confirmed
// uploaded for (ref, size), from the persisted session. 0 means
// "nothing to resume" (no store, no session, or an unusable
// one) — never an error for a missing session.
func (p *Provider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if p.store == nil || p.mountID == "" || size < 0 {
		return 0, nil
	}
	s, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return 0, p.wrap("Upload", err)
	}
	if s == nil || !s.IsResumable() || (s.Provider != "" && s.Provider != providerName) ||
		s.TotalSize != size || s.PartSize != chunkSize ||
		(s.ExpiresAt != nil && !time.Now().Before(*s.ExpiresAt)) {
		return 0, nil
	}
	return s.DoneBytes(), nil
}

// UploadResumable implements storage.ResumableUploader for
// Dropbox. It uploads only the parts that are not already
// confirmed on the server, resuming a persisted session when
// one exists. Small files (<= 150 MiB), unknown sizes, and
// mounts without a resume store fall back to plain Upload —
// resume is only meaningful for large files from a seekable
// source with a store to remember them in. The 150 MiB boundary
// is Dropbox's single-call upload limit (a single upload call
// accepts at most 150 MiB), not a part-size minimum, so it is
// legitimately different from the 5 MiB drivers — the boundary
// is still "<= small" (see R8).
func (p *Provider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	if size < 0 || size <= singleUploadLimit || p.store == nil || p.mountID == "" {
		return p.Upload(ctx, ref, rs, size)
	}

	unlock := p.resumeLock(ref)
	defer unlock()

	s, err := p.loadResumableSession(ref, size)
	if err != nil {
		return domain.Node{}, err
	}
	// rebuilt guards the loop against ping-ponging between a
	// dead session and a fresh one that dies the same way: one
	// rebuild per attempt, then the error stands.
	rebuilt := false
	for {
		if s == nil {
			s, err = p.startResumableSession(ctx, ref, size)
			if err != nil {
				return domain.Node{}, err
			}
		}
		offset, err := p.verifyDonePrefix(rs, s)
		if err != nil {
			return domain.Node{}, err
		}
		// Snapshot the part hashes as they stand now: the
		// reconcile step must compare against the hashes
		// recorded by previous attempts, not the ones
		// uploadRemainder is about to overwrite (see
		// reconcileOffset).
		prior := append([]upload.PartState(nil), s.Parts...)
		node, err := p.uploadRemainder(ctx, ref, rs, s, offset)
		if err == nil {
			return node, nil
		}
		if correct, ok := incorrectOffset(err); ok {
			_, rebuild, rerr := p.reconcileOffset(rs, s, correct, prior)
			if rerr != nil {
				return domain.Node{}, rerr
			}
			if rebuild {
				if rebuilt {
					return domain.Node{}, p.wrap("Upload", fmt.Errorf("dropbox: session bytes no longer match the local file after a rebuild; refusing to loop"))
				}
				_ = p.store.DeleteSession(p.mountID, ref, size)
				s = nil
				rebuilt = true
				continue
			}
			continue
		}
		if sessionGone(err) {
			// The session may already be committed (finish
			// response lost, then a retry answered closed):
			// Stat first — a committed file is success, not
			// a reason to re-upload.
			if node, ok := p.alreadyCommitted(ctx, ref, s); ok {
				_ = p.store.DeleteSession(p.mountID, ref, size)
				return node, nil
			}
			if rebuilt {
				return domain.Node{}, err
			}
			_ = p.store.DeleteSession(p.mountID, ref, size)
			s = nil
			rebuilt = true
			continue
		}
		// Anything else (network, 5xx, 429, quota): keep the
		// session row exactly as it is — the next attempt
		// resumes from it. Never abort: the server still has
		// the parts, and aborting would throw the work away.
		return domain.Node{}, err
	}
}
