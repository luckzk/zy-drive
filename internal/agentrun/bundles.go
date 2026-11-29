// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// bundles.go — v0.24.0 per-task bundles (agent-per-task-bundle
// design §2.2/§3). The Agent keeps one archived bundle file per
// task under <config-dir>/bundles/<jobID>.json (the encrypted
// envelope verbatim, never decrypted at rest); the job row in
// agent.db is the truth, the file is the record, and
// package_manifests is the对照 list between them.
//
// Anti-mistake rules (§3.3), enforced here, not by convention:
//   - paths derive only from allowlist-checked job IDs;
//   - one call deletes at most one file (never RemoveAll/Glob);
//   - a bundle file is deleted only when the manifest's
//     bundle_file agrees with the path being deleted;
//   - master.key / agent.db / other tasks' files are never touched;
//   - reconcile only reports, never auto-deletes (the sole
//     exception is pending_cleanups: a deletion already promised,
//     retried at startup).

// SetConfigDir tells the runner where the Agent's config directory
// is, so imports can archive bundles under <dir>/bundles/.
// Without it (tests, in-process use) archiving is skipped.
func (r *Runner) SetConfigDir(dir string) { r.configDir = dir }

// bundlesDir returns <config-dir>/bundles, or "" when unset.
func (r *Runner) bundlesDir() string {
	if r.configDir == "" {
		return ""
	}
	return filepath.Join(r.configDir, "bundles")
}

// bundlePath is the single archive path for one job. It errors on
// any job ID outside the allowlist instead of building a path.
func (r *Runner) bundlePath(jobID string) (string, error) {
	if !agentapi.ValidJobID(jobID) {
		return "", fmt.Errorf("agentrun: 任务 ID %q 不合法", jobID)
	}
	if r.configDir == "" {
		return "", errors.New("agentrun: 未设置配置目录，无法定位任务包")
	}
	return filepath.Join(r.bundlesDir(), jobID+".json"), nil
}

// archiveBundle stores the received bundle verbatim, one file per
// job it contains ("整包进、分包存"): a whole-Agent bundle is split
// into per-task files, a task bundle lands as its single file.
// Same taskId re-pushed atomically overwrites the old file; the
// run history is untouched.
func (r *Runner) archiveBundle(data []byte, b *agentapi.Bundle) error {
	dir := r.bundlesDir()
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("agentrun: 建任务包目录失败：%w", err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	for _, j := range b.Jobs {
		path, err := r.bundlePath(j.ID)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(path, data, 0o600); err != nil {
			return fmt.Errorf("agentrun: 归档任务 %q 的包失败：%w", j.ID, err)
		}
		mountIDs := []string{}
		for _, id := range []string{j.SrcMount, j.DstMount} {
			if id != "" && id != domain.LocalMountID {
				mountIDs = append(mountIDs, id)
			}
		}
		if err := r.db.SaveManifest(&cache.PackageManifest{
			JobID:        j.ID,
			BundleFile:   path,
			ExportedAt:   b.ExportedAt,
			ReceivedAt:   time.Now().UTC(),
			BundleSHA256: sha,
			MountIDs:     mountIDs,
		}); err != nil {
			return fmt.Errorf("agentrun: 写任务 %q 的包清单失败：%w", j.ID, err)
		}
	}
	return nil
}

// writeFileAtomic writes data to path via a temp file + rename in
// the same directory, so a crash mid-write never leaves a half
// bundle behind. The temp name never contains the job ID's raw
// form beyond the allowlisted path itself.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// BundleInfo is one row of `zy-drive-agent list`: the job row, the
// archived file and the manifest对照, with any mismatch spelled out
// in plain words (no silent divergence).
type BundleInfo struct {
	JobID       string
	Name        string
	Schedule    string
	HasFile     bool
	HasManifest bool
	ExportedAt  time.Time
	Mismatch    string // "" when DB + file + manifest agree
}

// ListBundles compares the three sources (job rows, bundles/ dir,
// manifest table) without decrypting any bundle. Rows cover every
// job and every orphan file, so "库有包无" and "包有库无" both show.
func (r *Runner) ListBundles() ([]BundleInfo, error) {
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return nil, err
	}
	manifests, err := r.db.ListManifests()
	if err != nil {
		return nil, err
	}
	byJob := map[string]*cache.PackageManifest{}
	for _, m := range manifests {
		byJob[m.JobID] = m
	}
	files := map[string]bool{}
	if dir := r.bundlesDir(); dir != "" {
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("agentrun: 读任务包目录失败：%w", err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			files[strings.TrimSuffix(e.Name(), ".json")] = true
		}
	}
	out := []BundleInfo{}
	seen := map[string]bool{}
	for _, j := range jobs {
		info := BundleInfo{JobID: j.ID, Name: j.Name, Schedule: j.Schedule, HasFile: files[j.ID]}
		if m, ok := byJob[j.ID]; ok {
			info.HasManifest = true
			info.ExportedAt = m.ExportedAt
		}
		switch {
		case !info.HasFile && info.HasManifest:
			info.Mismatch = "库里有任务、清单有记录，但包文件缺失"
		case !info.HasFile && !info.HasManifest:
			info.Mismatch = "库里有任务，但没有对应的任务包（导入前就有、或未走分包导入）"
		}
		out = append(out, info)
		seen[j.ID] = true
	}
	for id := range files {
		if seen[id] {
			continue
		}
		info := BundleInfo{JobID: id, Name: "（未知任务）", HasFile: true}
		if m, ok := byJob[id]; ok {
			info.HasManifest = true
			info.ExportedAt = m.ExportedAt
		}
		info.Mismatch = "包文件存在，但库里没有这个任务"
		out = append(out, info)
	}
	return out, nil
}

// DeleteJob removes one task and everything that belongs only to
// it (design §3.3): scheduler registration first, then the job row
// + run records + manifest row (any of those failing aborts the
// whole delete, bundle file and mounts untouched), then the single
// bundle file, then each mount the job used — but only when no
// other job references it (counted live, never a stored counter).
// Deleting a job that does not exist succeeds (idempotent 204):
// the scheduler, rows, manifest and file are each removed if
// present, and a missing job simply has nothing to remove.
// A bundle file that fails to delete, or a mount that fails to
// delete, is logged and (for the file) queued in pending_cleanups —
// the delete itself still succeeds from the caller's view.
func (r *Runner) DeleteJob(jobID string) error {
	if !agentapi.ValidJobID(jobID) {
		return fmt.Errorf("agentrun: 任务 ID %q 不合法", jobID)
	}
	// 1. Unschedule first: 02:00 must never fire mid-delete.
	r.JobDeleted(jobID)
	// 2. The mounts this job used (before the row is gone).
	var job *domain.SyncJob
	if j, err := r.db.GetSyncJob(jobID); err == nil {
		job = j
	} else if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("agentrun: 读任务 %q 失败：%w", jobID, err)
	}
	mountIDs := []string{}
	if job != nil {
		seen := map[string]bool{}
		for _, id := range []string{job.SrcMount, job.DstMount} {
			if id != "" && id != domain.LocalMountID && !seen[id] {
				seen[id] = true
				mountIDs = append(mountIDs, id)
			}
		}
	}
	// 3. Library deletes — any failure aborts, file/mounts untouched.
	if err := r.db.DeleteSyncJob(jobID); err != nil {
		return fmt.Errorf("agentrun: 删任务 %q 失败：%w", jobID, err)
	}
	if err := r.db.DeleteRunsForJob(jobID); err != nil {
		return fmt.Errorf("agentrun: 删任务 %q 的运行记录失败：%w", jobID, err)
	}
	manifest, _ := r.db.GetManifest(jobID)
	if err := r.db.DeleteManifest(jobID); err != nil {
		return fmt.Errorf("agentrun: 删任务 %q 的包清单失败：%w", jobID, err)
	}
	// 4. The one bundle file — only when the manifest agrees with
	// the path (or there is no manifest to disagree with).
	path, pathErr := r.bundlePath(jobID)
	if pathErr == nil {
		if manifest == nil || manifest.BundleFile == path {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				r.logf("agentrun: 任务 %q 的包文件删失败（%s）：%v，已记入待清理，下次启动重试", jobID, path, err)
				_ = r.db.SavePendingCleanup(jobID, path, err.Error())
			}
		} else {
			r.logf("agentrun: 任务 %q 的包文件不删：清单记录的路径（%s）与要删的路径（%s）不一致", jobID, manifest.BundleFile, path)
		}
	}
	// 5. Mounts only when nothing else references them.
	for _, mountID := range mountIDs {
		n, err := r.db.CountMountRefs(mountID, jobID)
		if err != nil {
			r.logf("agentrun: 任务 %q：网盘 %q 引用计数查失败：%v，网盘保留", jobID, mountID, err)
			continue
		}
		if n > 0 {
			continue
		}
		if err := r.removeMount(mountID); err != nil {
			r.logf("agentrun: 任务 %q：网盘 %q 删失败：%v，网盘保留", jobID, mountID, err)
		}
	}
	return nil
}

// removeMount deletes a mount's row + secret + live handle. It
// never touches cloud data (see app.RemoveMount).
func (r *Runner) removeMount(mountID string) error {
	if _, ok := r.app.Mount(mountID); ok {
		return r.app.RemoveMount(mountID)
	}
	// Row without a live handle (e.g. it failed to load): delete
	// the stored rows directly instead of failing the cleanup.
	if err := r.db.DeleteMount(mountID); err != nil {
		return err
	}
	_ = r.db.DeleteSecret("mount:" + mountID)
	return nil
}

// ReconcileBundles is the startup对照 (design §3.1): read-only.
// Every manifest row is checked for file existence + SHA-256
// match; anything off is a warning, never a repair — a damaged
// bundle file must never stop a runnable job. Jobs with no
// manifest are old (pre-bundle) imports and get an info line.
func (r *Runner) ReconcileBundles() {
	if r.bundlesDir() == "" {
		return
	}
	manifests, err := r.db.ListManifests()
	if err != nil {
		r.logf("agentrun: 启动对账：读包清单失败：%v", err)
		return
	}
	haveManifest := map[string]bool{}
	for _, m := range manifests {
		haveManifest[m.JobID] = true
		data, err := os.ReadFile(m.BundleFile)
		if err != nil {
			r.logf("agentrun: 启动对账：任务 %q 的包文件缺失（%s）：%v", m.JobID, m.BundleFile, err)
			continue
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != m.BundleSHA256 {
			r.logf("agentrun: 启动对账：任务 %q 的包文件 SHA-256 不匹配（清单 %s），以库为准继续跑", m.JobID, m.BundleSHA256)
		}
	}
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return
	}
	for _, j := range jobs {
		if !haveManifest[j.ID] {
			r.logf("agentrun: 启动对账：任务 %q 没有包清单（导入前就有的老任务，下次重推该任务时补齐）", j.ID)
		}
	}
}

// RetryPendingCleanups deletes files promised by earlier job
// deletes (pending_cleanups). A file still undeletable stays
// queued; this is履约, not auto-cleanup of anything else.
func (r *Runner) RetryPendingCleanups() {
	items, err := r.db.ListPendingCleanups()
	if err != nil {
		r.logf("agentrun: 重试待清理失败：读表失败：%v", err)
		return
	}
	for _, c := range items {
		if err := os.Remove(c.Path); err != nil && !os.IsNotExist(err) {
			r.logf("agentrun: 待清理 %s 仍删不掉：%v", c.Path, err)
			continue
		}
		_ = r.db.DeletePendingCleanup(c.JobID, c.Path)
	}
}
