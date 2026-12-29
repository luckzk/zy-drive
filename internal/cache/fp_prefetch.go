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
	DomainID        string
	Round           int
	Active          bool
	DoneDirs        int
	RoundStartedAt  time.Time
	LastCompletedAt time.Time
	PauseReason     string
	PauseUntil      time.Time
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
}

func scanFPPrefetchState(row interface{ Scan(...any) error }) (*FPPrefetchState, error) {
	var st FPPrefetchState
	var active, calibrating int
	var started, completed, until, updated string
	err := row.Scan(&st.DomainID, &st.Round, &active, &st.DoneDirs,
		&started, &completed, &st.PauseReason, &until, &st.Mode, &calibrating, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st.Active = active != 0
	st.Calibrating = calibrating != 0
	st.RoundStartedAt = parseFPTime(started)
	st.LastCompletedAt = parseFPTime(completed)
	st.PauseUntil = parseFPTime(until)
	st.UpdatedAt = parseFPTime(updated)
	return &st, nil
}

const fpPrefetchStateCols = `domain_id, round, active, done_dirs,
	round_started_at, last_completed_at, pause_reason, pause_until, mode, calibrating, updated_at`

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
	round, lastCompleted := 1, ""
	if st != nil {
		round = st.Round + 1
		if !st.LastCompletedAt.IsZero() {
			lastCompleted = st.LastCompletedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	mode := ""
	if st != nil {
		mode = st.Mode
	}
	if _, err := db.SQL.Exec(`INSERT INTO fp_prefetch_state (`+fpPrefetchStateCols+`)
		VALUES (?, ?, 1, 0, ?, ?, '', '', ?, 0, ?)
		ON CONFLICT(domain_id) DO UPDATE SET
			round=excluded.round, active=1, done_dirs=0,
			round_started_at=excluded.round_started_at,
			pause_reason='', pause_until='', calibrating=0,
			updated_at=excluded.updated_at`,
		domainID, round, now, lastCompleted, mode, now); err != nil {
		return nil, fmt.Errorf("cache: start fp prefetch round: %w", err)
	}
	return db.FPPrefetchStateGet(domainID)
}

// FPPrefetchJobDone records one fetched folder in the
// active round (persisted immediately, so a restart never
// re-counts or re-fetches it as round progress).
func (db *DB) FPPrefetchJobDone(domainID string) error {
	if _, err := db.FPPrefetchEnsureRound(domainID); err != nil {
		return err
	}
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET done_dirs = done_dirs + 1, updated_at = ?
		WHERE domain_id = ? AND active = 1`, fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch job done: %w", err)
	}
	return nil
}

// FPPrefetchCompleteRound closes the active round. The
// caller has verified the queue is empty and no known
// folder is uncached; last_completed_at is what Settings
// shows as 上次获取完成.
func (db *DB) FPPrefetchCompleteRound(domainID string) error {
	now := fpNow()
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET active = 0, last_completed_at = ?, pause_reason = '',
			pause_until = '', calibrating = 0, updated_at = ?
		WHERE domain_id = ? AND active = 1`, now, now, domainID)
	if err != nil {
		return fmt.Errorf("cache: complete fp prefetch round: %w", err)
	}
	return nil
}

// FPPrefetchSetPause makes a pause visible across
// processes (Settings reads this row; the helper writes
// it). Reason "" clears. Battery has no until; backoff and
// rate_limit carry their resume time.
func (db *DB) FPPrefetchSetPause(domainID, reason string, until time.Time) error {
	if _, err := db.FPPrefetchEnsureRound(domainID); err != nil {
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
	rows, err := db.SQL.Query(`SELECT domain_id, parent_id, prio, depth, kind, seq
		FROM fp_prefetch_jobs ORDER BY seq`)
	if err != nil {
		return nil, fmt.Errorf("cache: list fp prefetch jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*FPPrefetchJob
	for rows.Next() {
		var j FPPrefetchJob
		if err := rows.Scan(&j.DomainID, &j.ParentID, &j.Prio, &j.Depth, &j.Kind, &j.Seq); err != nil {
			return nil, err
		}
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
	err := db.SQL.QueryRow(`
		SELECT
		  (SELECT COUNT(*) FROM (SELECT 1) WHERE NOT EXISTS (
		     SELECT 1 FROM fp_dir_cache
		     WHERE domain_id = ? AND parent_id = ''))
		+ (SELECT COUNT(*) FROM fp_items i
		   WHERE i.domain_id = ? AND i.is_dir = 1 AND i.deleted = 0
		     AND NOT EXISTS (
		       SELECT 1 FROM fp_dir_cache c
		       WHERE c.domain_id = i.domain_id AND c.parent_id = i.item_id)),
		  (SELECT COUNT(*) FROM fp_dir_cache
		   WHERE domain_id = ? AND (stale = 1 OR cached_at < ?))`,
		domainID, domainID, domainID, cutoff).Scan(&out.Uncached, &out.Refresh)
	if err != nil {
		return out, fmt.Errorf("cache: fp dir cache pending split: %w", err)
	}
	return out, nil
}

// FPPrefetchSetMode records the maintenance mode (push /
// incremental / scan) so Settings can name it without
// probing the provider from another process.
func (db *DB) FPPrefetchSetMode(domainID, mode string) error {
	if _, err := db.FPPrefetchEnsureRound(domainID); err != nil {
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
// the change channel is carrying the cache.
func (db *DB) FPPrefetchMarkCalibrating(domainID string) error {
	if _, err := db.FPPrefetchEnsureRound(domainID); err != nil {
		return err
	}
	_, err := db.SQL.Exec(`UPDATE fp_prefetch_state
		SET calibrating = 1, updated_at = ? WHERE domain_id = ?`,
		fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: fp prefetch calibrating: %w", err)
	}
	return nil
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
