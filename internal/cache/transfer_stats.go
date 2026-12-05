// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// Transfer daily stats (migration v59): completed-transfer bytes
// bucketed by LOCAL date + kind.
//
// Why a separate ledger instead of summing the transfers table:
// the transfers table never sees sync-runner copies — the runner
// streams through its own pipe and only marks queue items
// completed when one happens to exist (see transfer.RecordCompleted)
// — so a sum over transfers would silently omit all sync traffic.
// Every completion point (the transfer worker, the sync runner)
// records here instead, at the moment a file finishes, so the
// totals cover every byte the app delivered.
//
// Counting definition (also docs/transfer-stats.md):
//   - Only COMPLETED transfers count, at the file's full size,
//     attributed to the LOCAL day it completed on. A failed,
//     cancelled or interrupted attempt contributes nothing —
//     even bytes that crossed the wire before the failure.
//     A resumed upload that completes counts its full size once,
//     on the completion day (the earlier failed attempt counted
//     nothing, so nothing is double-counted).
//   - "本日" = the local calendar day, 00:00–24:00 in the
//     machine's local timezone. "本周" = the local week starting
//     Monday 00:00. Bucketing happens at write time in local
//     time, so a read never has to convert timezones — and a
//     timezone/DST change only affects buckets written after it.
//   - Upload / download / copy are separate buckets. The caller
//     classifies: queue transfers use their own kind; a sync copy
//     is upload (local → cloud), download (cloud → local) or
//     copy (cloud → cloud) by the job's sides.
//   - Stats are per-machine: the desktop counts what ran on the
//     desktop, an Agent counts what ran on that Agent (its own
//     database). There is no cross-machine merge.

// LocalDayStart returns local midnight at the start of t's
// calendar day.
func LocalDayStart(t time.Time) time.Time {
	l := t.In(time.Local)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.Local)
}

// LocalWeekStart returns local Monday 00:00 of t's week (China
// convention: the week starts Monday, not Sunday).
func LocalWeekStart(t time.Time) time.Time {
	day := LocalDayStart(t)
	// time.Weekday: Sunday=0 … Saturday=6. Days since Monday:
	// Monday=0 … Sunday=6.
	sinceMonday := (int(day.Weekday()) + 6) % 7
	return day.AddDate(0, 0, -sinceMonday)
}

// RecordTransferBytes adds n completed bytes to the bucket for
// kind on the local day containing at. n <= 0 is a no-op; a zero
// at means now. The write is an upsert-add, so concurrent
// completions cannot lose each other's bytes.
func (db *DB) RecordTransferBytes(kind domain.TransferKind, n int64, at time.Time) error {
	if n <= 0 {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	day := at.In(time.Local).Format("2006-01-02")
	_, err := db.SQL.Exec(`INSERT INTO transfer_daily_stats (day, kind, bytes)
		VALUES (?, ?, ?)
		ON CONFLICT(day, kind) DO UPDATE SET bytes = bytes + excluded.bytes`,
		day, string(kind), n)
	if err != nil {
		return fmt.Errorf("cache: record transfer bytes: %w", err)
	}
	return nil
}

// LoadTransferStats returns the 本日 / 本周 totals as of now
// (local day/week boundaries; see the package comment). Buckets
// older than the week start are not read. A missing table or an
// empty ledger reads as all zeros, never an error — the dock
// shows "0 B" instead of failing the panel.
func (db *DB) LoadTransferStats(now time.Time) (domain.TransferStats, error) {
	stats := domain.TransferStats{
		DayStart:  LocalDayStart(now),
		WeekStart: LocalWeekStart(now),
	}
	today := stats.DayStart.Format("2006-01-02")
	week := stats.WeekStart.Format("2006-01-02")
	rows, err := db.SQL.Query(`SELECT day, kind, bytes FROM transfer_daily_stats WHERE day >= ?`, week)
	if err != nil {
		return stats, fmt.Errorf("cache: load transfer stats: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day, kind string
		var n int64
		if err := rows.Scan(&day, &kind, &n); err != nil {
			return stats, fmt.Errorf("cache: load transfer stats: %w", err)
		}
		add := func(dst *int64) { *dst += n }
		switch domain.TransferKind(kind) {
		case domain.TransferUpload:
			add(&stats.WeekUpload)
			if day == today {
				add(&stats.TodayUpload)
			}
		case domain.TransferDownload:
			add(&stats.WeekDownload)
			if day == today {
				add(&stats.TodayDownload)
			}
		case domain.TransferCopy:
			add(&stats.WeekCopy)
			if day == today {
				add(&stats.TodayCopy)
			}
		}
	}
	return stats, rows.Err()
}
