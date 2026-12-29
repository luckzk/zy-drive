// SPDX-License-Identifier: MPL-2.0
package cache

// fp_prefetch.go — persisted background directory-prefetch
// progress (migration v85, 2026-12-29). The queue and the
// round state live in the DB, not in the prefetcher's
// memory: quitting the app, a helper restart or a battery
// pause resumes exactly where the round stopped instead of
// re-walking folders already fetched, and the Settings page
// (a different process from the resident helper) can show
// round progress and the pause reason honestly.

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// FPPrefetchState is one domain's round bookkeeping.
// Round is the current/last acquisition round (1-based);
// Active means that round has not finished yet. DoneDirs
// counts folders fetched in the active (or last) round.
// PauseReason is "" while running, else battery /
// rate_limit / backoff; PauseUntil bounds the timed ones.
type FPPrefetchState struct {
	DomainID       string
	Round          int
	Active         bool
	DoneDirs       int
	RoundStartedAt time.Time
	// LastCompletedAt is the last FULL round's completion
	// (baseline acquisition / calibration / scan sweep) —
	// what Settings shows as 上次获取完成. A small
	// change-driven round completing does not move it, and
	// neither does a helper restart (audit item 4).
	LastCompletedAt time.Time
	// LastCalibratedAt is the weekly-calibration clock,
	// stamped only when a full round completes. It is
	// deliberately separate from round completion: small
	// rounds used to reset it, so calibration never fired.
	LastCalibratedAt time.Time
	// FullRound marks the active round as a full sweep
	// (baseline / calibration / scan) whose completion may
	// stamp the two clocks above.
	FullRound bool
	// FailedDirs counts folders parked this round after
	// bounded retries (audit item 6); retained after the
	// round completes so Settings can report it honestly.
	FailedDirs  int
	PauseReason string
	PauseUntil  time.Time
	// Mode is how the cache is maintained between rounds:
	// "push" (longpoll, Dropbox), "incremental" (delta
	// cursor query, OneDrive/Google Drive) or "scan" (no
	// change channel — timed whole-tree rounds).
	Mode string
	// Calibrating marks an active round as a full
	// calibration (cursor lost / weekly check) rather than
	// the first baseline acquisition.
	Calibrating bool
	UpdatedAt   time.Time
}

// FPPrefetchJob is one queued folder fetch. Kind is
// "frontier" (never cached — acquiring the tree) or
// "refresh" (cached but stale/TTL-expired). Frontier always
// outranks refresh: finishing a first pass matters more
// than re-checking folders already known.
type FPPrefetchJob struct {
	DomainID string
	ParentID string
	Prio     int
	Depth    int
	Kind     string
	Seq      int64
	// FailCount / FailedAt track folder-specific failures
	// (no permission, huge folder timing out). At
	// PrefetchParkFailures the job is parked: kept in the
	// table, out of the queue, retried after a cooldown —
	// one poison folder must not starve the whole drive.
	FailCount int
	FailedAt  time.Time
}

// PrefetchParkFailures is the folder-specific failure
// count at which a prefetch job parks (see FPPrefetchJob).
const PrefetchParkFailures = 3

func scanFPPrefetchState(row interface{ Scan(...any) error }) (*FPPrefetchState, error) {
	var st FPPrefetchState
	var active, calibrating, fullRound int
	var started, completed, calibrated, until, updated string
	err := row.Scan(&st.DomainID, &st.Round, &active, &st.DoneDirs,
		&started, &completed, &st.PauseReason, &until, &st.Mode, &calibrating, &updated,
		&calibrated, &fullRound, &st.FailedDirs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st.Active = active != 0
	st.Calibrating = calibrating != 0
	st.FullRound = fullRound != 0
	st.RoundStartedAt = parseFPTime(started)
	st.LastCompletedAt = parseFPTime(completed)
	st.LastCalibratedAt = parseFPTime(calibrated)
	st.PauseUntil = parseFPTime(until)
	st.UpdatedAt = parseFPTime(updated)
	return &st, nil
}

const fpPrefetchStateCols = `domain_id, round, active, done_dirs,
	round_started_at, last_completed_at, pause_reason, pause_until, mode, calibrating, updated_at,
	last_calibrated_at, full_round, failed_dirs`

func (db *DB) FPPrefetchStateGet(domainID string) (*FPPrefetchState, error) {
	return scanFPPrefetchState(db.SQL.QueryRow(
		`SELECT `+fpPrefetchStateCols+` FROM fp_prefetch_state WHERE domain_id = ?`,
		domainID))
}

// FPPrefetchEnsureRound returns the state, starting a new
// round when none is active. A round is one whole-tree
// acquisition pass: it ends only when the queue drains and
// no known folder is uncached (FPPrefetchCompleteRound);
// the next stale/TTL sweep after that is the next round.
func (db *DB) FPPrefetchEnsureRound(domainID string) (*FPPrefetchState, error) {
	st, err := db.FPPrefetchStateGet(domainID)
	if err != nil {
		return nil, err
	}
	if st != nil && st.Active {
		return st, nil
	}
	now := fpNow()
	round, lastCompleted, lastCalibrated := 1, "", ""
	mode := ""
	if st != nil {
		round = st.Round + 1
		mode = st.Mode
		if !st.LastCompletedAt.IsZero() {
			lastCompleted = st.LastCompletedAt.UTC().Format(time.RFC3339Nano)
		}
		if !st.LastCalibratedAt.IsZero() {
			lastCalibrated = st.LastCalibratedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	if _, err := db.SQL.Exec(`INSERT INTO fp_prefetch_state (`+fpPrefetchStateCols+`)
		VALUES (?, ?, 1, 0, ?, ?, '', '', ?, 0, ?, ?, 0, 0)
		ON CONFLICT(domain_id) DO UPDATE SET
			round=excluded.round, active=1, done_dirs=0,
			round_started_at=excluded.round_started_at,
			pause_reason='', pause_until='', calibrating=0,
			full_round=0, failed_dirs=0,
			updated_at=excluded.updated_at`,
		domainID, round, now, lastCompleted, mode, now, lastCalibrated); err != nil {
		return nil, fmt.Errorf("cache: start fp prefetch round: %w", err)
	}
	return db.FPPrefetchStateGet(domainID)
}

// FPPrefetchJobDone records one fetched folder in the
// active round (persisted immediately, so a restart never
// re-counts or re-fetches it as round progress).
func (db *DB) FPPrefetchJobDone(domainID string) error {
	// No EnsureRound here: recording progress must never
	// invent a round (a helper restart doing bookkeeping
	// used to open a fake round that then "completed" and
	// stamped the completion/calibration clocks).
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET done_dirs = done_dirs + 1, updated_at = ?
		WHERE domain_id = ? AND active = 1`, fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch job done: %w", err)
	}
	return nil
}

// FPPrefetchJobFailed records one folder parked after
// bounded retries in the active round.
func (db *DB) FPPrefetchJobFailed(domainID string) error {
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET failed_dirs = failed_dirs + 1, updated_at = ?
		WHERE domain_id = ? AND active = 1`, fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch job failed: %w", err)
	}
	return nil
}

// FPPrefetchCompleteRound closes the active round. The
// caller has verified the queue is empty and no known
// folder is uncached (parked failures excluded, counted in
// failed_dirs). Only a full round that actually did work
// stamps last_completed_at / last_calibrated_at: a small
// change-driven round, or a round with zero folders done
// (the old restart-invented fake round), must not move
// the completion display or the weekly calibration clock.
func (db *DB) FPPrefetchCompleteRound(domainID string) error {
	st, err := db.FPPrefetchStateGet(domainID)
	if err != nil {
		return err
	}
	if st == nil || !st.Active {
		return nil
	}
	now := fpNow()
	stamp := ""
	if st.FullRound && st.DoneDirs+st.FailedDirs > 0 {
		stamp = now
	}
	_, err = db.SQL.Exec(`UPDATE fp_prefetch_state
		SET active = 0,
			last_completed_at = CASE WHEN ? <> '' THEN ? ELSE last_completed_at END,
			last_calibrated_at = CASE WHEN ? <> '' THEN ? ELSE last_calibrated_at END,
			pause_reason = '', pause_until = '', calibrating = 0,
			full_round = 0, updated_at = ?
		WHERE domain_id = ? AND active = 1`,
		stamp, stamp, stamp, stamp, now, domainID)
	if err != nil {
		return fmt.Errorf("cache: complete fp prefetch round: %w", err)
	}
	return nil
}

// ensureFPPrefetchStateRow creates the state row if absent
// WITHOUT activating a round — bookkeeping writes (mode,
// pause) after a helper restart must not invent work.
func (db *DB) ensureFPPrefetchStateRow(domainID string) error {
	_, err := db.SQL.Exec(`INSERT INTO fp_prefetch_state (`+fpPrefetchStateCols+`)
		VALUES (?, 0, 0, 0, '', '', '', '', '', 0, ?, '', 0, 0)
		ON CONFLICT(domain_id) DO NOTHING`, domainID, fpNow())
	if err != nil {
		return fmt.Errorf("cache: ensure fp prefetch state: %w", err)
	}
	return nil
}

// FPPrefetchSetPause makes a pause visible across
// processes (Settings reads this row; the helper writes
// it). Reason "" clears. Battery has no until; backoff and
// rate_limit carry their resume time.
func (db *DB) FPPrefetchSetPause(domainID, reason string, until time.Time) error {
	if err := db.ensureFPPrefetchStateRow(domainID); err != nil {
		return err
	}
	untilStr := ""
	if !until.IsZero() {
		untilStr = until.UTC().Format(time.RFC3339Nano)
	}
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET pause_reason = ?, pause_until = ?, updated_at = ?
		WHERE domain_id = ?`, reason, untilStr, fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch pause: %w", err)
	}
	return nil
}

// FPPrefetchJobPut persists a queued folder. Re-queueing
// keeps the better priority/kind and the shallower depth,
// mirroring the in-memory upgrade rule.
func (db *DB) FPPrefetchJobPut(j *FPPrefetchJob) error {
	j.ParentID = NormalizeFPParentID(j.DomainID, j.ParentID)
	_, err := db.SQL.Exec(`INSERT INTO fp_prefetch_jobs
		(domain_id, parent_id, prio, depth, kind, seq, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(domain_id, parent_id) DO UPDATE SET
			seq = MAX(seq, excluded.seq),
			prio = MIN(prio, excluded.prio),
			depth = CASE
				WHEN excluded.depth >= 0 AND (depth < 0 OR excluded.depth < depth)
				THEN excluded.depth ELSE depth END,
			kind = CASE WHEN excluded.kind = 'frontier' THEN 'frontier' ELSE kind END`,
		j.DomainID, j.ParentID, j.Prio, j.Depth, j.Kind, j.Seq, fpNow())
	if err != nil {
		return fmt.Errorf("cache: put fp prefetch job: %w", err)
	}
	return nil
}

func (db *DB) FPPrefetchJobDelete(domainID, parentID string) error {
	_, err := db.SQL.Exec(`DELETE FROM fp_prefetch_jobs
		WHERE domain_id = ? AND parent_id = ?`,
		domainID, NormalizeFPParentID(domainID, parentID))
	if err != nil {
		return fmt.Errorf("cache: delete fp prefetch job: %w", err)
	}
	return nil
}

// FPPrefetchJobsList returns the persisted queue — the
// resume source after a restart. Jobs whose folder was
// fetched before the restart are filtered by the caller
// against fp_dir_cache freshness.
func (db *DB) FPPrefetchJobsList() ([]*FPPrefetchJob, error) {
	rows, err := db.SQL.Query(`SELECT domain_id, parent_id, prio, depth, kind, seq,
		fail_count, failed_at FROM fp_prefetch_jobs ORDER BY seq`)
	if err != nil {
		return nil, fmt.Errorf("cache: list fp prefetch jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*FPPrefetchJob
	for rows.Next() {
		var j FPPrefetchJob
		var failedAt string
		if err := rows.Scan(&j.DomainID, &j.ParentID, &j.Prio, &j.Depth, &j.Kind, &j.Seq,
			&j.FailCount, &failedAt); err != nil {
			return nil, err
		}
		j.FailedAt = parseFPTime(failedAt)
		out = append(out, &j)
	}
	return out, rows.Err()
}

func (db *DB) FPPrefetchJobsCount(domainID string) (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM fp_prefetch_jobs WHERE domain_id = ?`,
		domainID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("cache: count fp prefetch jobs: %w", err)
	}
	return n, nil
}

// FPDirCachePendingSplit separates the two kinds of owed
// work the old single pending number conflated (2026-12-29
// user report: a big drive showed 未获取完 forever because
// TTL-expired-but-cached folders counted as not acquired):
//   - Uncached: root / known folders with NO cached listing
//     — this round has not acquired them yet. 全部目录已缓存
//     and round completion look at this number only.
//   - Refresh: cached listings that are stale or older than
//     staleBefore — known folders owed a re-check.
type FPDirCachePendingSplit struct {
	Uncached int
	Refresh  int
}

func (db *DB) FPDirCachePendingSplit(domainID string, staleBefore time.Time) (FPDirCachePendingSplit, error) {
	cutoff := staleBefore.UTC().Format(time.RFC3339Nano)
	var out FPDirCachePendingSplit
	// Parked poison folders (fail_count at the park
	// threshold) are excluded from both counts: they are
	// reported as failed, and counting them as pending
	// would block round completion forever (audit item 6).
	err := db.SQL.QueryRow(`
		SELECT
		  (SELECT COUNT(*) FROM (SELECT 1) WHERE NOT EXISTS (
		     SELECT 1 FROM fp_dir_cache
		     WHERE domain_id = ? AND parent_id = '')
		   AND NOT EXISTS (
		     SELECT 1 FROM fp_prefetch_jobs
		     WHERE domain_id = ? AND parent_id = '' AND fail_count >= ?))
		+ (SELECT COUNT(*) FROM fp_items i
		   WHERE i.domain_id = ? AND i.is_dir = 1 AND i.deleted = 0
		     AND NOT EXISTS (
		       SELECT 1 FROM fp_dir_cache c
		       WHERE c.domain_id = i.domain_id AND c.parent_id = i.item_id)
		     AND NOT EXISTS (
		       SELECT 1 FROM fp_prefetch_jobs j
		       WHERE j.domain_id = i.domain_id AND j.parent_id = i.item_id
		         AND j.fail_count >= ?)),
		  (SELECT COUNT(*) FROM fp_dir_cache c
		   WHERE c.domain_id = ? AND (c.stale = 1 OR c.cached_at < ?)
		     AND NOT EXISTS (
		       SELECT 1 FROM fp_prefetch_jobs j
		       WHERE j.domain_id = c.domain_id AND j.parent_id = c.parent_id
		         AND j.fail_count >= ?))`,
		domainID, domainID, PrefetchParkFailures,
		domainID, PrefetchParkFailures,
		domainID, cutoff, PrefetchParkFailures).Scan(&out.Uncached, &out.Refresh)
	if err != nil {
		return out, fmt.Errorf("cache: fp dir cache pending split: %w", err)
	}
	return out, nil
}

// FPPrefetchSetMode records the maintenance mode (push /
// incremental / scan) so Settings can name it without
// probing the provider from another process.
func (db *DB) FPPrefetchSetMode(domainID, mode string) error {
	// Bookkeeping only — never opens a round (the seeder
	// writes the mode before deciding whether any work
	// exists; ensuring here invented a fake round on every
	// helper restart).
	if err := db.ensureFPPrefetchStateRow(domainID); err != nil {
		return err
	}
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET mode = ?, updated_at = ? WHERE domain_id = ?`,
		mode, fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch mode: %w", err)
	}
	return nil
}

// FPPrefetchMarkCalibrating flags the active round as a
// full calibration (delta cursor lost, or the weekly
// check) so Settings says 已回退校准 instead of implying
// the change channel is carrying the cache. The caller
// ensures the round first (real work is being queued);
// marking alone never opens one.
func (db *DB) FPPrefetchMarkCalibrating(domainID string) error {
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET calibrating = 1, full_round = 1, updated_at = ?
		WHERE domain_id = ? AND active = 1`,
		fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch calibrating: %w", err)
	}
	return nil
}

// FPPrefetchMarkFullRound flags the active round as a full
// sweep (baseline acquisition or scan-mode timed sweep)
// whose completion stamps the completion/calibration
// clocks. Caller ensures the round first.
func (db *DB) FPPrefetchMarkFullRound(domainID string) error {
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET full_round = 1, updated_at = ?
		WHERE domain_id = ? AND active = 1`,
		fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch full round: %w", err)
	}
	return nil
}

// FPPrefetchJobFail increments a job's folder-specific
// failure count and stamps failed_at, returning the new
// count. The job row must exist (enqueue persisted it).
func (db *DB) FPPrefetchJobFail(domainID, parentID string) (int, error) {
	parentID = NormalizeFPParentID(domainID, parentID)
	if _, err := db.SQL.Exec(`UPDATE fp_prefetch_jobs
		SET fail_count = fail_count + 1, failed_at = ?
		WHERE domain_id = ? AND parent_id = ?`,
		fpNow(), domainID, parentID); err != nil {
		return 0, fmt.Errorf("cache: fp prefetch job fail: %w", err)
	}
	var n int
	err := db.SQL.QueryRow(`SELECT fail_count FROM fp_prefetch_jobs
		WHERE domain_id = ? AND parent_id = ?`, domainID, parentID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cache: fp prefetch job fail count: %w", err)
	}
	return n, nil
}

// FPPrefetchJobResetFailures clears a parked job's failure
// count so it can be retried after its cooldown.
func (db *DB) FPPrefetchJobResetFailures(domainID, parentID string) error {
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_jobs
		SET fail_count = 0, failed_at = ''
		WHERE domain_id = ? AND parent_id = ?`,
		domainID, NormalizeFPParentID(domainID, parentID))
	if err != nil {
		return fmt.Errorf("cache: fp prefetch job reset failures: %w", err)
	}
	return nil
}

// FPPrefetchParkedJobs returns the domain's parked poison
// folders (fail_count at the park threshold), keyed by
// parent_id, with their last failure time for cooldown
// checks.
func (db *DB) FPPrefetchParkedJobs(domainID string) (map[string]*FPPrefetchJob, error) {
	rows, err := db.SQL.Query(`SELECT domain_id, parent_id, prio, depth, kind, seq,
		fail_count, failed_at FROM fp_prefetch_jobs
		WHERE domain_id = ? AND fail_count >= ?`, domainID, PrefetchParkFailures)
	if err != nil {
		return nil, fmt.Errorf("cache: list parked fp prefetch jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]*FPPrefetchJob{}
	for rows.Next() {
		var j FPPrefetchJob
		var failedAt string
		if err := rows.Scan(&j.DomainID, &j.ParentID, &j.Prio, &j.Depth, &j.Kind, &j.Seq,
			&j.FailCount, &failedAt); err != nil {
			return nil, err
		}
		j.FailedAt = parseFPTime(failedAt)
		out[j.ParentID] = &j
	}
	return out, rows.Err()
}

// FPPrefetchParkedCount is how many folders are currently
// parked as failed for the domain (Settings reporting).
func (db *DB) FPPrefetchParkedCount(domainID string) (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM fp_prefetch_jobs
		WHERE domain_id = ? AND fail_count >= ?`,
		domainID, PrefetchParkFailures).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("cache: count parked fp prefetch jobs: %w", err)
	}
	return n, nil
}

// FeedStateInfo is the cursor health view for Settings:
// whether a delta cursor is established, when the channel
// last succeeded and its last error. The cursor itself is
// never exposed.
type FeedStateInfo struct {
	HasCursor bool
	LastOKAt  time.Time
	LastErr   string
}

func (db *DB) FeedStateInfo(mountID string) (FeedStateInfo, error) {
	var cursor, lastOK, lastErr string
	err := db.SQL.QueryRow(`SELECT cursor, last_ok_at, last_err
		FROM change_feed_state WHERE mount_id = ?`, mountID).
		Scan(&cursor, &lastOK, &lastErr)
	if errors.Is(err, sql.ErrNoRows) {
		return FeedStateInfo{}, nil
	}
	if err != nil {
		return FeedStateInfo{}, fmt.Errorf("cache: feed state info: %w", err)
	}
	return FeedStateInfo{HasCursor: cursor != "",
		LastOKAt: parseFPTime(lastOK), LastErr: lastErr}, nil
}
