// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// cleanup.go — manual cleanup of abandoned multipart uploads
// (v0.68.0, P1-5). The periodic entry is the sync runner: every
// sync run sweeps the destination once (see
// sync.sweepIncompleteUploads). This is the on-demand entry for
// the mount, so the user can clean a bucket without waiting for
// the next scheduled run.

// CleanupIncompleteUploads aborts a mount's abandoned multipart
// uploads older than olderThanDays (<= 0 means the driver's
// default age, 7 days on S3). The result counts what was found,
// aborted, skipped as too new, and which aborts failed —
// Failed entries are the human report for partial failure, and
// every failure is also in the backend log. Only a hard failure
// (the listing itself failed, or the mount does not support
// cleanup) returns an error.
func (a *App) CleanupIncompleteUploads(ctx context.Context, mountID string, olderThanDays int) (storage.IncompleteUploadCleanup, error) {
	var zero storage.IncompleteUploadCleanup
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return zero, err
	}
	c, ok := p.(storage.IncompleteUploadCleaner)
	if !ok {
		return zero, fmt.Errorf("app: 这个网盘不支持清理未完成分片")
	}
	if olderThanDays < 0 {
		olderThanDays = 0
	}
	res, err := c.CleanupIncompleteUploads(ctx, time.Duration(olderThanDays)*24*time.Hour)
	if err != nil {
		log.Printf("cleanup-incomplete-uploads: mount=%s: %v", mountID, err)
		return zero, fmt.Errorf("app: %s", humanCloudError("清理未完成分片", providerKindOf(a, mountID), err))
	}
	if len(res.Failed) > 0 {
		log.Printf("cleanup-incomplete-uploads: mount=%s: 发现 %d 个，清理 %d 个，跳过 %d 个（太新），失败 %d 个：%v",
			mountID, res.Found, res.Aborted, res.Skipped, len(res.Failed), res.Failed)
	} else {
		log.Printf("cleanup-incomplete-uploads: mount=%s: 发现 %d 个，清理 %d 个，跳过 %d 个（太新）",
			mountID, res.Found, res.Aborted, res.Skipped)
	}
	return res, nil
}
