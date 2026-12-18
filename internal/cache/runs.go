// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/logredact"
)

// runs.go persists sync runs: one row per execution (status, plan
// summary, times, error) plus one row per plan item (done/error).
// The Agent writes here on every scheduled/immediate run and the
// desktop reads it back — a run record is the proof a scheduled job
// actually ran, and it survives restarts on both sides.

// MarkInterruptedRuns rewrites every leftover running/pending
// run to interrupted (v0.72.38). Called once at process startup
// (Agent server / desktop main — never from CLI subcommands,
// which may run beside a live server): at that point no run of
// this process is in flight yet, so any row still saying
// "running" belongs to a previous life that died or was
// restarted mid-run (the 2026-12-14 Agent binary swap left two
// records stuck at 运行中 forever). Covers stock rows from
// before this fix too, since it matches on status alone.
// ended_at is stamped with the discovery time; an existing
// error is kept, otherwise reason (human words) fills it.
// Returns the distinct job ids corrected by THIS call
// (v0.72.46): auto-resume must only restart jobs this restart
// actually interrupted, never a job whose latest run was
// interrupted days ago and deliberately left alone since.
func (db *DB) MarkInterruptedRuns(reason string, now time.Time) ([]string, error) {
	rows, err := db.SQL.Query(`SELECT DISTINCT job_id FROM runs WHERE status IN (?, ?)`,
		string(domain.RunRunning), string(domain.RunPending))
	if err != nil {
		return nil, fmt.Errorf("cache: mark interrupted runs: %w", err)
	}
	var jobIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("cache: mark interrupted runs: %w", err)
		}
		jobIDs = append(jobIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("cache: mark interrupted runs: %w", err)
	}
	rows.Close()
	if _, err := db.SQL.Exec(`UPDATE runs
		SET status = ?, ended_at = COALESCE(ended_at, ?),
			error = CASE WHEN error = '' THEN ? ELSE error END
		WHERE status IN (?, ?)`,
		string(domain.RunInterrupted), now.UTC().Format(time.RFC3339), logredact.Redact(reason),
		string(domain.RunRunning), string(domain.RunPending)); err != nil {
		return nil, fmt.Errorf("cache: mark interrupted runs: %w", err)
	}
	return jobIDs, nil
}

// SaveRun upserts one run row. The runner calls it when a run
// starts (status running) and again when it ends (completed/failed);
// a crashed run stays "running" only until the next startup's
// MarkInterruptedRuns rewrites it to interrupted.
func (db *DB) SaveRun(r *domain.Run) error {
	planJSON := "{}"
	if r.Plan != nil {
		if b, err := json.Marshal(r.Plan); err == nil {
			planJSON = string(b)
		}
	}
	var ended any
	if r.EndedAt != nil {
		ended = r.EndedAt.UTC().Format(time.RFC3339)
	}
	if _, err := db.SQL.Exec(`INSERT INTO runs (id, job_id, status, plan_json, started_at, ended_at, error, deferred_deletes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET job_id=excluded.job_id, status=excluded.status,
			plan_json=excluded.plan_json, started_at=excluded.started_at,
			ended_at=excluded.ended_at, error=excluded.error,
			deferred_deletes=excluded.deferred_deletes`,
		r.ID, r.JobID, string(r.Status), planJSON,
		r.StartedAt.UTC().Format(time.RFC3339), ended, logredact.Redact(r.Error), r.DeferredDeletes); err != nil {
		return fmt.Errorf("cache: save run: %w", err)
	}
	return nil
}

// ListRuns returns a job's runs, newest first (limit <= 0 means all).
func (db *DB) ListRuns(jobID string, limit int) ([]*domain.Run, error) {
	q := `SELECT id, job_id, status, plan_json, started_at, ended_at, error, deferred_deletes
		FROM runs WHERE job_id = ? ORDER BY started_at DESC`
	args := []any{jobID}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.SQL.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("cache: list runs: %w", err)
	}
	defer rows.Close()
	out := []*domain.Run{}
	for rows.Next() {
		var r domain.Run
		var status, planJSON, started string
		var ended sql.NullString
		if err := rows.Scan(&r.ID, &r.JobID, &status, &planJSON, &started, &ended, &r.Error, &r.DeferredDeletes); err != nil {
			return nil, fmt.Errorf("cache: list runs: %w", err)
		}
		r.Status = domain.RunStatus(status)
		if planJSON != "" && planJSON != "{}" {
			var p domain.PlanSummary
			if err := json.Unmarshal([]byte(planJSON), &p); err == nil {
				r.Plan = &p
			}
		}
		if t, err := time.Parse(time.RFC3339, started); err == nil {
			r.StartedAt = t
		}
		if ended.Valid {
			if t, err := time.Parse(time.RFC3339, ended.String); err == nil {
				r.EndedAt = &t
			}
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// GetRun returns one run by ID (v0.72.42: reconciling a
// persisted panel detail against its run record). Found=false
// when no such run exists.
func (db *DB) GetRun(runID string) (*domain.Run, bool, error) {
	var r domain.Run
	var status, planJSON, started string
	var ended sql.NullString
	err := db.SQL.QueryRow(`SELECT id, job_id, status, plan_json, started_at, ended_at, error, deferred_deletes
		FROM runs WHERE id = ?`, runID).
		Scan(&r.ID, &r.JobID, &status, &planJSON, &started, &ended, &r.Error, &r.DeferredDeletes)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cache: get run: %w", err)
	}
	r.Status = domain.RunStatus(status)
	if planJSON != "" && planJSON != "{}" {
		var pl domain.PlanSummary
		if err := json.Unmarshal([]byte(planJSON), &pl); err == nil {
			r.Plan = &pl
		}
	}
	if t, err := time.Parse(time.RFC3339, started); err == nil {
		r.StartedAt = t
	}
	if ended.Valid {
		if t, err := time.Parse(time.RFC3339, ended.String); err == nil {
			r.EndedAt = &t
		}
	}
	return &r, true, nil
}

// SaveRunItems replaces a run's item rows in one transaction.
func (db *DB) SaveRunItems(runID string, items []domain.RunItem) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM run_items WHERE run_id = ?`, runID); err != nil {
		return fmt.Errorf("cache: save run items: %w", err)
	}
	for _, it := range items {
		done := 0
		if it.Done {
			done = 1
		}
		if _, err := tx.Exec(`INSERT INTO run_items (run_id, path, action, size, note, done, error)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			runID, it.Path, string(it.Action), it.Size, it.Note, done, logredact.Redact(it.Error)); err != nil {
			return fmt.Errorf("cache: save run items: %w", err)
		}
	}
	return tx.Commit()
}

// ListRunItems returns one run's items in path order.
func (db *DB) ListRunItems(runID string) ([]domain.RunItem, error) {
	rows, err := db.SQL.Query(`SELECT run_id, path, action, size, note, done, error
		FROM run_items WHERE run_id = ? ORDER BY path`, runID)
	if err != nil {
		return nil, fmt.Errorf("cache: list run items: %w", err)
	}
	defer rows.Close()
	out := []domain.RunItem{}
	for rows.Next() {
		var it domain.RunItem
		var action string
		var done int
		if err := rows.Scan(&it.RunID, &it.Path, &action, &it.Size, &it.Note, &done, &it.Error); err != nil {
			return nil, fmt.Errorf("cache: list run items: %w", err)
		}
		it.Action = domain.RunItemAction(action)
		it.Done = done != 0
		out = append(out, it)
	}
	return out, rows.Err()
}

// DeleteRunsForJob removes a job's runs and their items (job delete).
func (db *DB) DeleteRunsForJob(jobID string) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM run_items WHERE run_id IN (SELECT id FROM runs WHERE job_id = ?)`, jobID); err != nil {
		return fmt.Errorf("cache: delete runs: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM run_details WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete runs: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM sync_snapshots WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete runs: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM sync_snapshot_done WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete runs: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM sync_incremental_baselines WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete runs: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM runs WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("cache: delete runs: %w", err)
	}
	return tx.Commit()
}

// RunStamps derives the list/detail run stamps from the run
// records themselves (v0.72.61): the most recent ENDED run and
// the most recent completed run. Run records are the truth —
// the job row's last_run columns are only a cache of them, and
// on the desktop that cache went stale for Agent jobs (the run
// happened on the Agent, nobody updated the desktop row, and
// the list said 还没跑过 after two successful runs).
func (db *DB) RunStamps(jobID string) (lastRunAt *time.Time, lastRunOK bool, lastSuccessAt *time.Time, err error) {
	var ended, status sql.NullString
	err = db.SQL.QueryRow(`SELECT ended_at, status FROM runs
		WHERE job_id = ? AND ended_at IS NOT NULL
		ORDER BY ended_at DESC LIMIT 1`, jobID).Scan(&ended, &status)
	if err != nil && err != sql.ErrNoRows {
		return nil, false, nil, fmt.Errorf("cache: run stamps: %w", err)
	}
	if ended.Valid {
		if t, perr := time.Parse(time.RFC3339, ended.String); perr == nil {
			lastRunAt = &t
			lastRunOK = domain.RunStatus(status.String) == domain.RunCompleted
		}
	}
	var success sql.NullString
	err = db.SQL.QueryRow(`SELECT MAX(ended_at) FROM runs
		WHERE job_id = ? AND status = ? AND ended_at IS NOT NULL`,
		jobID, string(domain.RunCompleted)).Scan(&success)
	if err != nil {
		return nil, false, nil, fmt.Errorf("cache: run stamps: %w", err)
	}
	if success.Valid {
		if t, perr := time.Parse(time.RFC3339, success.String); perr == nil {
			lastSuccessAt = &t
		}
	}
	return lastRunAt, lastRunOK, lastSuccessAt, nil
}

// SyncJobRunStamps corrects a job row's run stamps from the
// executor's run records (v0.72.61): column-only conditional
// UPDATE, never resurrects a deleted job, never touches
// name/enabled/config. A nil stamp leaves the column as is.
func (db *DB) SyncJobRunStamps(id string, lastRunAt *time.Time, lastRunOK bool, lastSuccessAt *time.Time) error {
	var last, success *string
	if lastRunAt != nil {
		v := lastRunAt.UTC().Format(time.RFC3339)
		last = &v
	}
	if lastSuccessAt != nil {
		v := lastSuccessAt.UTC().Format(time.RFC3339)
		success = &v
	}
	if last == nil && success == nil {
		return nil
	}
	_, err := db.SQL.Exec(`UPDATE sync_jobs SET
			last_run_at=COALESCE(?, last_run_at),
			last_run_ok=CASE WHEN ? IS NULL THEN last_run_ok ELSE ? END,
			last_success_at=COALESCE(?, last_success_at)
		WHERE id = ?`,
		last, last, boolToInt(lastRunOK), success, id)
	if err != nil {
		return fmt.Errorf("cache: sync job run stamps: %w", err)
	}
	return nil
}
