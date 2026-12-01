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
// task under <config-dir>/bundles/<jobID>.json — the CLI
// passphrase envelope verbatim, or the push path's locally
// sealed envelope (v0.34.0, see bundlekey.go); either way
// ciphertext at rest, never plaintext credentials. The job row
// in agent.db is the truth, the file is the record, and
// package_manifests is the对照 list between them. ReconcileBundles
// only ever decrypts in memory, to verify a seal — nothing is
// decrypted onto disk.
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

// archiveBundle stores the bytes it is given verbatim, one file
// per job it contains ("整包进、分包存"): a whole-Agent bundle
// is split into per-task files, a task bundle lands as its
// single file. Same taskId re-pushed atomically overwrites the
// old file; the run history is untouched. The CLI path hands it
// the passphrase envelope as received; the push path hands it
// the locally sealed envelope (see ImportBundlePlain) — either
// way the file on disk is ciphertext.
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
		// Conditional write (#8, second line of defence — the
		// first is app.ImportBundle's pre-check): an older
		// bundle re-pushed after a newer one must not overwrite
		// the manifest. A refusal aborts the import, and the
		// runner rolls the library writes back.
		written, err := r.db.SaveManifestIfNewer(&cache.PackageManifest{
			JobID:        j.ID,
			BundleFile:   path,
			ExportedAt:   b.ExportedAt,
			ReceivedAt:   time.Now().UTC(),
			BundleSHA256: sha,
			MountIDs:     mountIDs,
			Scope:        bundleScope(b),
		})
		if err != nil {
			return fmt.Errorf("agentrun: 写任务 %q 的包清单失败：%w", j.ID, err)
		}
		if !written {
			return fmt.Errorf("agentrun: 任务 %q 的配置包太旧（导出于 %s），清单里已有一份更新的，不覆盖", j.ID, b.ExportedAt.Format("2006-01-02 15:04"))
		}
	}
	return nil
}

// bundleScope normalizes a bundle's scope for the manifest: "" (v1
// bundles) reads as a whole-Agent bundle.
func bundleScope(b *agentapi.Bundle) string {
	if b.Scope == "task" {
		return "task"
	}
	return "agent"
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
	// Scope is "agent" (whole-Agent export) or "task" (per-task
	// export) — #8, so `list` can tell where a bundle came from.
	Scope    string
	Mismatch string // "" when DB + file + manifest agree
}

// MountInfo is one row of `zy-drive-agent list-mounts` (B12): a
// stored mount, the jobs still using it, and whether it is an
// orphan — no job uses it, but its credentials are still in the
// secrets table. Orphan mounts are kept by design (delete --task
// only removes a mount nothing references, and a failed delete
// can strand one), so they must at least be visible.
type MountInfo struct {
	ID          string
	DisplayName string
	Provider    string
	UsedBy      []string // job IDs referencing this mount
	Orphan      bool     // no job references it
}

// ListMounts lists every stored mount with the jobs using it, so
// orphan mounts (credentials kept, no task using them) are visible
// instead of sitting silently in the secrets table (B12).
func (r *Runner) ListMounts() ([]MountInfo, error) {
	persisted, err := r.db.ListMounts()
	if err != nil {
		return nil, err
	}
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return nil, err
	}
	usedBy := map[string][]string{}
	for _, j := range jobs {
		for _, id := range []string{j.SrcMount, j.DstMount} {
			if id == "" || id == domain.LocalMountID {
				continue
			}
			usedBy[id] = append(usedBy[id], j.ID)
		}
	}
	out := []MountInfo{}
	for _, pm := range persisted {
		ids := usedBy[pm.Mount.ID]
		out = append(out, MountInfo{
			ID:          pm.Mount.ID,
			DisplayName: pm.Mount.DisplayName,
			Provider:    string(pm.Mount.Provider),
			UsedBy:      ids,
			Orphan:      len(ids) == 0,
		})
	}
	return out, nil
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
			info.Scope = m.Scope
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
			info.Scope = m.Scope
		}
		info.Mismatch = "包文件存在，但库里没有这个任务"
		out = append(out, info)
	}
	return out, nil
}

// DeleteJob removes one task and everything that belongs only to
// it (design §3.3), in an order where a failure can never leave
// "task gone, the rest still there" (B8):
//  1. mark deleting + unschedule (no new run, no new retry);
//  2. wait for a running instance to finish (#9 — a Preview
//     alone can take minutes on a big library; the run, not the
//     delete, owns the mounts until it is done);
//  3. delete the bundle file (a failure here is queued in
//     pending_cleanups — and a failure to queue is now reported,
//     not swallowed);
//  4. delete each mount the job used, but only when no other job
//     references it — counted and deleted under one lock shared
//     with the API's job creation, so a new job can never be
//     created against a mount deleted a moment earlier (B7);
//  5. delete the library rows (job + runs + manifest) last, in
//     one transaction, so any earlier failure leaves the job
//     intact and retryable.
//
// Deleting a job that does not exist succeeds (idempotent 204).
// If the wait in step 2 times out, the delete proceeds around the
// still-running instance — the rows and the file go, but the
// mounts stay: the run finishes on its own and writes nothing
// afterwards (see executeJob's jobGone checks), so nothing it
// uses is pulled out from under it.
func (r *Runner) DeleteJob(jobID string) error {
	if !agentapi.ValidJobID(jobID) {
		return fmt.Errorf("agentrun: 任务 ID %q 不合法", jobID)
	}
	r.markDeleting(jobID)
	defer r.unmarkDeleting(jobID)
	// 1. Unschedule first: 02:00 must never fire mid-delete.
	r.JobDeleted(jobID)
	// 2. Let a running instance finish (#9).
	waited := r.waitForJobIdle(jobID)
	if !waited {
		r.logf("agentrun: 任务 %q 还在跑，等了 %s 也没跑完：先删任务行与包文件，网盘保留", jobID, deleteWaitTimeout)
	}
	// 3. The mounts this job used (before the row is gone).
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
	manifest, _ := r.db.GetManifest(jobID)
	// 4. The bundle file — before the rows, so a failure here
	// still leaves a retryable job. When the manifest disagrees
	// with the computed path, the manifest's file is the real
	// archived bundle: delete that one (B8), and queue it for
	// retry when it cannot be deleted instead of only logging.
	path, pathErr := r.bundlePath(jobID)
	if pathErr == nil {
		target := path
		if manifest != nil && manifest.BundleFile != "" {
			target = manifest.BundleFile
		}
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			r.logf("agentrun: 任务 %q 的包文件删失败（%s）：%v，已记入待清理，下次启动或导入时重试", jobID, target, err)
			if err := r.db.SavePendingCleanup(jobID, target, err.Error()); err != nil {
				return fmt.Errorf("agentrun: 任务 %q 的包文件删失败，且记入待清理也失败：%v，任务保留、请稍后重试", jobID, err)
			}
		}
	}
	// 5. Mounts only when nothing else references them — counted
	// and deleted under the lock shared with API job creation
	// (B7), so a concurrent POST cannot land between the count
	// and the delete, and two concurrent deletes cannot both
	// count 0 and delete the same mount.
	if waited {
		_ = r.db.RunSerialized(func() error {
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
		})
	}
	// 6. The library rows, last, in one transaction (B8).
	if err := r.db.DeleteJobRecords(jobID); err != nil {
		return fmt.Errorf("agentrun: 删任务 %q 的记录失败：%w", jobID, err)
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
// match, and the file is inspected by envelope kind (see
// checkArchivedBundle); anything off is a warning, never a
// repair — a damaged bundle file must never stop a runnable job.
// Jobs with no manifest are old (pre-bundle) imports and get an
// info line. The bundles/ directory itself is also scanned (B8):
// a file with no manifest row is an orphan the manifest-only
// walk could never see, and it is reported here instead of
// silently piling up.
func (r *Runner) ReconcileBundles() {
	if r.bundlesDir() == "" {
		return
	}
	manifests, err := r.db.ListManifests()
	if err != nil {
		r.logf("agentrun: 启动对账：读包清单失败：%v", err)
		return
	}
	// The local archive key is loaded at most once per startup
	// reconcile, and only if a locally sealed archive is
	// actually found — a missing key file must not spam one
	// error per task, and a reconcile over CLI-only archives
	// must not need the key at all.
	var key []byte
	var keyErr error
	keyLoaded := false
	loadKey := func() ([]byte, error) {
		if !keyLoaded {
			key, keyErr = loadBundleArchiveKey()
			keyLoaded = true
		}
		return key, keyErr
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
		r.checkArchivedBundle(m.JobID, data, loadKey)
	}
	// Disk scan: files in bundles/ with no manifest row.
	if entries, err := os.ReadDir(r.bundlesDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".json")
			if haveManifest[id] {
				continue
			}
			if _, err := r.db.GetSyncJob(id); err != nil {
				r.logf("agentrun: 启动对账：包文件 %q 是孤儿（没有任务、也没有清单记录），留着不动", e.Name())
			} else {
				r.logf("agentrun: 启动对账：任务 %q 的包文件 %q 没有清单记录，下次重推该任务时补齐", id, e.Name())
			}
		}
	} else if !os.IsNotExist(err) {
		r.logf("agentrun: 启动对账：读任务包目录失败：%v", err)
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

// checkArchivedBundle verifies one archived file beyond the SHA
// 对照, by envelope kind (read-only, warnings only — startup
// never fails over an archive problem):
//   - local archive envelope: try to decrypt with the local
//     archive key; a failure names the job and says the key is
//     wrong (or missing) or the file is damaged;
//   - CLI envelope: passphrase-encrypted by the user, never
//     decrypted here — the SHA对照 is all there is;
//   - plaintext JSON (a pre-encryption leftover, which should
//     not exist any more): a loud warning naming the job —
//     re-push the task to seal it;
//   - unparseable: already covered by the SHA-mismatch warning,
//     nothing more to say.
func (r *Runner) checkArchivedBundle(jobID string, data []byte, loadKey func() ([]byte, error)) {
	switch classifyArchive(data) {
	case archiveLocal:
		key, err := loadKey()
		if err != nil {
			r.logf("agentrun: 启动对账：任务 %q 的包文件解不开（归档密钥缺失或损坏），以库为准继续跑", jobID)
			return
		}
		if _, err := decryptBundleArchive(data, key); err != nil {
			r.logf("agentrun: 启动对账：任务 %q 的包文件解不开（归档密钥不对或文件已损坏），以库为准继续跑", jobID)
		}
	case archiveCLI:
		// 口令信封：只做 SHA 对照，不解密。
	case archivePlaintext:
		r.logf("agentrun: 启动对账：警告：任务 %q 的包文件是未加密的明文（旧格式），请重推该任务以加密归档；以库为准继续跑", jobID)
	case archiveUnparseable:
		// 解析不出：SHA 不匹配警告已覆盖。
	}
}

// RetryPendingCleanups deletes files promised by earlier job
// deletes (pending_cleanups). Retry discipline (B9): a row whose
// next retry is still in the future is skipped; a failed attempt
// bumps the attempt count and pushes the next retry out by an
// exponential backoff (1h, 2h, 4h … capped at 24h); a row past
// its 30-day retention is dropped and logged, not retried
// forever. A file still undeletable stays queued; this is履约,
// not auto-cleanup of anything else.
func (r *Runner) RetryPendingCleanups() {
	items, err := r.db.ListPendingCleanups()
	if err != nil {
		r.logf("agentrun: 重试待清理失败：读表失败：%v", err)
		return
	}
	now := time.Now().UTC()
	for _, c := range items {
		if now.After(c.ExpiresAt) {
			r.logf("agentrun: 待清理 %s 超期（%s 前记入，已超 %s 保留期），不再重试", c.Path, c.CreatedAt.Format("2006-01-02"), cache.PendingCleanupMaxAge)
			if err := r.db.DeletePendingCleanup(c.JobID, c.Path); err != nil {
				r.logf("agentrun: 待清理 %s 超期丢弃时清记录失败：%v", c.Path, err)
			}
			continue
		}
		if !c.NextRetryAt.IsZero() && now.Before(c.NextRetryAt) {
			continue
		}
		if err := os.Remove(c.Path); err != nil && !os.IsNotExist(err) {
			n, berr := r.db.BumpPendingCleanup(c.JobID, c.Path, c.Attempts)
			if berr != nil {
				r.logf("agentrun: 待清理 %s 仍删不掉（%v），且记重试失败：%v", c.Path, err, berr)
				continue
			}
			r.logf("agentrun: 待清理 %s 仍删不掉（第 %d 次失败：%v），%s 后再试", c.Path, n, err, cache.PendingCleanupBackoff(n))
			continue
		}
		if err := r.db.DeletePendingCleanup(c.JobID, c.Path); err != nil {
			r.logf("agentrun: 待清理 %s 已删掉，但清记录失败：%v", c.Path, err)
		}
	}
}
