// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestLocalDayWeekStart: 2026-12-04 is a Friday — the local day
// starts that midnight, the week starts the previous Monday
// (2026-11-30), not Sunday.
func TestLocalDayWeekStart(t *testing.T) {
	friday := time.Date(2026, 12, 4, 15, 30, 0, 0, time.Local)
	day := LocalDayStart(friday)
	if day != time.Date(2026, 12, 4, 0, 0, 0, 0, time.Local) {
		t.Fatalf("LocalDayStart = %v, want 2026-12-04 00:00 local", day)
	}
	week := LocalWeekStart(friday)
	if week != time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local) {
		t.Fatalf("LocalWeekStart = %v, want Monday 2026-11-30 00:00 local", week)
	}
	// A Monday itself starts its own week; a Sunday belongs to
	// the week that started the previous Monday.
	monday := time.Date(2026, 11, 30, 9, 0, 0, 0, time.Local)
	if got := LocalWeekStart(monday); got != time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local) {
		t.Fatalf("LocalWeekStart(Monday) = %v, want itself", got)
	}
	sunday := time.Date(2026, 12, 6, 9, 0, 0, 0, time.Local)
	if got := LocalWeekStart(sunday); got != time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local) {
		t.Fatalf("LocalWeekStart(Sunday) = %v, want Monday 2026-11-30", got)
	}
}

// TestRecordAndLoadTransferStats: bytes land in the local-day
// bucket of their completion time; today sums only today, the
// week sums Monday–today, and last week's buckets are excluded.
// A second record in the same bucket accumulates; zero/negative
// records are ignored.
func TestRecordAndLoadTransferStats(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	// "Now" is Friday 2026-12-04 15:00 local; the week started
	// Monday 2026-11-30.
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.Local)
	at := func(y, m, d, h int) time.Time { return time.Date(y, time.Month(m), d, h, 0, 0, 0, time.Local) }
	record := func(kind domain.TransferKind, n int64, when time.Time) {
		t.Helper()
		if err := db.RecordTransferBytes(kind, n, when); err != nil {
			t.Fatalf("RecordTransferBytes(%s, %d, %v): %v", kind, n, when, err)
		}
	}
	// Today (Friday): one of each kind, plus a second upload in
	// the same bucket to prove accumulation.
	record(domain.TransferUpload, 100, at(2026, 12, 4, 10))
	record(domain.TransferUpload, 50, at(2026, 12, 4, 14))
	record(domain.TransferDownload, 200, at(2026, 12, 4, 11))
	record(domain.TransferCopy, 300, at(2026, 12, 4, 12))
	// Earlier this week (Monday): upload + download.
	record(domain.TransferUpload, 1000, at(2026, 11, 30, 9))
	record(domain.TransferDownload, 2000, at(2026, 11, 30, 9))
	// Last week (Sunday 11-29 and Wednesday 11-25): must not
	// appear in either total.
	record(domain.TransferUpload, 9999, at(2026, 11, 29, 9))
	record(domain.TransferDownload, 8888, at(2026, 11, 25, 9))
	// Zero / negative: no-ops, must not create rows or fail.
	record(domain.TransferUpload, 0, at(2026, 12, 4, 13))
	record(domain.TransferUpload, -5, at(2026, 12, 4, 13))

	stats, err := db.LoadTransferStats(now)
	if err != nil {
		t.Fatalf("LoadTransferStats: %v", err)
	}
	if stats.DayStart != time.Date(2026, 12, 4, 0, 0, 0, 0, time.Local) {
		t.Fatalf("DayStart = %v, want 2026-12-04 00:00", stats.DayStart)
	}
	if stats.WeekStart != time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local) {
		t.Fatalf("WeekStart = %v, want Monday 2026-11-30 00:00", stats.WeekStart)
	}
	want := domain.TransferStats{
		TodayUpload: 150, TodayDownload: 200, TodayCopy: 300,
		WeekUpload: 1150, WeekDownload: 2200, WeekCopy: 300,
	}
	got := domain.TransferStats{
		TodayUpload: stats.TodayUpload, TodayDownload: stats.TodayDownload, TodayCopy: stats.TodayCopy,
		WeekUpload: stats.WeekUpload, WeekDownload: stats.WeekDownload, WeekCopy: stats.WeekCopy,
	}
	if got != want {
		t.Fatalf("stats = %+v, want %+v", got, want)
	}
}

// TestLoadTransferStatsEmpty: a fresh database reads as all zeros
// with today's boundaries — the dock shows "0 B", never an error.
func TestLoadTransferStatsEmpty(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.Local)
	stats, err := db.LoadTransferStats(now)
	if err != nil {
		t.Fatalf("LoadTransferStats: %v", err)
	}
	if stats.TodayUpload != 0 || stats.TodayDownload != 0 || stats.TodayCopy != 0 ||
		stats.WeekUpload != 0 || stats.WeekDownload != 0 || stats.WeekCopy != 0 {
		t.Fatalf("empty stats = %+v, want all zeros", stats)
	}
}
