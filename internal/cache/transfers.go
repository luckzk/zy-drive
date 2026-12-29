// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/logredact"
)

// SaveTransfer persists a transfer. It implements transfer.Store.
// Vault-mount refs / display name / error are sealed at rest
// (v0.71.0) and opened again on load; the in-memory transfer is
// never mutated.
func (db *DB) SaveTransfer(t *domain.Transfer) error {
	cp := *t
	t = &cp
	// Provider error text can embed token URLs; redact before
	// it lands (and before vault sealing, so the opened text
	// is already clean).
	t.Error = logredact.Redact(t.Error)
	var err error
	// Either side being a vault seals both refs: the other
	// side's local path carries the plaintext file name too.
	if db.vaultMount(t.SrcMount) || db.vaultMount(t.DstMount) {
		mount := t.SrcMount
		if !db.vaultMount(mount) {
			mount = t.DstMount
		}
		if t.SrcRef, err = db.sealField(mount, t.SrcRef); err != nil {
			return err
		}
		if t.DstRef, err = db.sealField(mount, t.DstRef); err != nil {
			return err
		}
	}
	if db.vaultMount(t.SrcMount) || db.vaultMount(t.DstMount) {
		// Display name and error text can carry the plaintext
		// file name / path; seal both under the vault side.
		mount := t.SrcMount
		if !db.vaultMount(mount) {
			mount = t.DstMount
		}
		if t.DisplayName, err = db.sealField(mount, t.DisplayName); err != nil {
			return err
		}
		if t.Error, err = db.sealField(mount, t.Error); err != nil {
			return err
		}
	}
	_, err = db.SQL.Exec(`INSERT INTO transfers
		(id, kind, job_id, run_id, src_mount, src_ref, dst_mount, dst_ref, display_name,
		 size, done, status, speed_bps, retries, error, session_id, delete_source,
		 done_parts, total_parts, part_size, resumed_bytes, resumed, gpg_key_id, instant, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
		kind=excluded.kind, job_id=excluded.job_id, run_id=excluded.run_id,
		src_mount=excluded.src_mount, src_ref=excluded.src_ref,
		dst_mount=excluded.dst_mount, dst_ref=excluded.dst_ref,
		display_name=excluded.display_name,
		size=excluded.size, done=excluded.done, status=excluded.status,
		speed_bps=excluded.speed_bps, retries=excluded.retries,
		error=excluded.error, session_id=excluded.session_id,
		delete_source=excluded.delete_source,
		done_parts=excluded.done_parts, total_parts=excluded.total_parts,
		part_size=excluded.part_size, resumed_bytes=excluded.resumed_bytes,
		resumed=excluded.resumed, gpg_key_id=excluded.gpg_key_id, instant=excluded.instant,
		updated_at=excluded.updated_at`,
		t.ID, string(t.Kind), t.JobID, t.RunID, t.SrcMount, t.SrcRef, t.DstMount, t.DstRef, t.DisplayName,
		t.Size, t.Done, string(t.Status), t.SpeedBps, t.Retries, t.Error, t.SessionID, boolToInt(t.DeleteSource),
		t.DoneParts, t.TotalParts, t.PartSize, t.ResumedBytes, boolToInt(t.Resumed), t.GPGKeyID, boolToInt(t.Instant),
		t.CreatedAt.UTC().Format(time.RFC3339), t.UpdatedAt.UTC().Format(time.RFC3339))
	return err
}

// LoadTransfers returns transfers in the given status.
func (db *DB) LoadTransfers(status domain.TransferStatus) ([]*domain.Transfer, error) {
	rows, err := db.SQL.Query(`SELECT id, kind, job_id, run_id, src_mount, src_ref,
		dst_mount, dst_ref, display_name, size, done, status, speed_bps, retries, error, session_id, delete_source,
		done_parts, total_parts, part_size, resumed_bytes, resumed, gpg_key_id, instant,
		created_at, updated_at FROM transfers WHERE status = ? ORDER BY created_at ASC`,
		string(status))
	if err != nil {
		return nil, fmt.Errorf("cache: load transfers: %w", err)
	}
	defer rows.Close()
	return db.scanTransfers(rows)
}

// LoadInterrupted returns transfers that were running when the process
// died, so the queue can mark them interrupted on startup.
func (db *DB) LoadInterrupted() ([]*domain.Transfer, error) {
	rows, err := db.SQL.Query(`SELECT id, kind, job_id, run_id, src_mount, src_ref,
		dst_mount, dst_ref, display_name, size, done, status, speed_bps, retries, error, session_id, delete_source,
		done_parts, total_parts, part_size, resumed_bytes, resumed, gpg_key_id, instant,
		created_at, updated_at FROM transfers WHERE status IN ('running','queued') ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("cache: load interrupted: %w", err)
	}
	defer rows.Close()
	return db.scanTransfers(rows)
}

func (db *DB) scanTransfers(rows *sql.Rows) ([]*domain.Transfer, error) {
	var out []*domain.Transfer
	for rows.Next() {
		var t domain.Transfer
		var kind, status, createdAt, updatedAt string
		var deleteSource, resumed, instant int
		if err := rows.Scan(&t.ID, &kind, &t.JobID, &t.RunID, &t.SrcMount, &t.SrcRef,
			&t.DstMount, &t.DstRef, &t.DisplayName, &t.Size, &t.Done, &status, &t.SpeedBps, &t.Retries,
			&t.Error, &t.SessionID, &deleteSource,
			&t.DoneParts, &t.TotalParts, &t.PartSize, &t.ResumedBytes, &resumed, &t.GPGKeyID, &instant,
			&createdAt, &updatedAt); err != nil {
			return nil, err
		}
		t.Kind = domain.TransferKind(kind)
		t.Status = domain.TransferStatus(status)
		t.DeleteSource = deleteSource != 0
		t.Resumed = resumed != 0
		t.Instant = instant != 0
		var err error
		if db.vaultMount(t.SrcMount) || db.vaultMount(t.DstMount) {
			mount := t.SrcMount
			if !db.vaultMount(mount) {
				mount = t.DstMount
			}
			if t.SrcRef, err = db.openField(mount, t.SrcRef); err != nil {
				return nil, err
			}
			if t.DstRef, err = db.openField(mount, t.DstRef); err != nil {
				return nil, err
			}
		}
		if db.vaultMount(t.SrcMount) || db.vaultMount(t.DstMount) {
			mount := t.SrcMount
			if !db.vaultMount(mount) {
				mount = t.DstMount
			}
			if t.DisplayName, err = db.openField(mount, t.DisplayName); err != nil {
				return nil, err
			}
			if t.Error, err = db.openField(mount, t.Error); err != nil {
				return nil, err
			}
		}
		t.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
		t.UpdatedAt, _ = time.Parse(time.RFC3339, updatedAt)
		out = append(out, &t)
	}
	return out, rows.Err()
}
