// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/logredact"
)

// rundetail.go persists per-run panel detail (v0.72.39) and the
// last scan snapshot+plan per job. Both are opaque JSON strings
// here: the progress shape belongs to agentapi and the plan
// shape to the sync engine, and cache must not import either
// (agentapi's server imports cache).

// SaveRunDetail upserts one run's progress JSON. The JSON
// carries the run's log lines, last error and failed-item
// errors, so the whole text is redacted before it lands
// (credential shapes only — paths, names and counts pass
// through; see logredact).
func (db *DB) SaveRunDetail(runID, jobID, progressJSON string) error {
	if runID == "" || jobID == "" {
		return nil
	}
	_, err := db.SQL.Exec(`INSERT INTO run_details (run_id, job_id, progress_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET job_id=excluded.job_id,
			progress_json=excluded.progress_json, updated_at=excluded.updated_at`,
		runID, jobID, logredact.Redact(progressJSON), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("cache: save run detail: %w", err)
	}
	return nil
}

// GetRunDetail returns one run's progress JSON.
func (db *DB) GetRunDetail(runID string) (string, bool, error) {
	var s string
	err := db.SQL.QueryRow(`SELECT progress_json FROM run_details WHERE run_id = ?`, runID).Scan(&s)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cache: get run detail: %w", err)
	}
	return s, true, nil
}

// LatestRunDetail returns the most recently updated detail of a
// job (the panel's default view when nothing is live).
func (db *DB) LatestRunDetail(jobID string) (string, bool, error) {
	var s string
	err := db.SQL.QueryRow(`SELECT progress_json FROM run_details
		WHERE job_id = ? ORDER BY updated_at DESC LIMIT 1`, jobID).Scan(&s)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cache: latest run detail: %w", err)
	}
	return s, true, nil
}

// SyncSnapshotRow is one stored scan snapshot+plan.
type SyncSnapshotRow struct {
	JobID       string
	Fingerprint string
	PlanJSON    string
	SrcJSON     string
	DstJSON     string
	ScannedAt   time.Time
	Outcome     string // "" | completed | failed | cancelled | interrupted
	// DeltaCursor is the source change cursor captured before
	// this round's source scan (v0.72.73 免重扫增量); completing
	// the round binds it to the promoted baseline. "" = none.
	DeltaCursor string
}

// SaveSyncSnapshot upserts a job's snapshot. A fingerprint
// change clears the completed-item marks (they belong to the
// old settings' plan); same fingerprint keeps them, so an
// editor re-preview does not resurrect already-copied files.
func (db *DB) SaveSyncSnapshot(row *SyncSnapshotRow) error {
	var oldFP string
	err := db.SQL.QueryRow(`SELECT fingerprint FROM sync_snapshots WHERE job_id = ?`, row.JobID).Scan(&oldFP)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cache: save snapshot: %w", err)
	}
	if err == nil && oldFP != row.Fingerprint {
		if _, err := db.SQL.Exec(`DELETE FROM sync_snapshot_done WHERE job_id = ?`, row.JobID); err != nil {
			return fmt.Errorf("cache: save snapshot clear done: %w", err)
		}
	}
	_, err = db.SQL.Exec(`INSERT INTO sync_snapshots (job_id, fingerprint, plan_json, src_json, dst_json, scanned_at, outcome, delta_cursor)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET fingerprint=excluded.fingerprint,
			plan_json=excluded.plan_json, src_json=excluded.src_json,
			dst_json=excluded.dst_json, scanned_at=excluded.scanned_at,
			outcome=excluded.outcome, delta_cursor=excluded.delta_cursor`,
		row.JobID, row.Fingerprint, row.PlanJSON, row.SrcJSON, row.DstJSON,
		row.ScannedAt.UTC().Format(time.RFC3339), row.Outcome, row.DeltaCursor)
	if err != nil {
		return fmt.Errorf("cache: save snapshot: %w", err)
	}
	return nil
}

// GetSyncSnapshot loads a job's stored snapshot, if any.
func (db *DB) GetSyncSnapshot(jobID string) (*SyncSnapshotRow, bool, error) {
	var r SyncSnapshotRow
	var scanned string
	err := db.SQL.QueryRow(`SELECT job_id, fingerprint, plan_json, src_json, dst_json, scanned_at, outcome, delta_cursor
		FROM sync_snapshots WHERE job_id = ?`, jobID).
		Scan(&r.JobID, &r.Fingerprint, &r.PlanJSON, &r.SrcJSON, &r.DstJSON, &scanned, &r.Outcome, &r.DeltaCursor)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cache: get snapshot: %w", err)
	}
	r.ScannedAt, _ = time.Parse(time.RFC3339, scanned)
	return &r, true, nil
}

// SetSnapshotOutcome records how the run against the stored
// snapshot ended. Completion deletes the snapshot instead
// (DeleteSyncSnapshot); the completed value only remains on
// rows written before v0.72.50, where it still blocks reuse.
func (db *DB) SetSnapshotOutcome(jobID, outcome string) error {
	_, err := db.SQL.Exec(`UPDATE sync_snapshots SET outcome = ? WHERE job_id = ?`, outcome, jobID)
	if err != nil {
		return fmt.Errorf("cache: set snapshot outcome: %w", err)
	}
	return nil
}

// DeleteSyncSnapshot removes a job's snapshot and its
// done-marks (v0.72.50: a completed round invalidates its
// snapshot, so the next start rescans from scratch).
func (db *DB) DeleteSyncSnapshot(jobID string) error {
	if _, err := db.SQL.Exec(`DELETE FROM sync_snapshots WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete snapshot: %w", err)
	}
	if _, err := db.SQL.Exec(`DELETE FROM sync_snapshot_done WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete snapshot done: %w", err)
	}
	return nil
}

// MarkSnapshotItemDone records one plan item completed against
// the stored snapshot.
func (db *DB) MarkSnapshotItemDone(jobID, path, action string, size int64) error {
	_, err := db.SQL.Exec(`INSERT OR IGNORE INTO sync_snapshot_done (job_id, path, action, size)
		VALUES (?, ?, ?, ?)`, jobID, path, action, size)
	if err != nil {
		return fmt.Errorf("cache: mark snapshot done: %w", err)
	}
	return nil
}

// SnapshotDoneKey identifies a completed plan item.
type SnapshotDoneKey struct {
	Path   string
	Action string
	Size   int64
}

// ListSnapshotDone returns the completed-item set of a job.
func (db *DB) ListSnapshotDone(jobID string) (map[SnapshotDoneKey]bool, error) {
	rows, err := db.SQL.Query(`SELECT path, action, size FROM sync_snapshot_done WHERE job_id = ?`, jobID)
	if err != nil {
		return nil, fmt.Errorf("cache: list snapshot done: %w", err)
	}
	defer rows.Close()
	out := map[SnapshotDoneKey]bool{}
	for rows.Next() {
		var k SnapshotDoneKey
		if err := rows.Scan(&k.Path, &k.Action, &k.Size); err != nil {
			return nil, fmt.Errorf("cache: list snapshot done: %w", err)
		}
		out[k] = true
	}
	return out, rows.Err()
}

// SyncBaselineRow is the last completed round's baseline
// (v0.72.51 增量同步): the source listing that round synced
// from, plus the target listing as it stood after the round.
// Kept apart from the unfinished-round snapshot so previews
// and interrupted rounds never advance it.
type SyncBaselineRow struct {
	JobID       string
	Fingerprint string
	SrcJSON     string
	DstJSON     string
	ScannedAt   time.Time
	// DeltaCursor is the source change cursor bound to this
	// baseline (v0.72.73): captured before the scan that built
	// SrcJSON, so every change after that moment is replayable
	// from it and 增量同步 need not rescan the source. "" =
	// legacy baseline / non-Delta source — rescan incremental
	// captures one for next time.
	DeltaCursor string
}

// SaveSyncBaseline upserts a job's completed-round baseline.
func (db *DB) SaveSyncBaseline(row *SyncBaselineRow) error {
	_, err := db.SQL.Exec(`INSERT INTO sync_incremental_baselines (job_id, fingerprint, src_json, dst_json, scanned_at, delta_cursor)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET fingerprint=excluded.fingerprint,
			src_json=excluded.src_json, dst_json=excluded.dst_json,
			scanned_at=excluded.scanned_at, delta_cursor=excluded.delta_cursor`,
		row.JobID, row.Fingerprint, row.SrcJSON, row.DstJSON,
		row.ScannedAt.UTC().Format(time.RFC3339), row.DeltaCursor)
	if err != nil {
		return fmt.Errorf("cache: save baseline: %w", err)
	}
	return nil
}

// GetSyncBaseline loads a job's baseline, if any.
func (db *DB) GetSyncBaseline(jobID string) (*SyncBaselineRow, bool, error) {
	var r SyncBaselineRow
	var scanned string
	err := db.SQL.QueryRow(`SELECT job_id, fingerprint, src_json, dst_json, scanned_at, delta_cursor
		FROM sync_incremental_baselines WHERE job_id = ?`, jobID).
		Scan(&r.JobID, &r.Fingerprint, &r.SrcJSON, &r.DstJSON, &scanned, &r.DeltaCursor)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cache: get baseline: %w", err)
	}
	r.ScannedAt, _ = time.Parse(time.RFC3339, scanned)
	return &r, true, nil
}
