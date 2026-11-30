// SPDX-License-Identifier: MPL-2.0

package cache

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// uploadSessionRow is the on-disk shape of an upload_sessions row.
// parts_json holds the Session's Parts array (number, size, ETag,
// done) so a restart can pick up exactly where the upload stopped.
type uploadSessionRow struct {
	SessionID string             `json:"sessionId"`
	RemoteID  string             `json:"remoteId"`
	RemoteKey string             `json:"remoteKey"`
	Parts     []upload.PartState `json:"parts"`
}

// SaveSession upserts one resumable-upload session. The caller
// (Drime driver) saves after every part completes, so a crash
// between parts loses at most the part in flight. Besides the
// v0.9.1 columns it persists the v0.23.0 columns: provider,
// session_blob (Session.Meta as one JSON object), chunk_size
// (Session.PartSize — the part size the session was created
// with), fingerprint, expires_at (NULL when Session.ExpiresAt
// is nil) and status ('active' when Session.Status is empty).
func (db *DB) SaveSession(mountID string, s *upload.Session) error {
	row, err := json.Marshal(uploadSessionRow{
		SessionID: s.ID,
		RemoteID:  s.RemoteID,
		RemoteKey: s.RemoteKey,
		Parts:     s.Parts,
	})
	if err != nil {
		return err
	}
	meta := "{}"
	if len(s.Meta) > 0 {
		raw, err := json.Marshal(s.Meta)
		if err != nil {
			return err
		}
		meta = string(raw)
	}
	var expiresAt any
	if s.ExpiresAt != nil {
		expiresAt = s.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	status := s.Status
	if status == "" {
		status = upload.SessionActive
	}
	_, err = db.SQL.Exec(`
		INSERT INTO upload_sessions (mount_id, ref, size, session_id, remote_id, remote_key, parts_json, updated_at,
			provider, session_blob, chunk_size, fingerprint, expires_at, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (mount_id, ref, size) DO UPDATE SET
			session_id = excluded.session_id,
			remote_id = excluded.remote_id,
			remote_key = excluded.remote_key,
			parts_json = excluded.parts_json,
			updated_at = excluded.updated_at,
			provider = excluded.provider,
			session_blob = excluded.session_blob,
			chunk_size = excluded.chunk_size,
			fingerprint = excluded.fingerprint,
			expires_at = excluded.expires_at,
			status = excluded.status`,
		mountID, s.Ref, s.TotalSize, s.ID, s.RemoteID, s.RemoteKey, string(row), time.Now().UTC().Format(time.RFC3339Nano),
		s.Provider, meta, s.PartSize, s.Fingerprint, expiresAt, status)
	return err
}

// LoadSession returns the stored session for (mountID, ref, size),
// or (nil, nil) when there is none — the normal "nothing to
// resume" case, not an error. Rows written before v0.23.0 load
// with the new fields at their defaults (Provider "", Meta nil,
// Fingerprint "", ExpiresAt nil, Status "active"); the part size
// comes from chunk_size when it is > 0, otherwise — as before —
// from the first part in parts_json. A row whose parts_json
// fails the integrity check (wrong count, non-contiguous
// numbers, wrong sizes, sizes not summing to size) is also
// (nil, nil): the session is discarded and the driver rebuilds
// it, never trusted into a truncated completion.
func (db *DB) LoadSession(mountID, ref string, size int64) (*upload.Session, error) {
	var raw, provider, blob, fingerprint, status string
	var sessionID, remoteID, remoteKey string
	var chunkSize int64
	var expiresAt sql.NullString
	err := db.SQL.QueryRow(`
		SELECT session_id, remote_id, remote_key, parts_json,
			provider, session_blob, chunk_size, fingerprint, expires_at, status
		FROM upload_sessions WHERE mount_id = ? AND ref = ? AND size = ?`,
		mountID, ref, size).Scan(&sessionID, &remoteID, &remoteKey, &raw,
		&provider, &blob, &chunkSize, &fingerprint, &expiresAt, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var row uploadSessionRow
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return nil, err
	}
	partSize := chunkSize
	if partSize <= 0 && len(row.Parts) > 0 {
		partSize = row.Parts[0].Size
	}
	s, err := upload.NewSession(sessionID, ref, size, partSize)
	if err != nil {
		return nil, err
	}
	s.RemoteID = remoteID
	s.RemoteKey = remoteKey
	s.Parts = row.Parts
	if !s.PartsValid() {
		// Corrupt part list (hand-edited row, torn write):
		// discard the session instead of trusting it.
		return nil, nil
	}
	s.Provider = provider
	s.Fingerprint = fingerprint
	if status == "" {
		status = upload.SessionActive
	}
	s.Status = status
	if blob != "" && blob != "{}" {
		var meta map[string]any
		if err := json.Unmarshal([]byte(blob), &meta); err != nil {
			return nil, err
		}
		s.Meta = meta
	}
	if expiresAt.Valid && expiresAt.String != "" {
		if t, err := time.Parse(time.RFC3339Nano, expiresAt.String); err != nil {
			return nil, err
		} else {
			s.ExpiresAt = &t
		}
	}
	return s, nil
}

// DeleteSession removes a session row — called when its upload
// completes, or when the session is proven dead server-side and a
// fresh one takes over.
func (db *DB) DeleteSession(mountID, ref string, size int64) error {
	_, err := db.SQL.Exec(`
		DELETE FROM upload_sessions WHERE mount_id = ? AND ref = ? AND size = ?`,
		mountID, ref, size)
	return err
}
