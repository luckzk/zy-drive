// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// SaveSyncJob upserts one sync job. The sync_jobs table already exists
// (migrations); V0.1 shipped the table but no code ever wrote to it, so
// saved jobs could not survive a restart. This closes that gap: the
// sidebar "已保存的任务" list reads from here.
//
// v0.72.41: the upsert itself refuses to erase a real name or the
// last-run stamp with an empty/placeholder one. v0.72.40 guarded
// only the desktop SaveSyncJob path; the Agent's storeJob and
// bundle import write through here directly, so an old client
// pushing an unnamed job could still wipe the name on the Agent.
// Guarding at this layer covers every writer atomically.
func (db *DB) SaveSyncJob(j *domain.SyncJob) error {
	excludeJSON, err := json.Marshal(j.Exclude)
	if err != nil {
		return fmt.Errorf("cache: save sync job: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var lastRun, nextRun, lastSuccess *string
	if j.LastRunAt != nil {
		s := j.LastRunAt.UTC().Format(time.RFC3339)
		lastRun = &s
	}
	if j.LastSuccessAt != nil {
		s := j.LastSuccessAt.UTC().Format(time.RFC3339)
		lastSuccess = &s
	}
	if j.NextRunAt != nil {
		s := j.NextRunAt.UTC().Format(time.RFC3339)
		nextRun = &s
	}
	var deleteEnabled *int
	if j.DeleteEnabled != nil {
		v := 0
		if *j.DeleteEnabled {
			v = 1
		}
		deleteEnabled = &v
	}
	if _, err := db.SQL.Exec(`INSERT INTO sync_jobs
		(id, name, src_mount, src_ref, dst_mount, dst_ref, direction,
		 compare, exclude_json, schedule, run_on, agent_id, enabled,
		 last_run_at, last_run_ok, next_run_at, created_at, updated_at,
		 delete_enabled, continuous, last_success_at, no_spool,
		 upload_concurrency, download_concurrency)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=CASE WHEN (trim(excluded.name)='' OR excluded.name='未命名同步任务')
				AND trim(sync_jobs.name)<>'' AND sync_jobs.name<>'未命名同步任务'
				THEN sync_jobs.name ELSE excluded.name END,
			src_mount=excluded.src_mount,
			src_ref=excluded.src_ref, dst_mount=excluded.dst_mount,
			dst_ref=excluded.dst_ref, direction=excluded.direction,
			compare=excluded.compare, exclude_json=excluded.exclude_json,
			schedule=excluded.schedule, run_on=excluded.run_on,
			agent_id=excluded.agent_id, enabled=excluded.enabled,
			last_run_at=CASE WHEN excluded.last_run_at IS NULL
				THEN sync_jobs.last_run_at ELSE excluded.last_run_at END,
			last_run_ok=CASE WHEN excluded.last_run_at IS NULL
				THEN sync_jobs.last_run_ok ELSE excluded.last_run_ok END,
			last_success_at=CASE WHEN excluded.last_success_at IS NULL
				THEN sync_jobs.last_success_at ELSE excluded.last_success_at END,
			next_run_at=excluded.next_run_at, updated_at=excluded.updated_at,
			delete_enabled=excluded.delete_enabled, continuous=excluded.continuous,
			no_spool=excluded.no_spool,
			upload_concurrency=excluded.upload_concurrency,
			download_concurrency=excluded.download_concurrency`,
		j.ID, j.Name, j.SrcMount, j.SrcRef, j.DstMount, j.DstRef,
		string(j.Direction), string(j.Compare), string(excludeJSON),
		j.Schedule, string(j.RunOn), j.AgentID, boolToInt(j.Enabled),
		lastRun, boolToInt(j.LastRunOK), nextRun, now, now, deleteEnabled, boolToInt(j.Continuous), lastSuccess, boolToInt(j.NoSpool),
		j.UploadConcurrency, j.DownloadConcurrency); err != nil {
		return fmt.Errorf("cache: save sync job: %w", err)
	}
	return nil
}

// UpdateSyncJobIfExists updates one sync job, but only when its
// row still exists (B5): a plain UPDATE, never an upsert. It
// reports whether a row was actually updated. The runner's
// markJobRun uses this instead of SaveSyncJob, so a job deleted
// mid-run can never be resurrected by a write-back landing after
// the DELETE — the check and the write are one statement, with no
// TOCTOU window between them.
func (db *DB) UpdateSyncJobIfExists(j *domain.SyncJob) (bool, error) {
	excludeJSON, err := json.Marshal(j.Exclude)
	if err != nil {
		return false, fmt.Errorf("cache: save sync job: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var lastRun, nextRun, lastSuccess *string
	if j.LastRunAt != nil {
		s := j.LastRunAt.UTC().Format(time.RFC3339)
		lastRun = &s
	}
	if j.LastSuccessAt != nil {
		s := j.LastSuccessAt.UTC().Format(time.RFC3339)
		lastSuccess = &s
	}
	if j.NextRunAt != nil {
		s := j.NextRunAt.UTC().Format(time.RFC3339)
		nextRun = &s
	}
	var deleteEnabled *int
	if j.DeleteEnabled != nil {
		v := 0
		if *j.DeleteEnabled {
			v = 1
		}
		deleteEnabled = &v
	}
	res, err := db.SQL.Exec(`UPDATE sync_jobs SET
			name=?, src_mount=?, src_ref=?, dst_mount=?, dst_ref=?,
			direction=?, compare=?, exclude_json=?, schedule=?,
			run_on=?, agent_id=?, enabled=?, last_run_at=?,
			last_run_ok=?, next_run_at=?, updated_at=?,
			delete_enabled=?, continuous=?, no_spool=?, last_success_at=COALESCE(?, last_success_at),
			upload_concurrency=?, download_concurrency=?
		WHERE id = ?`,
		j.Name, j.SrcMount, j.SrcRef, j.DstMount, j.DstRef,
		string(j.Direction), string(j.Compare), string(excludeJSON),
		j.Schedule, string(j.RunOn), j.AgentID, boolToInt(j.Enabled),
		lastRun, boolToInt(j.LastRunOK), nextRun, now, deleteEnabled, boolToInt(j.Continuous), boolToInt(j.NoSpool), lastSuccess,
		j.UploadConcurrency, j.DownloadConcurrency, j.ID)
	if err != nil {
		return false, fmt.Errorf("cache: save sync job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cache: save sync job: %w", err)
	}
	return n > 0, nil
}

// MarkSyncJobRun stamps only the run-outcome columns
// (last_run_at / last_run_ok / next_run_at) on an existing row
// (v0.72.48). The runner holds a job snapshot from run start;
// writing that whole snapshot back at run end (the old
// UpdateSyncJobIfExists path) silently reverted anything changed
// mid-run — a rename pushed from the desktop went back to the
// old name, and a pause (enabled=false) flipped back to enabled,
// so the task un-paused itself. A plain conditional UPDATE, so a
// job deleted mid-run is still never resurrected (B5).
func (db *DB) MarkSyncJobRun(id string, ok bool, nextRun *time.Time) (bool, error) {
	now := time.Now().UTC()
	var next *string
	if nextRun != nil {
		v := nextRun.UTC().Format(time.RFC3339)
		next = &v
	}
	var success *string
	if ok {
		v := now.Format(time.RFC3339)
		success = &v
	}
	res, err := db.SQL.Exec(`UPDATE sync_jobs SET
			last_run_at=?, last_run_ok=?, next_run_at=?, updated_at=?,
			last_success_at=COALESCE(?, last_success_at)
		WHERE id = ?`,
		now.Format(time.RFC3339), boolToInt(ok), next, success,
		now.Format(time.RFC3339), id)
	if err != nil {
		return false, fmt.Errorf("cache: mark sync job run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cache: mark sync job run: %w", err)
	}
	return n > 0, nil
}

// SetSyncJobNextRun updates only next_run_at on an existing row
// (v0.72.48), for the same reason as MarkSyncJobRun: a whole-row
// write-back can revert a rename or pause that landed after the
// row was read.
func (db *DB) SetSyncJobNextRun(id string, nextRun *time.Time) (bool, error) {
	var next *string
	if nextRun != nil {
		v := nextRun.UTC().Format(time.RFC3339)
		next = &v
	}
	res, err := db.SQL.Exec(`UPDATE sync_jobs SET
			next_run_at=?, updated_at=?
		WHERE id = ?`,
		next, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return false, fmt.Errorf("cache: set sync job next run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cache: set sync job next run: %w", err)
	}
	return n > 0, nil
}

// ListSyncJobs returns saved jobs newest first (v0.72.69: the
// task list reads top-down, latest job on top). created_at is
// second-precision, so rowid breaks same-second ties by
// insertion order.
func (db *DB) ListSyncJobs() ([]*domain.SyncJob, error) {
	rows, err := db.SQL.Query(`SELECT id, name, src_mount, src_ref,
		dst_mount, dst_ref, direction, compare, exclude_json, schedule,
		run_on, agent_id, enabled, last_run_at, last_run_ok, next_run_at,
		created_at, updated_at, delete_enabled, continuous, last_success_at, no_spool,
		upload_concurrency, download_concurrency FROM sync_jobs ORDER BY created_at DESC, rowid DESC`)
	if err != nil {
		return nil, fmt.Errorf("cache: list sync jobs: %w", err)
	}
	defer rows.Close()
	var out []*domain.SyncJob
	for rows.Next() {
		var j domain.SyncJob
		var direction, compare, runOn, excludeJSON string
		var enabled, lastRunOK, continuous, noSpool int
		var deleteEnabled *int
		var lastRun, nextRun, created, updated, lastSuccess *string
		if err := rows.Scan(&j.ID, &j.Name, &j.SrcMount, &j.SrcRef,
			&j.DstMount, &j.DstRef, &direction, &compare, &excludeJSON,
			&j.Schedule, &runOn, &j.AgentID, &enabled, &lastRun,
			&lastRunOK, &nextRun, &created, &updated, &deleteEnabled, &continuous, &lastSuccess, &noSpool,
			&j.UploadConcurrency, &j.DownloadConcurrency); err != nil {
			return nil, err
		}
		if deleteEnabled != nil {
			j.DeleteEnabled = domain.BoolPtr(*deleteEnabled != 0)
		}
		j.Direction = domain.SyncDirection(direction)
		j.Compare = domain.CompareMode(compare)
		j.RunOn = domain.RunOn(runOn)
		j.Enabled = enabled != 0
		j.Continuous = continuous != 0
		j.NoSpool = noSpool != 0
		j.LastRunOK = lastRunOK != 0
		if err := json.Unmarshal([]byte(excludeJSON), &j.Exclude); err != nil {
			return nil, fmt.Errorf("cache: list sync jobs: bad exclude_json: %w", err)
		}
		if lastRun != nil {
			t, _ := time.Parse(time.RFC3339, *lastRun)
			j.LastRunAt = &t
		}
		if lastSuccess != nil {
			t, _ := time.Parse(time.RFC3339, *lastSuccess)
			j.LastSuccessAt = &t
		}
		if nextRun != nil {
			t, _ := time.Parse(time.RFC3339, *nextRun)
			j.NextRunAt = &t
		}
		if created != nil {
			j.CreatedAt, _ = time.Parse(time.RFC3339, *created)
		}
		if updated != nil {
			j.UpdatedAt, _ = time.Parse(time.RFC3339, *updated)
		}
		out = append(out, &j)
	}
	return out, rows.Err()
}

// DeleteSyncJob removes one saved job. Runs and baselines keep their
// job_id so history is not rewritten.
func (db *DB) DeleteSyncJob(id string) error {
	_, err := db.SQL.Exec(`DELETE FROM sync_jobs WHERE id = ?`, id)
	return err
}
