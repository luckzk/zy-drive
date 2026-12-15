// SPDX-License-Identifier: MPL-2.0

package box

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// Resume: UploadResumable + ResumeState for Box chunked uploads
// (v0.23.0).
//
// How it works: the first attempt creates a server upload session
// (POST /files/upload_sessions) and persists it in SQLite — the
// session id (RemoteID), the server-chosen part_size, the
// session_expires_at (ExpiresAt), and the committed part list
// (Meta["parts"]: part_id/offset/size/sha1, the exact input the
// commit call needs). A later attempt (same mount, same ref, same
// size) loads that session, asks the server for its current state
// (GET the session, then GET .../parts, paged), re-hashes the
// local ranges of the server-reported parts (SHA-1, the same
// digest the part PUTs carry), and uploads only the missing or
// changed parts. On success the session row is deleted; on
// failure it stays, so the next attempt resumes again — the
// session is never aborted by this path. Only an explicit user
// cancel aborts a session, and no cancel entry point exists yet.
//
// Box sessions last 7 days (session_expires_at, returned by both
// create and GET). A stored session whose ExpiresAt has passed,
// or whose server GET 404s, is discarded and rebuilt from zero;
// the old server session is left to expire on its own. A stored
// session whose PartSize differs from the server's is likewise
// discarded, never resumed.
//
// Commit can answer 202 Accepted ("parts not ready yet") with a
// Retry-After header: the driver records Meta["commit_state"] =
// "processing", waits, and retries the same commit (up to
// commitMaxAttempts). If the retries run out, the attempt fails
// with the session retained — the next attempt lists the parts
// (all done) and retries the commit without re-uploading.
//
// The SHA-1 check is what makes resume safe against a file that
// changed between attempts: the session is keyed by (mount, ref,
// size), and a same-size edit would otherwise mix old parts with
// new ones into a corrupt file. The server's part list is the
// truth for "what is stored"; the re-hashed local bytes are the
// truth for "the bytes are still the same".

// errBoxSessionGone marks a server upload session the server no
// longer knows (GET session / list parts 404): the caller must
// discard the local row and start a fresh session. It is a
// sentinel: callers check it with errors.Is, never by string.
var errBoxSessionGone = errors.New("box: upload session no longer exists on the server")

// boxTypicalPartSize is the part size Box returns for upload
// sessions in practice (8 MiB; the mock uses the same). It is
// only the Caps.MinPartSize value the contract test requires to
// be positive: Box picks the real part size per session, and the
// session's PartSize governs every upload — a stored session
// whose PartSize disagrees with the server is discarded.
const boxTypicalPartSize = 8 << 20

// commitMaxAttempts bounds commit retries after 202 Accepted
// responses. commitRetryAfterMax caps a single Retry-After wait.
const (
	commitMaxAttempts   = 5
	commitRetryAfterMax = 30 * time.Second
)

// boxCommittedPart is one uploaded part as the commit call needs
// it: the server-assigned part_id plus the offset/size/sha1 that
// identify the bytes. It is also what Meta["parts"] stores.
type boxCommittedPart struct {
	PartID string `json:"part_id"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	SHA1   string `json:"sha1"`
}

// boxUploadSession is the GET /files/upload_sessions/{id}
// response (and the subset of the create response this driver
// reads).
type boxUploadSession struct {
	ID                string `json:"id"`
	PartSize          int64  `json:"part_size"`
	TotalParts        int    `json:"total_parts"`
	NumPartsProcessed int    `json:"num_parts_processed"`
	SessionExpiresAt  string `json:"session_expires_at"`
}

// sessionIDFor derives the local session id from (mount, ref,
// size): the same file retried after a restart finds the same
// session. The id is only a local key; the server session is
// RemoteID.
func sessionIDFor(mountID, ref string, size int64) string {
	h := sha1.Sum([]byte(mountID + "\x00" + ref + "\x00" + strconv.FormatInt(size, 10)))
	return "box-" + hex.EncodeToString(h[:])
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

// parseSessionExpiry parses a Box session_expires_at value
// (RFC 3339). "" or unparsable means "no known expiry" —
// callers that persist a session must then stamp the
// conservative default (boxSessionTTL) instead of leaving
// ExpiresAt nil, so a row never claims to live forever.
func parseSessionExpiry(s string) *time.Time {
	if s == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return &t
	}
	return nil
}

// boxSessionTTL is the conservative expiry stamped on a new
// session when the server's session_expires_at is missing or
// unparsable: Box documents a 7-day session lifetime, so a
// session with unknown expiry is treated as expiring in 7 days
// rather than never — a local row must not outlive the server
// session it describes and then be trusted forever.
const boxSessionTTL = 7 * 24 * time.Hour

// newPersistedSession creates a server upload session and
// persists it before the first part goes out, so an interrupt
// at any point leaves a resumable row. ExpiresAt is the
// server's session_expires_at when it parses, else creation +
// boxSessionTTL (never nil: see above).
func (p *Provider) newPersistedSession(ctx context.Context, parentID, name, ref string, size int64) (*upload.Session, error) {
	created, err := p.createBoxSession(ctx, parentID, name, size)
	if err != nil {
		return nil, err
	}
	ns, err := upload.NewSession(sessionIDFor(p.mountID, ref, size), ref, size, created.PartSize)
	if err != nil {
		return nil, p.wrap("Upload", err)
	}
	ns.RemoteID = created.ID
	ns.Provider = "box" // v0.23.0: marks the owning driver in upload_sessions.provider
	ns.ExpiresAt = parseSessionExpiry(created.SessionExpiresAt)
	if ns.ExpiresAt == nil {
		exp := time.Now().Add(boxSessionTTL)
		ns.ExpiresAt = &exp
	}
	if err := p.store.SaveSession(p.mountID, ns); err != nil {
		return nil, p.wrap("Upload", err)
	}
	return ns, nil
}

// createBoxSession creates a server upload session for a new
// file. The returned part_size is the size every part of this
// session must use (only the last part may be smaller).
func (p *Provider) createBoxSession(ctx context.Context, parentID, name string, size int64) (boxUploadSession, error) {
	var created boxUploadSession
	if err := p.doJSON(ctx, "Upload", http.MethodPost, p.uploadBase+"/files/upload_sessions",
		map[string]any{"folder_id": parentID, "file_size": size, "file_name": name}, &created); err != nil {
		return created, err
	}
	if created.ID == "" || created.PartSize <= 0 {
		return created, p.wrap("Upload", fmt.Errorf("box: upload session create returned no id/part_size"))
	}
	return created, nil
}

// getBoxSession reads a server upload session. A 404 means the
// server forgot the session: errBoxSessionGone (check with
// errors.Is).
func (p *Provider) getBoxSession(ctx context.Context, sessionID string) (boxUploadSession, error) {
	var info boxUploadSession
	req, err := p.newRequest(ctx, http.MethodGet, p.uploadBase+"/files/upload_sessions/"+url.PathEscape(sessionID), nil)
	if err != nil {
		return info, p.wrap("Upload", err)
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return info, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return info, errBoxSessionGone
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return info, p.wrap("Upload", p.readError(resp))
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return info, p.wrap("Upload", err)
	}
	return info, nil
}

// listBoxParts returns every part the server holds for a session,
// paged through GET .../upload_sessions/{id}/parts. A 404 means
// the server forgot the session: errBoxSessionGone.
func (p *Provider) listBoxParts(ctx context.Context, sessionID string) ([]boxCommittedPart, error) {
	var out []boxCommittedPart
	offset := 0
	for {
		u := fmt.Sprintf("%s/files/upload_sessions/%s/parts?limit=%d&offset=%d",
			p.uploadBase, url.PathEscape(sessionID), 1000, offset)
		req, err := p.newRequest(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, p.wrap("Upload", err)
		}
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return nil, p.wrap("Upload", err)
		}
		var page struct {
			TotalCount int                `json:"total_count"`
			Entries    []boxCommittedPart `json:"entries"`
		}
		decodeErr := func() error {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				return errBoxSessionGone
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return p.readError(resp)
			}
			return json.NewDecoder(resp.Body).Decode(&page)
		}()
		if decodeErr != nil {
			if errors.Is(decodeErr, errBoxSessionGone) {
				return nil, decodeErr
			}
			return nil, p.wrap("Upload", decodeErr)
		}
		out = append(out, page.Entries...)
		if len(out) >= page.TotalCount || len(page.Entries) == 0 {
			break
		}
		offset += len(page.Entries)
	}
	return out, nil
}

// putBoxPart PUTs one part (Content-Range + SHA-1 Digest) and
// returns the server's part record for the commit call. A 404
// means the server forgot the session: errBoxSessionGone (check
// with errors.Is), so the caller can rebuild immediately instead
// of failing the attempt and waiting for the next one to notice.
func (p *Provider) putBoxPart(ctx context.Context, sessionID string, offset, totalSize int64, data []byte) (boxCommittedPart, error) {
	var zero boxCommittedPart
	sum := sha1.Sum(data)
	digest := base64.StdEncoding.EncodeToString(sum[:])
	end := offset + int64(len(data)) - 1
	req, err := p.newRequest(ctx, http.MethodPut,
		p.uploadBase+"/files/upload_sessions/"+url.PathEscape(sessionID),
		bytes.NewReader(data))
	if err != nil {
		return zero, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, totalSize))
	req.Header.Set("Digest", "sha="+digest)
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return zero, p.wrap("Upload", err)
	}
	var partResp struct {
		Part boxCommittedPart `json:"part"`
	}
	decodeErr := func() error {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return errBoxSessionGone
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return p.readError(resp)
		}
		return json.NewDecoder(resp.Body).Decode(&partResp)
	}()
	if decodeErr != nil {
		return zero, p.wrap("Upload", decodeErr)
	}
	if partResp.Part.PartID == "" {
		return zero, p.wrap("Upload", fmt.Errorf("box: part upload returned no part_id"))
	}
	return partResp.Part, nil
}

// parseRetryAfter parses a Retry-After header (seconds). Missing
// or unparsable means 1s; the wait is capped at
// commitRetryAfterMax. A 0 (tests) means "retry immediately".
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return time.Second
	}
	if n == 0 {
		return 0
	}
	d := time.Duration(n) * time.Second
	if d > commitRetryAfterMax {
		return commitRetryAfterMax
	}
	return d
}

// commitBoxSession commits an upload session. A 201 returns the
// created file. A 202 Accepted ("parts not ready yet") calls
// onProcessing (if non-nil) so the caller can record the
// processing state, waits the Retry-After, and retries the same
// commit, up to commitMaxAttempts. Any other status, or retries
// exhausted, is an error — the session is retained either way,
// so the next attempt retries the commit without re-uploading.
func (p *Provider) commitBoxSession(ctx context.Context, sessionID string, parts []boxCommittedPart, onProcessing func(time.Duration)) (boxItem, error) {
	var item boxItem
	commitBody := map[string]any{"parts": parts}
	// v0.72.56: the commit attributes carry the source mtime
	// (same field as direct upload); absent = unchanged body.
	// This one place covers both the plain chunked Upload and
	// UploadResumable, which share commitBoxSession.
	if t, ok := storage.UploadModTime(ctx); ok {
		commitBody["attributes"] = map[string]any{
			"content_modified_at": t.UTC().Format(time.RFC3339),
		}
	}
	bodyBytes, err := json.Marshal(commitBody)
	if err != nil {
		return item, p.wrap("Upload", err)
	}
	u := p.uploadBase + "/files/upload_sessions/" + url.PathEscape(sessionID) + "/commit"
	for attempt := 1; attempt <= commitMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return item, p.wrap("Upload", err)
		}
		req, err := p.newRequest(ctx, http.MethodPost, u, bytes.NewReader(bodyBytes))
		if err != nil {
			return item, p.wrap("Upload", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return item, p.wrap("Upload", err)
		}
		switch resp.StatusCode {
		case http.StatusCreated:
			decodeErr := func() error {
				defer resp.Body.Close()
				return json.NewDecoder(resp.Body).Decode(&item)
			}()
			if decodeErr != nil {
				return item, p.wrap("Upload", decodeErr)
			}
			return item, nil
		case http.StatusAccepted:
			wait := parseRetryAfter(resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			if onProcessing != nil {
				onProcessing(wait)
			}
			if attempt == commitMaxAttempts {
				break
			}
			select {
			case <-ctx.Done():
				return item, p.wrap("Upload", ctx.Err())
			case <-time.After(wait):
			}
		default:
			readErr := p.readError(resp)
			_ = resp.Body.Close()
			return item, p.wrap("Upload", readErr)
		}
	}
	return item, p.wrap("Upload", fmt.Errorf(
		"box: commit still processing after %d attempts; session retained for retry", commitMaxAttempts))
}

// boxSessionParts decodes Meta["parts"] (the committed part list
// for the commit call). JSON round-trips numbers as float64, so
// the decode goes through encoding/json into the struct — never
// a direct type assertion on the stored values.
func boxSessionParts(s *upload.Session) []boxCommittedPart {
	v, ok := s.MetaValue("parts")
	if !ok || v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var parts []boxCommittedPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	return parts
}

// setBoxSessionParts stores the committed part list in
// Meta["parts"], sorted by offset (the commit call's order).
func setBoxSessionParts(s *upload.Session, parts []boxCommittedPart) {
	sort.Slice(parts, func(i, j int) bool { return parts[i].Offset < parts[j].Offset })
	s.SetMeta("parts", parts)
}

// verifyBoxParts keeps only the server-reported parts whose
// local bytes still hash (SHA-1) to the server-reported sha1. A
// part is kept only when BOTH hold: the server has it, and the
// local range hashes to what the server recorded. Anything else
// is dropped and re-uploaded. The returned parts are in offset
// order, ready for the commit call.
func (p *Provider) verifyBoxParts(rs storage.SeekableSource, s *upload.Session, server []boxCommittedPart) ([]boxCommittedPart, error) {
	var kept []boxCommittedPart
	for _, sp := range server {
		if sp.PartID == "" || sp.Offset < 0 || s.PartSize <= 0 || sp.Offset%s.PartSize != 0 {
			continue
		}
		n := int(sp.Offset/s.PartSize) + 1
		if n < 1 || n > len(s.Parts) {
			continue
		}
		part := s.Parts[n-1]
		if sp.Size != part.Size {
			continue
		}
		// Seek+Read on purpose, not SectionReader: the app layer
		// wraps the source in a resumableReader that counts only
		// ReadAt (the upload path) toward progress and the
		// limiter. Verification reads are local disk reads — they
		// must not move the progress bar or consume the rate
		// budget.
		if _, err := rs.Seek(sp.Offset, io.SeekStart); err != nil {
			return nil, p.wrap("Upload", err)
		}
		h := sha1.New()
		if _, err := io.CopyN(h, rs, part.Size); err != nil {
			return nil, p.wrap("Upload", err)
		}
		if hex.EncodeToString(h.Sum(nil)) == strings.ToLower(sp.SHA1) {
			kept = append(kept, sp)
		}
		// Mismatch: the local file changed since this part was
		// uploaded (same size, different bytes) — re-upload it.
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Offset < kept[j].Offset })
	return kept, nil
}

// ResumeState reports how many bytes are already confirmed
// uploaded for (ref, size), from the persisted session. 0 means
// "nothing to resume" (no store, no session, or an empty one) —
// never an error for a missing session.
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
	return s.DoneBytes(), nil
}

// UploadResumable implements storage.ResumableUploader for Box.
// It uploads only the parts that are not already confirmed on the
// server, resuming a persisted session when one exists. Small
// files (< 20 MiB), unknown sizes, and mounts without a resume
// store fall back to plain Upload (fresh session, retained — not
// aborted — on failure) — resume is only meaningful for large
// files from a seekable source with a store to remember them in.
// The 20 MiB boundary is Box's own rule (Box requires >= 20 MiB
// for upload sessions), so it is legitimately different from the
// 5 MiB drivers — and the boundary is "<" here because 20 MiB
// is the session minimum, inclusive on the resumable side (see
// R8).
func (p *Provider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	if size < 0 || size < chunkedMinSize || p.store == nil || p.mountID == "" {
		return p.Upload(ctx, ref, rs, size)
	}
	parentRef, name := splitRef(ref)
	if name == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("box: cannot upload to %q: no file name", ref))
	}
	parentID, _, err := p.resolve(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}

	unlock := p.resumeLock(ref)
	defer unlock()

	// Load the persisted session, if any, and reconcile it with
	// the server. The server's session + part list is the truth
	// for "what is stored"; the local SHA-1s are the truth for
	// "the bytes are still the same".
	var s *upload.Session
	stored, err := p.store.LoadSession(p.mountID, ref, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if stored != nil {
		switch {
		case (stored.Provider != "" && stored.Provider != "box") ||
			stored.RemoteID == "" || stored.TotalSize != size ||
			stored.PartSize <= 0 || !stored.IsResumable():
			// Foreign, stale, or finished row: forget it and
			// start fresh below.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		case stored.ExpiresAt != nil && time.Now().After(*stored.ExpiresAt):
			// The session's own expiry has passed: forget it
			// and start fresh below. The old server session
			// is left to expire on its own.
			_ = p.store.DeleteSession(p.mountID, ref, size)
		default:
			info, err := p.getBoxSession(ctx, stored.RemoteID)
			switch {
			case errors.Is(err, errBoxSessionGone):
				// Session expired server-side: forget it and
				// start fresh below.
				_ = p.store.DeleteSession(p.mountID, ref, size)
			case err != nil:
				// Transient failure (network, 5xx, 429): keep
				// the local session and fail the attempt —
				// retrying later is cheaper than rebuilding
				// from scratch.
				return domain.Node{}, err
			case info.PartSize != stored.PartSize:
				// The server disagrees about the part size:
				// never resume into a session with the wrong
				// geometry.
				_ = p.store.DeleteSession(p.mountID, ref, size)
			default:
				if exp := parseSessionExpiry(info.SessionExpiresAt); exp != nil {
					stored.ExpiresAt = exp
				}
				serverParts, err := p.listBoxParts(ctx, stored.RemoteID)
				switch {
				case errors.Is(err, errBoxSessionGone):
					_ = p.store.DeleteSession(p.mountID, ref, size)
				case err != nil:
					return domain.Node{}, err
				default:
					verified, err := p.verifyBoxParts(rs, stored, serverParts)
					if err != nil {
						return domain.Node{}, err
					}
					// The verified set is the ONLY truth now: a
					// part the server has but whose bytes
					// changed, and a part the local record
					// claims but the server lost, both go back
					// to not-done and are re-uploaded below.
					done := make(map[int]string, len(verified))
					for _, vp := range verified {
						done[int(vp.Offset/stored.PartSize)+1] = vp.PartID
					}
					stored.ResetDone(done)
					setBoxSessionParts(stored, verified)
					// A previous attempt may have died while a
					// commit was processing; the parts are all
					// still there, and the commit below retries
					// it — the stale marker goes away.
					stored.SetMeta("commit_state", "")
					if err := p.store.SaveSession(p.mountID, stored); err != nil {
						return domain.Node{}, p.wrap("Upload", err)
					}
					s = stored
				}
			}
		}
	}

	if s == nil {
		ns, err := p.newPersistedSession(ctx, parentID, name, ref, size)
		if err != nil {
			return domain.Node{}, err
		}
		s = ns
	}

	// Upload the missing parts. The SHA-1 of each part is
	// recorded BEFORE its PUT and persisted, so a crash between
	// PUT and MarkDone still leaves a verifiable record; after
	// each successful PUT the session is saved again, so a crash
	// loses at most the part in flight. A part PUT that answers
	// 404 means the server forgot the session mid-upload: the
	// session is rebuilt once, inline, and the upload restarts
	// from part 1 in the fresh session; a second 404 is
	// returned, and the persisted session stays for the next
	// attempt. Never abort.
	rebuilt := false
uploadLoop:
	for {
		for n := 1; n <= len(s.Parts); n++ {
			if err := ctx.Err(); err != nil {
				return domain.Node{}, p.wrap("Upload", err)
			}
			part := s.Parts[n-1]
			if part.Done {
				continue
			}
			offset := int64(n-1) * s.PartSize
			sr := io.NewSectionReader(rs, offset, part.Size)
			data := make([]byte, part.Size)
			if _, err := io.ReadFull(sr, data); err != nil {
				return domain.Node{}, p.wrap("Upload", err)
			}
			sum := sha1.Sum(data)
			sha1hex := hex.EncodeToString(sum[:])
			s.SetPartHash(n, upload.HashSHA1, sha1hex)
			if err := p.store.SaveSession(p.mountID, s); err != nil {
				return domain.Node{}, p.wrap("Upload", err)
			}
			cp, err := p.putBoxPart(ctx, s.RemoteID, offset, size, data)
			if err != nil {
				if errors.Is(err, errBoxSessionGone) && !rebuilt {
					// Session died mid-upload: forget the
					// row and rebuild once, inline.
					rebuilt = true
					_ = p.store.DeleteSession(p.mountID, ref, size)
					ns, cerr := p.newPersistedSession(ctx, parentID, name, ref, size)
					if cerr != nil {
						return domain.Node{}, cerr
					}
					s = ns
					continue uploadLoop
				}
				return domain.Node{}, err
			}
			s.MarkUploaded(n, cp.PartID, sha1hex)
			parts := boxSessionParts(s)
			parts = append(parts, cp)
			setBoxSessionParts(s, parts)
			if err := p.store.SaveSession(p.mountID, s); err != nil {
				return domain.Node{}, p.wrap("Upload", err)
			}
		}
		break
	}

	parts := boxSessionParts(s)
	if len(parts) != len(s.Parts) {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("box: uploaded %d of %d parts", len(parts), len(s.Parts)))
	}
	item, err := p.commitBoxSession(ctx, s.RemoteID, parts, func(time.Duration) {
		// Commit answered 202: the parts are still processing
		// server-side. Record the state so a later attempt (or
		// a human reading the row) can see where it stopped,
		// then retry the same commit.
		s.SetMeta("commit_state", "processing")
		_ = p.store.SaveSession(p.mountID, s)
	})
	if err != nil {
		// The session stays persisted: the next attempt resumes
		// from here (all parts done, commit retried). Never
		// abort — the server still has the parts, and aborting
		// would throw the work away.
		return domain.Node{}, err
	}
	if item.Size != size {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"box: size mismatch after commit: Box says %d, local is %d",
			item.Size, size))
	}
	_ = p.store.DeleteSession(p.mountID, ref, size)
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = item.ID
	p.dirMap[cleanRef(ref)] = false
	p.mu.Unlock()
	return item.node(strings.Trim(ref, "/")), nil
}

// Compile-time check: the Caps flag and the interface must agree
// (contracttest enforces the same at runtime).
var _ storage.ResumableUploader = (*Provider)(nil)
