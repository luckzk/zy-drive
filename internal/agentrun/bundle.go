// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"os"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// ImportBundle decrypts a bundle file and installs its mounts and
// jobs (see app.ImportBundle), archives the received bundle
// verbatim under bundles/<jobID>.json (v0.24.0, one file per job —
// a whole-Agent bundle is split per task), then re-registers every
// job with the scheduler so a newly imported daily job starts
// firing on its own clock without an Agent restart (in-process
// callers; the CLI import path restarts the Agent instead — see
// cmd/agent).
//
// Atomicity (#6): the import is all-or-nothing. A snapshot of
// every row and file the bundle could touch is taken first; if
// any step fails — the library import, the archive, or the
// scheduler registration — the snapshot is restored, so a failed
// import never leaves a "ghost job" that the user saw fail but
// that still fires at 02:00. A successful import also retries any
// bundle deletions promised by earlier job deletes (B9): an
// import is a real retry trigger point, not just startup.
func (r *Runner) ImportBundle(data []byte, passphrase string) (*agentapi.Bundle, error) {
	bundle, err := agentapi.DecryptBundle(data, passphrase)
	if err != nil {
		return nil, err
	}
	snap := r.snapshotImport(bundle)
	rollback := func(err error) (*agentapi.Bundle, error) {
		r.rollbackImport(bundle, snap)
		return nil, err
	}
	if _, err := r.app.ImportBundle(data, passphrase); err != nil {
		return rollback(err)
	}
	if err := r.archiveBundle(data, bundle); err != nil {
		return rollback(err)
	}
	if err := r.RegisterJobs(); err != nil {
		return rollback(err)
	}
	r.RetryPendingCleanups()
	return bundle, nil
}

// importSnapshot is everything an import could overwrite, as it
// was before the import: job rows, mount rows + configs +
// encrypted credential blobs, manifest rows, and archived bundle
// files. A nil entry means "did not exist" — rollback deletes
// what the import created instead of restoring it.
type importSnapshot struct {
	jobs      map[string]*domain.SyncJob
	mounts    map[string]*cache.PersistedMount
	secrets   map[string][]byte // mountID -> ciphertext; absent = no secret row
	manifests map[string]*cache.PackageManifest
	files     map[string][]byte // jobID -> archived bytes; absent = no file
}

func (r *Runner) snapshotImport(b *agentapi.Bundle) *importSnapshot {
	snap := &importSnapshot{
		jobs:      map[string]*domain.SyncJob{},
		mounts:    map[string]*cache.PersistedMount{},
		secrets:   map[string][]byte{},
		manifests: map[string]*cache.PackageManifest{},
		files:     map[string][]byte{},
	}
	for _, j := range b.Jobs {
		if old, err := r.db.GetSyncJob(j.ID); err == nil {
			snap.jobs[j.ID] = old
		}
		if m, err := r.db.GetManifest(j.ID); err == nil {
			snap.manifests[j.ID] = m
		}
		if path, err := r.bundlePath(j.ID); err == nil {
			if data, err := os.ReadFile(path); err == nil {
				snap.files[j.ID] = data
			}
		}
	}
	if persisted, err := r.db.ListMounts(); err == nil {
		want := map[string]bool{}
		for _, bm := range b.Mounts {
			want[bm.Mount.ID] = true
		}
		for _, pm := range persisted {
			if !want[pm.Mount.ID] {
				continue
			}
			m := pm
			snap.mounts[pm.Mount.ID] = &m
			if ct, err := r.db.LoadSecret("mount:" + pm.Mount.ID); err == nil {
				snap.secrets[pm.Mount.ID] = ct
			}
		}
	}
	return snap
}

// rollbackImport restores the pre-import snapshot: jobs and mounts
// the import created are deleted, overwritten ones are put back
// (rows + secrets + live handles, rebuilt from the database), and
// manifests + archived files return to their old bytes. Errors
// during rollback are logged, never returned — the caller already
// has the import error to report, and a half-restored state must
// not mask it.
func (r *Runner) rollbackImport(b *agentapi.Bundle, snap *importSnapshot) {
	for _, j := range b.Jobs {
		if old, ok := snap.jobs[j.ID]; ok {
			if err := r.db.SaveSyncJob(old); err != nil {
				r.logf("agentrun: 导入回滚：任务 %q 恢复失败：%v", j.ID, err)
			}
		} else {
			_ = r.db.DeleteSyncJob(j.ID)
			_ = r.db.DeleteRunsForJob(j.ID)
		}
		if old, ok := snap.manifests[j.ID]; ok {
			if err := r.db.SaveManifest(old); err != nil {
				r.logf("agentrun: 导入回滚：任务 %q 的包清单恢复失败：%v", j.ID, err)
			}
		} else {
			_ = r.db.DeleteManifest(j.ID)
		}
		if path, err := r.bundlePath(j.ID); err == nil {
			if old, ok := snap.files[j.ID]; ok {
				if err := writeFileAtomic(path, old, 0o600); err != nil {
					r.logf("agentrun: 导入回滚：任务 %q 的包文件恢复失败：%v", j.ID, err)
				}
			} else {
				_ = os.Remove(path)
			}
		}
	}
	for _, bm := range b.Mounts {
		id := bm.Mount.ID
		if old, ok := snap.mounts[id]; ok {
			if ct, hasSecret := snap.secrets[id]; hasSecret {
				if err := r.db.SaveMountAndSecret(old.Mount, old.Config, "mount:"+id, ct); err != nil {
					r.logf("agentrun: 导入回滚：网盘 %q 恢复失败：%v", id, err)
				}
			} else if err := r.db.SaveMount(old.Mount, old.Config); err != nil {
				r.logf("agentrun: 导入回滚：网盘 %q 恢复失败：%v", id, err)
			}
		} else {
			_ = r.removeMount(id)
		}
	}
	// Live handles were swapped to the new providers as the
	// import persisted them: rebuild them from the restored
	// database rows, so memory agrees with the disk again.
	if err := r.app.LoadMounts(); err != nil {
		r.logf("agentrun: 导入回滚：重建网盘句柄失败：%v", err)
	}
}
