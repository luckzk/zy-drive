// SPDX-License-Identifier: MPL-2.0
// Package upload provides the resumable-upload session skeleton shared
// by all drivers. A session (ID + uploaded parts) is persisted by the
// transfer engine, so an interrupted upload continues from the last
// confirmed part instead of restarting from zero. Part sizes come from
// the driver's Caps, never from a global constant.
package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"sync"
	"time"
)

// Hash algorithm identifiers for PartState.HashAlgo — the
// algorithm that produced the value in PartState.MD5. The
// per-part hash is driver-defined (v0.23.0): Drime records an
// MD5, Box a SHA-1 (required by its commit call), Dropbox its
// content hash (SHA-256 over the concatenated per-block
// SHA-256s), S3 the MD5 of the part bytes, OneDrive a SHA-256
// of the part bytes (v0.25.0: the server tracks byte ranges but
// reports no per-range hash, so the driver records its own).
// MEGA chunk MACs are not hashes: they live in Session.Meta,
// not here. An empty HashAlgo means HashMD5 — that is what
// every row written before v0.23.0 carries.
const (
	HashMD5     = "md5"
	HashSHA1    = "sha1"
	HashSHA256  = "sha256"
	HashDropbox = "dropbox-content-hash"
)

// Session lifecycle states (upload_sessions.status, v0.23.0).
// Only SessionActive resumes: a leftover SessionDone row must
// never resume (success deletes the row; "done" exists only
// for a driver that marks before deleting), SessionExpired /
// SessionAbandoned rows are kept for diagnosis and likewise
// never resume. LoadSession returns the row as stored; the
// caller checks IsResumable.
const (
	SessionActive    = "active"
	SessionDone      = "done"
	SessionExpired   = "expired"
	SessionAbandoned = "abandoned"
)

// PartState is one uploaded chunk. MD5 is the hex per-part hash
// of the part's bytes as they were sent, in the algorithm named
// by HashAlgo (the field keeps its historical name: Drime uses
// MD5, and every row written before v0.23.0 stores an MD5
// here). It is recorded BEFORE the PUT, so a crash between PUT
// and MarkDone still leaves a verifiable record: on resume the
// driver re-hashes the local range and only trusts a
// server-reported part when the hashes match, so a file edited
// in place between attempts (same size, different bytes) can
// never silently mix old and new parts. The server's ETag is
// NOT used for this check: its format is provider-defined (R2
// returns an MD5, others may not), and the local hash works
// either way. S3 still compares the ETag it recorded at upload
// time against the server's list (PartState.ETag, a separate
// field) — that is an ETag comparison, not a hash. Empty MD5
// means "unverified": re-upload.
type PartState struct {
	Number int    `json:"number"`
	Size   int64  `json:"size"`
	ETag   string `json:"etag,omitempty"`
	Done   bool   `json:"done"`
	MD5    string `json:"md5,omitempty"`
	// HashAlgo names the algorithm behind MD5 (see the Hash*
	// constants). Empty means HashMD5. Added v0.23.0; old
	// parts_json without it still loads as MD5.
	HashAlgo string `json:"hashAlgo,omitempty"`
}

// Session is a resumable upload. Drivers translate it to their own
// session API (S3 MultipartUploadId, Dropbox upload_session_id,
// Drive resumable URI, OneDrive uploadSession URL).
type Session struct {
	ID  string `json:"id"`
	Ref string `json:"ref"`
	// PartSize is the chunk size the session was created with,
	// persisted in upload_sessions.chunk_size (v0.23.0; older
	// rows derive it from Parts[0].Size on load). A stored
	// session whose PartSize differs from the driver's current
	// part size must be discarded and rebuilt, never resumed.
	PartSize  int64       `json:"partSize"`
	TotalSize int64       `json:"totalSize"`
	Parts     []PartState `json:"parts"`
	RemoteID  string      `json:"remoteId,omitempty"`  // driver-side session handle (Drime uploadId)
	RemoteKey string      `json:"remoteKey,omitempty"` // driver-side object key (Drime S3 key)

	// Provider is the driver that owns the session ("drime",
	// "s3", "onedrive", ...), persisted in
	// upload_sessions.provider. "" on rows written before
	// v0.23.0. A driver must only resume a session whose
	// Provider is its own name (or empty, for legacy Drime
	// rows); a session owned by another driver is never
	// resumed, even on the same mount.
	Provider string `json:"provider,omitempty"`
	// ExpiresAt is the server-side expiry of the upload
	// session, persisted in upload_sessions.expires_at
	// (RFC 3339). Nil means no known expiry (Drime, S3,
	// MEGA). A driver must treat a past ExpiresAt as dead:
	// delete the row and start a fresh session, exactly like
	// a server-reported "unknown session".
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// Fingerprint is the resume fingerprint of the source
	// file, persisted in upload_sessions.fingerprint (see
	// ComputeFingerprint): resume only when the current file
	// recomputes to the same value. "" on rows written before
	// v0.23.0 — those rows skip the fingerprint check and
	// rely on the per-part hash verification, as before.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Meta is driver-specific extra session state, persisted
	// as one JSON object in upload_sessions.session_blob.
	// Keys are driver-defined; values must be JSON-able and
	// must never hold secrets (no tokens, no keys). Known
	// uses, by driver: OneDrive "expirationDateTime" (the
	// raw server value; also mirrored in ExpiresAt), Box
	// "partSize" + "parts" (committed part list), S3
	// "etagList" (part number -> ETag, for Complete), MEGA
	// "chunkMacs" (per-chunk MAC chain). Drivers read their
	// own keys back with MetaValue and type-assert (JSON
	// round-trips numbers as float64 — store integers as
	// strings or decode via encoding/json into a struct).
	Meta map[string]any `json:"meta,omitempty"`
	// Status is the session lifecycle state (see the
	// Session* constants), persisted in
	// upload_sessions.status. "" reads as SessionActive.
	// Only SessionActive resumes.
	Status string `json:"status,omitempty"`

	mu sync.Mutex
}

// ComputeFingerprint builds the resume fingerprint for a file:
// "<size>:<mtimeUnixNano>:<sha256hex>", where the hash covers
// head — the first up to 1 MiB of the file as the caller read
// it. Two files with the same size but different bytes (or a
// different mtime) fingerprint differently, so a same-size edit
// between attempts can never resume into a corrupt mix. The
// caller passes head = first min(1 MiB, size) bytes; hashing
// only the head keeps the check cheap on multi-gigabyte files
// (the per-part hashes still verify every byte on resume).
func ComputeFingerprint(size int64, modTime time.Time, head []byte) string {
	sum := sha256.Sum256(head)
	return strconv.FormatInt(size, 10) + ":" +
		strconv.FormatInt(modTime.UnixNano(), 10) + ":" +
		hex.EncodeToString(sum[:])
}

// IsResumable reports whether this session may be resumed:
// Status empty (pre-v0.23.0 rows) or SessionActive. Any other
// status — done, expired, abandoned — must be treated as "no
// session": delete the row (or leave it for diagnosis) and
// start fresh.
func (s *Session) IsResumable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Status == "" || s.Status == SessionActive
}

// SetMeta stores one driver-specific extra (see Session.Meta).
// It creates the map on first use.
func (s *Session) SetMeta(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Meta == nil {
		s.Meta = map[string]any{}
	}
	s.Meta[key] = value
}

// MetaValue returns one driver-specific extra (see Session.Meta).
func (s *Session) MetaValue(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.Meta[key]
	return v, ok
}

// Store persists upload sessions across restarts. Keys are
// (mountID, ref, size): the same file uploaded again after a
// restart resumes the same session instead of starting over.
// LoadSession returns (nil, nil) when no session exists — that is
// the normal "nothing to resume" case, not an error. All methods
// must be safe for concurrent use. (No context: the SQLite store
// in internal/cache is context-free, like the rest of that
// package; a driver that needs cancellation cancels its own
// network calls, not the local write.)
type Store interface {
	SaveSession(mountID string, s *Session) error
	LoadSession(mountID, ref string, size int64) (*Session, error)
	DeleteSession(mountID, ref string, size int64) error
}

// NextPart returns the first part not yet confirmed done, or -1.
func (s *Session) NextPart() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.Parts {
		if !p.Done {
			return i
		}
	}
	return -1
}

// MarkDone records a completed part.
func (s *Session) MarkDone(number int, etag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Parts {
		if s.Parts[i].Number == number {
			s.Parts[i].Done = true
			s.Parts[i].ETag = etag
		}
	}
}

// SetPartHash records the per-part hash of a part's bytes
// before it is sent, in the algorithm named by algo (see the
// Hash* constants), so a crash between the PUT and MarkDone
// still leaves a verifiable record. Done is left untouched.
func (s *Session) SetPartHash(number int, algo, hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Parts {
		if s.Parts[i].Number == number {
			s.Parts[i].HashAlgo = algo
			s.Parts[i].MD5 = hash
		}
	}
}

// SetPartMD5 records the MD5 of a part's bytes before it is sent,
// so a crash between the PUT and MarkDone still leaves a
// verifiable record. Done is left untouched.
func (s *Session) SetPartMD5(number int, md5sum string) {
	s.SetPartHash(number, HashMD5, md5sum)
}

// MarkUploaded records a completed part together with the MD5 of
// the bytes that were sent (see PartState.MD5). A part with no
// HashAlgo yet is recorded as HashMD5.
func (s *Session) MarkUploaded(number int, etag, md5sum string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Parts {
		if s.Parts[i].Number == number {
			s.Parts[i].Done = true
			s.Parts[i].ETag = etag
			s.Parts[i].MD5 = md5sum
			if s.Parts[i].HashAlgo == "" {
				s.Parts[i].HashAlgo = HashMD5
			}
		}
	}
}

// ResetDone replaces the done set with exactly the given parts
// (part number -> ETag). Parts not in the map become not-done
// with an empty ETag. The driver calls this after reconciling a
// persisted session with the server: a part the server has but
// whose local bytes changed, and a part the local record claims
// but the server lost, both go back to not-done. The MD5 is left
// alone — it records what was last sent for that part, and the
// next upload of the part overwrites it.
func (s *Session) ResetDone(done map[int]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Parts {
		if etag, ok := done[s.Parts[i].Number]; ok {
			s.Parts[i].Done = true
			s.Parts[i].ETag = etag
		} else {
			s.Parts[i].Done = false
			s.Parts[i].ETag = ""
		}
	}
}

// PartsValid reports whether the part list is complete and
// consistent with (TotalSize, PartSize): the count must be
// exactly ceil(TotalSize/PartSize) (zero parts for an empty
// file), the numbers must run 1..N in order, every part but the
// last must be exactly PartSize, the last must be the remainder,
// and the sizes must sum to TotalSize. LoadSession uses it to
// reject a hand-edited or half-written parts_json: a corrupt
// part list must never be trusted into a truncated completion.
// A session built by NewSession always passes.
func (s *Session) PartsValid() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.TotalSize < 0 || s.PartSize <= 0 {
		return false
	}
	want := 0
	if s.TotalSize > 0 {
		want = int((s.TotalSize + s.PartSize - 1) / s.PartSize)
	}
	if len(s.Parts) != want {
		return false
	}
	var sum int64
	for i, p := range s.Parts {
		if p.Number != i+1 || p.Size <= 0 {
			return false
		}
		wantSize := s.PartSize
		if i == want-1 {
			wantSize = s.TotalSize - int64(i)*s.PartSize
		}
		if p.Size != wantSize {
			return false
		}
		sum += p.Size
	}
	return sum == s.TotalSize
}

// DoneBytes returns how many bytes are already confirmed uploaded.
func (s *Session) DoneBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, p := range s.Parts {
		if p.Done {
			n += p.Size
		}
	}
	return n
}

// NewSession splits totalSize into parts of partSize (last part may be
// smaller). partSize must come from the driver's Caps().MinPartSize.
func NewSession(id, ref string, totalSize, partSize int64) (*Session, error) {
	if partSize <= 0 {
		return nil, errors.New("upload: partSize must be > 0")
	}
	if totalSize < 0 {
		return nil, errors.New("upload: totalSize must be >= 0")
	}
	var parts []PartState
	var off int64
	num := 1
	for off < totalSize {
		sz := partSize
		if off+sz > totalSize {
			sz = totalSize - off
		}
		parts = append(parts, PartState{Number: num, Size: sz})
		off += sz
		num++
	}
	return &Session{ID: id, Ref: ref, PartSize: partSize, TotalSize: totalSize, Parts: parts}, nil
}

// Uploader is the driver-side end of a session: it uploads one part and
// completes the session. Kept intentionally small — drivers implement
// it against their own multipart APIs.
type Uploader interface {
	UploadPart(ctx context.Context, s *Session, part PartState, r io.Reader) (etag string, err error)
	Complete(ctx context.Context, s *Session) error
	Abort(ctx context.Context, s *Session) error
}
