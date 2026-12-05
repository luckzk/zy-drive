// SPDX-License-Identifier: MPL-2.0
package app

import (
	"log"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// RecordTransferBytes records n completed bytes of kind into the
// daily-stats ledger (see cache.RecordTransferBytes and
// docs/transfer-stats.md). It never fails the caller: a missing
// database or a write error is only logged — stats must never
// break a transfer or a sync run.
func (a *App) RecordTransferBytes(kind domain.TransferKind, n int64) {
	if a == nil || a.DB == nil || n <= 0 {
		return
	}
	if err := a.DB.RecordTransferBytes(kind, n, time.Now()); err != nil {
		log.Printf("transfer stats: record %s %d bytes: %v", kind, n, err)
	}
}

// TransferStats returns the 本日 / 本周 completed-transfer totals
// for the transfer dock. A missing database or a read error reads
// as all zeros with today's boundaries — the dock shows "0 B",
// never an error box.
func (a *App) TransferStats() domain.TransferStats {
	now := time.Now()
	empty := domain.TransferStats{DayStart: cache.LocalDayStart(now), WeekStart: cache.LocalWeekStart(now)}
	if a == nil || a.DB == nil {
		return empty
	}
	stats, err := a.DB.LoadTransferStats(now)
	if err != nil {
		log.Printf("transfer stats: load: %v", err)
		return empty
	}
	return stats
}

// syncCopyKind classifies one sync copy for the stats ledger, by
// the job's sides: local → cloud is an upload, cloud → local is
// a download, cloud → cloud (and local → local) is a copy.
func (a *App) syncCopyKind(job *domain.SyncJob) domain.TransferKind {
	srcLocal := a.mountIsLocal(job.SrcMount)
	dstLocal := a.mountIsLocal(job.DstMount)
	switch {
	case srcLocal && !dstLocal:
		return domain.TransferUpload
	case dstLocal && !srcLocal:
		return domain.TransferDownload
	default:
		return domain.TransferCopy
	}
}
