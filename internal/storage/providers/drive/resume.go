// SPDX-License-Identifier: MPL-2.0

package drive

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// Resume: UploadResumable + ResumeState for Google Drive resumable
// uploads (v0.23.0).
//
// How it works: the first attempt creates a resumable session
// (POST ...?uploadType=resumable) and persists its session URI in
// SQLite (Session.RemoteID) together with the MD5 of every part
// that was sent. A later attempt (same mount, same ref, same size)
// loads that session, asks the server how many bytes it already
// holds — an empty PUT with Content-Range: bytes */<total>, which
// answers 308 with a Range header — re-hashes the local ranges of
// the parts inside that prefix, and uploads only the parts that
// are missing or whose local bytes changed. On success the session
// row is deleted; on failure it stays, so the next attempt resumes
// again. The session is never aborted by this path.
//
// The session URI carries its own authorization (upload_id), so
// the session survives a token refresh: chunk PUTs run on
// p.client, whose authTransport attaches the CURRENT Bearer on
// every attempt (Google's resumable-upload docs send
// Authorization on chunk PUTs), and a 401 refresh replays with
// the fresh token instead of the stale one. The URI is a
// secret-equivalent capability URL: it lives only in
// Session.RemoteID, is never logged and never copied into
// Session.Meta.
//
// Google documents a one-week lifetime for resumable session URIs,
// so ExpiresAt is set to creation + 7 days; a past ExpiresAt is
// treated exactly like a server-reported unknown session — delete
// the row and start fresh. A 404/410 from the session URI (query
// or chunk PUT) means the same thing: the server no longer knows
// the session. Every other 4xx is a transient failure, NOT a
// dead session — 429 (rate limited), 400/413/422 (bad or too
// large a request) and 401/403 (auth) all keep the persisted row
// for the next attempt, exactly like a network failure, a
// timeout or a 5xx. Only 404/410 delete the row.
//
// Drive tracks byte ranges, not parts, so the server's Range is
// the truth for "what is stored" and the local MD5s are the truth
// for "the bytes are still the same" — the same two-truth rule as
// Drime, applied to a byte prefix instead of a part list. Only
// whole chunkSize parts fully inside the server-reported prefix
// and whose MD5 still matches are trusted; anything else is
// re-uploaded from its part boundary (chunk PUTs are always
// chunkSize except the last, and every intermediate chunk is a
// multiple of 256 KiB, as Google requires).

// errUploadSessionGone marks a resumable session the server no
// longer knows: the persisted row must be deleted and a fresh
// session created. Callers check it with errors.Is, never by
// string. It must NOT wrap transient failures (network, timeout,
// 5xx, 429, 401/403): those keep the row for the next attempt.
var errUploadSessionGone = errors.New("drive: resumable upload session no longer exists on the server")

// sessionTTL is the documented lifetime of a Google resumable
// upload session URI: one week from creation.
const sessionTTL = 7 * 24 * time.Hour

// sessionIDFor derives the local session id from (mount, ref,
// size): the same file retried after a restart finds the same
// session. The id is only a local key; the server session is
// RemoteID (the session URI).
func sessionIDFor(mountID, ref string, size int64) string {
	h := sha256.Sum256([]byte(mountID + "\x00" + ref + "\x00" + strconv.FormatInt(size, 10)))
	return "drive-" + hex.EncodeToString(h[:])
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

// sessionPUT sends a PUT to a resumable session URI and returns
// the raw response: unlike p.do it does not map >=400 to an
// error, because callers switch on the status code themselves
// (200/201 = complete, 308 = accepted, 404/410 = session gone,
// anything else = transient failure that keeps the session).
// The request runs on p.uploadClient (v0.72.72: HTTP/1.1
// multi-connection, no total timeout — see the field comment),
// so it carries the current Bearer (authTransport attaches it
// per attempt) and a 401 refresh replays with the fresh token.
// Transport errors (network, 5xx after the client's retries,
// 429 give-up) come back as an error: those are transient and
// the persisted session stays.
func (p *Provider) sessionPUT(ctx context.Context, req *http.Request) (*http.Response, error) {
	client := p.uploadClient
	if client == nil { // Provider built by hand in tests
		client = p.client
	}
	resp, err := client.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	return resp, nil
}

// queryUploadStatus asks the server how many bytes of a session
// it already holds: an empty PUT with Content-Range
// "bytes */<total>". It returns the completed file when the
// server answers 200/201 (the upload already finished — e.g. the
// final chunk landed but its response was lost), the received
// byte count on a 308 (from the Range header; 0 when the header
// is absent), or gone=true when the server no longer knows the
// session (404/410 only). Any other failure is a transient
// error: the persisted session stays — including 429, 400, 413
// and 422, which say nothing about whether the session exists,
// and 401/403, which are auth failures.
func (p *Provider) queryUploadStatus(ctx context.Context, sessionURL string, total int64) (file *driveFile, received int64, gone bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, bytes.NewReader(nil))
	if err != nil {
		return nil, 0, false, p.wrap("Upload", err)
	}
	req.ContentLength = 0
	req.Header.Set("Content-Range", "bytes */"+strconv.FormatInt(total, 10))
	resp, err := p.sessionPUT(ctx, req)
	if err != nil {
		return nil, 0, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var f driveFile
		if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
			return nil, 0, false, p.wrap("Upload", err)
		}
		return &f, total, false, nil
	case 308:
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, parseRangeHeader(resp.Header.Get("Range")), false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, 0, false, p.wrap("Upload", p.readError(resp))
	case http.StatusNotFound, http.StatusGone:
		// Only 404/410 say the server no longer knows this
		// session. Every other 4xx (429 rate limited, 400,
		// 413, 422, ...) is a transient failure: the session
		// itself may still be alive, so the row is kept and
		// the attempt fails instead of rebuilding from zero.
		return nil, 0, true, nil
	default:
		return nil, 0, false, p.wrap("Upload", p.readError(resp))
	}
}

// parseRangeHeader turns a 308 Range header ("bytes=0-8388607")
// into the count of bytes the server holds (end + 1). An absent
// or unparseable header means nothing received yet.
func parseRangeHeader(v string) int64 {
	v = strings.TrimSpace(strings.TrimPrefix(v, "bytes="))
	if i := strings.Index(v, "-"); i >= 0 {
		if end, err := strconv.ParseInt(strings.TrimSpace(v[i+1:]), 10, 64); err == nil && end >= 0 {
			return end + 1
		}
	}
	return 0
}

// fingerprint builds the resume fingerprint of the source file:
// upload.ComputeFingerprint(size, modTime, head). The mtime
// comes from Stat when the source can report one (*os.File, and
// the app layer's resumableReader, which forwards Stat to the
// file it wraps); a source that cannot Stat falls back to the
// zero time — the head hash (first 1 MiB) plus the per-part MD5
// verification still catch any same-size edit. The head is read
// with Seek+Read on purpose, not ReadAt: the app layer wraps the
// source in a resumableReader that counts only ReadAt toward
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

// verifyUploadedPrefix keeps only the whole parts that the server
// reports as received AND whose local bytes still hash to the MD5
// recorded when they were sent. A part is trusted only when both
// hold; the walk stops at the first part that fails either check,
// so everything after it is re-uploaded from its part boundary.
// The returned map is part number -> "" (Drive has no per-part
// ETag; ResetDone only needs the keys).
func (p *Provider) verifyUploadedPrefix(rs storage.SeekableSource, s *upload.Session, received int64) (map[int]string, error) {
	done := make(map[int]string)
	cur, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	defer func() { _, _ = rs.Seek(cur, io.SeekStart) }()
	for _, part := range s.Parts {
		partEnd := int64(part.Number-1)*s.PartSize + part.Size
		if partEnd > received {
			break // not fully received (or only partly): re-upload
		}
		if part.MD5 == "" {
			break // no local record of what was sent: unverified means re-upload
		}
		// Seek+Read on purpose, not SectionReader/ReadAt: see
		// fingerprint — verification reads must not move the
		// progress bar or consume the rate budget.
		if _, err := rs.Seek(int64(part.Number-1)*s.PartSize, io.SeekStart); err != nil {
			return nil, p.wrap("Upload", err)
		}
		h := md5.New()
		if _, err := io.CopyN(h, rs, part.Size); err != nil {
			return nil, p.wrap("Upload", err)
		}
		algo := part.HashAlgo
		if algo == "" {
			algo = upload.HashMD5
		}
		if algo != upload.HashMD5 {
			break // a hash this driver did not record: cannot verify, re-upload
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
// is stale: the caller deletes it and starts fresh. Legacy rows
// (Provider "" / Fingerprint "") skip those two checks and rely
// on the server query + per-part MD5 verification, as before.
func validStoredSession(s *upload.Session, size int64, fingerprint string) bool {
	if s == nil || !s.IsResumable() {
		return false
	}
	if s.Provider != "" && s.Provider != "drive" {
		return false
	}
	if s.RemoteID == "" || s.TotalSize != size || s.PartSize != chunkSize {
		return false
	}
	if s.ExpiresAt != nil && time.Now().After(*s.ExpiresAt) {
		return false
	}
	if s.Fingerprint != "" && fingerprint != "" && s.Fingerprint != fingerprint {
		return false
	}
	return true
}

// createPersistedSession creates a server session and persists it
// before any chunk is sent, so a crash loses at most the part in
// flight. RemoteID is the session URI (self-authorized: never
// logged, never in Meta). ExpiresAt is creation + 7 days, the
// documented session lifetime.
func (p *Provider) createPersistedSession(ctx context.Context, ref string, size int64, parentID, name, existingID, fingerprint string) (*upload.Session, error) {
	sessionURL, err := p.createResumableSession(ctx, parentID, name, existingID, size)
	if err != nil {
		return nil, err
	}
	s, err := upload.NewSession(sessionIDFor(p.mountID, ref, size), ref, size, chunkSize)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	s.RemoteID = sessionURL
	s.Provider = "drive"
	s.Status = upload.SessionActive
	s.Fingerprint = fingerprint
	exp := time.Now().Add(sessionTTL)
	s.ExpiresAt = &exp
	if err := p.store.SaveSession(p.mountID, s); err != nil {
		return nil, p.wrap("Upload", err)
	}
	return s, nil
}

// uploadMissingParts uploads every part of s that is not marked
// done, reading each part with SectionReader (ReadAt) at its
// offset — never a sequential read, so an interrupted attempt
// resumes at the right bytes. The MD5 of each part is recorded
// BEFORE its PUT and persisted, so a crash between PUT and
// MarkUploaded still leaves a verifiable record; after each
// successful PUT the session is saved again. On the final chunk
// the server answers 200/201 with the file: that node is
// returned. A session the server no longer knows surfaces as
// errUploadSessionGone (check with errors.Is); any other error
// leaves the persisted session in place for the next attempt.
func (p *Provider) uploadMissingParts(ctx context.Context, s *upload.Session, rs storage.SeekableSource, ref string) (domain.Node, error) {
	total := s.TotalSize
	for _, part := range s.Parts {
		if part.Done {
			continue
		}
		if err := ctx.Err(); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		offset := int64(part.Number-1) * s.PartSize
		// Stream the part (v0.72.72, 32 MiB chunks): MD5 by
		// copying through the hash, PUT by SectionReader per
		// attempt — no whole-part buffer per concurrent file.
		// The hash read is Seek+Read, not SectionReader: the
		// counting source counts only ReadAt toward upload
		// progress, and hashing through ReadAt counted the
		// part as uploaded at disk speed before its PUT.
		if _, err := rs.Seek(offset, io.SeekStart); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		h := md5.New()
		if _, err := io.CopyN(h, rs, part.Size); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		md5hex := hex.EncodeToString(h.Sum(nil))
		s.SetPartHash(part.Number, upload.HashMD5, md5hex)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		last := offset+part.Size >= total
		f, done, err := p.putChunkReader(ctx, s.RemoteID, offset, part.Size, total, last,
			func() (io.ReadCloser, error) {
				return io.NopCloser(io.NewSectionReader(rs, offset, part.Size)), nil
			})
		if err != nil {
			return domain.Node{}, err
		}
		if done {
			return f.node(ref), nil
		}
		s.MarkUploaded(part.Number, "", md5hex)
		if err := p.store.SaveSession(p.mountID, s); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
	}
	// Every part is marked done but no completion response was
	// seen (the final chunk's 200 was lost, or the server took
	// the bytes without confirming): ask the server what it has.
	// A 200 here returns the file; anything else is an error and
	// the session stays for the next attempt.
	file, received, gone, err := p.queryUploadStatus(ctx, s.RemoteID, total)
	switch {
	case err != nil:
		return domain.Node{}, err
	case gone:
		return domain.Node{}, p.wrap("Upload", errUploadSessionGone)
	case file != nil:
		return file.node(ref), nil
	case received >= total:
		// The server holds every byte but did not hand back the
		// file: read it back by ref instead of failing an upload
		// that already landed.
		return p.Stat(ctx, s.Ref)
	default:
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("drive: resumable upload ended without completion (%d of %d bytes confirmed)", received, total))
	}
}

// ResumeState reports how many bytes are already confirmed
// uploaded for (ref, size), from the persisted session. 0 means
// "nothing to resume" (no store, no session, or a stale one) —
// never an error for a missing session. No server query: this
// only seeds the progress display, and UploadResumable
// reconciles with the server before trusting the number.
func (p *Provider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	if p.store == nil || p.mountID == "" || size < 0 {
		return 0, nil
	}
	s, err := p.store.LoadSession(p.mountID, cleanRef(ref), size)
	if err != nil {
		return 0, p.wrap("Upload", err)
	}
	if s == nil || !validStoredSession(s, size, "") {
		return 0, nil
	}
	return s.DoneBytes(), nil
}

// UploadResumable implements storage.ResumableUploader for
// Drive, stamping the source mtime from the context
// (v0.72.56): a fresh session carries modifiedTime in its
// metadata, a resumed one may predate it, so
// applyUploadModTime runs on every success (no-op when the
// node already reads the source time back).
func (p *Provider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	node, err := p.uploadResumablePersisted(ctx, ref, rs, size)
	if err != nil {
		return domain.Node{}, err
	}
	return p.applyUploadModTime(ctx, node)
}

// uploadResumablePersisted is the persisted-session engine
// behind UploadResumable. It uploads only the parts that are not already confirmed on the
// server, resuming a persisted session when one exists. Small
// files (<= 5 MiB), unknown sizes, and mounts without a resume
// store fall back to plain Upload — resume is only meaningful for
// large files from a seekable source with a store to remember them
// in.
func (p *Provider) uploadResumablePersisted(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	ref = cleanRef(ref)
	if size < 0 || size <= multipartLimit || p.store == nil || p.mountID == "" {
		return p.Upload(ctx, ref, rs, size)
	}
	name := path.Base(ref)
	parentRef := path.Dir(ref)
	if parentRef == "." {
		parentRef = "/"
	}
	parentID, err := p.resolve(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}
	// Overwrite when a file of the same name already exists.
	existingID, _ := p.findExistingFile(ctx, parentID, name)

	unlock := p.resumeLock(ref)
	defer unlock()

	fp, err := p.fingerprint(rs, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}

	// Load the persisted session, if any, and reconcile it with
	// the server. The server's byte range is the truth for "what
	// is stored"; the local MD5s are the truth for "the bytes
	// are still the same".
	var s *upload.Session
	stored, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if stored != nil {
		switch {
		case !validStoredSession(stored, size, fp):
			// Stale row (wrong owner, expired, part size from
			// an older build, a changed file, or an
			// interrupted create that never got a server
			// session): forget it and start fresh below.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		default:
			file, received, gone, err := p.queryUploadStatus(ctx, stored.RemoteID, size)
			switch {
			case err != nil:
				// Transient failure (network, 5xx, 429, auth):
				// keep the local session and fail the attempt
				// — retrying later is cheaper than rebuilding
				// from scratch.
				return domain.Node{}, err
			case gone:
				// Session expired server-side: forget it and
				// start fresh below. The old server upload is
				// left to expire on its own.
				_ = p.store.DeleteSession(p.mountID, ref, size)
			case file != nil:
				// The upload already finished on an earlier
				// attempt (its completion response was lost):
				// nothing left to send.
				_ = p.store.DeleteSession(p.mountID, ref, size)
				p.mu.Lock()
				p.idMap[ref] = file.ID
				p.mu.Unlock()
				return file.node(ref), nil
			default:
				done, err := p.verifyUploadedPrefix(rs, stored, received)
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
			}
		}
	}

	if s == nil {
		s, err = p.createPersistedSession(ctx, ref, size, parentID, name, existingID, fp)
		if err != nil {
			return domain.Node{}, err
		}
	}

	// Upload the missing parts. A session the server drops
	// mid-upload (404/410 from a chunk PUT) is rebuilt once, inline,
	// and the upload restarts from part 1 in the fresh session;
	// a second failure is returned, and the persisted session
	// stays for the next attempt. Never abort.
	rebuilt := false
	for {
		node, err := p.uploadMissingParts(ctx, s, rs, ref)
		if err == nil {
			_ = p.store.DeleteSession(p.mountID, ref, size)
			p.mu.Lock()
			p.idMap[ref] = node.Ref
			p.mu.Unlock()
			return node, nil
		}
		if errors.Is(err, errUploadSessionGone) && !rebuilt {
			rebuilt = true
			_ = p.store.DeleteSession(p.mountID, ref, size)
			s, err = p.createPersistedSession(ctx, ref, size, parentID, name, existingID, fp)
			if err != nil {
				return domain.Node{}, err
			}
			continue
		}
		return domain.Node{}, err
	}
}
