// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"fmt"
	"time"
)

// migrations are applied in order, once each. Add new ones at the end;
// never edit an applied migration.
var migrations = []string{
	// v1: core tables (V0.1 skeleton).
	`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS accounts (
		id TEXT PRIMARY KEY,
		provider TEXT NOT NULL,
		display_name TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS mounts (
		id TEXT PRIMARY KEY,
		display_name TEXT NOT NULL,
		provider TEXT NOT NULL,
		account_id TEXT NOT NULL,
		root_ref TEXT NOT NULL DEFAULT '',
		caps_json TEXT NOT NULL DEFAULT '{}',
		status TEXT NOT NULL DEFAULT 'ok',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS secrets (
		id TEXT PRIMARY KEY,
		ciphertext BLOB NOT NULL,
		key_version INTEGER NOT NULL DEFAULT 1,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS nodes (
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		ref TEXT NOT NULL,
		is_dir INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT -1,
		mod_time TEXT NOT NULL DEFAULT '',
		hash TEXT NOT NULL DEFAULT '',
		hash_kind TEXT NOT NULL DEFAULT '',
		mime TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (mount_id, path)
	)`,
	`CREATE TABLE IF NOT EXISTS idmap (
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		ref TEXT NOT NULL,
		PRIMARY KEY (mount_id, path)
	)`,
	`CREATE TABLE IF NOT EXISTS cursors (
		mount_id TEXT PRIMARY KEY,
		cursor TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS transfers (
		id TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		job_id TEXT NOT NULL DEFAULT '',
		run_id TEXT NOT NULL DEFAULT '',
		src_mount TEXT NOT NULL DEFAULT '',
		src_ref TEXT NOT NULL DEFAULT '',
		dst_mount TEXT NOT NULL DEFAULT '',
		dst_ref TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		done INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'queued',
		speed_bps INTEGER NOT NULL DEFAULT 0,
		retries INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS sync_jobs (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		src_mount TEXT NOT NULL,
		src_ref TEXT NOT NULL DEFAULT '',
		dst_mount TEXT NOT NULL,
		dst_ref TEXT NOT NULL DEFAULT '',
		direction TEXT NOT NULL,
		compare TEXT NOT NULL DEFAULT 'size+time',
		exclude_json TEXT NOT NULL DEFAULT '[]',
		schedule TEXT NOT NULL DEFAULT '',
		run_on TEXT NOT NULL DEFAULT 'local',
		enabled INTEGER NOT NULL DEFAULT 1,
		last_run_at TEXT,
		last_run_ok INTEGER NOT NULL DEFAULT 0,
		next_run_at TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS sync_baselines (
		job_id TEXT NOT NULL,
		side TEXT NOT NULL,
		taken_at TEXT NOT NULL,
		snapshot_json TEXT NOT NULL,
		PRIMARY KEY (job_id, side)
	)`,
	`CREATE TABLE IF NOT EXISTS runs (
		id TEXT PRIMARY KEY,
		job_id TEXT NOT NULL,
		status TEXT NOT NULL,
		plan_json TEXT NOT NULL DEFAULT '{}',
		started_at TEXT NOT NULL,
		ended_at TEXT,
		error TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS run_items (
		run_id TEXT NOT NULL,
		path TEXT NOT NULL,
		action TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT 0,
		note TEXT NOT NULL DEFAULT '',
		done INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (run_id, path)
	)`,
	`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS agent_meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	)`,
	// v2 (2026-11-24, V0.1 fill): mount groups, the multi-Agent list
	// and the per-job Agent choice. Appended, never edited in place.
	`ALTER TABLE mounts ADD COLUMN group_name TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE IF NOT EXISTS agents (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		address TEXT NOT NULL,
		token_ref TEXT NOT NULL DEFAULT '',
		online INTEGER NOT NULL DEFAULT 0,
		version TEXT NOT NULL DEFAULT '',
		protocol_version TEXT NOT NULL DEFAULT '',
		jobs_running INTEGER NOT NULL DEFAULT 0,
		last_heartbeat TEXT,
		is_default INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`ALTER TABLE sync_jobs ADD COLUMN agent_id TEXT NOT NULL DEFAULT ''`,
	// v18 (2026-11-25, Mount onboarding): non-secret driver config per
	// mount (endpoint/region/bucket/client_id/token_url/local root).
	// Secrets stay in the secrets table, encrypted; this column never
	// holds a token, key or client secret.
	`ALTER TABLE mounts ADD COLUMN config_json TEXT NOT NULL DEFAULT '{}'`,
	// v19 (2026-11-25, S3 root fix): display-only root label
	// ("bucket" or "bucket/prefix" for S3, absolute path for local).
	// RootRef itself is fixed to "" for S3 by the LoadMounts
	// self-heal; the label keeps the bucket visible in Settings.
	`ALTER TABLE mounts ADD COLUMN root_label TEXT NOT NULL DEFAULT ''`,
	// v20 (2026-11-25, one-page form): whether the mount passed a
	// connection probe at least once. Default 1: every mount saved
	// before this column existed was probe-verified at save time
	// (the old wizard refused to save an unprobed mount), so
	// treating old rows as verified is honest, not a guess.
	`ALTER TABLE mounts ADD COLUMN verified INTEGER NOT NULL DEFAULT 1`,
	// v21 (2026-11-25, Drime resume): resumable-upload sessions —
	// one row per (mount, ref, size). parts_json is the Session
	// JSON (parts with their ETags), remote_id the driver session
	// handle (Drime uploadId), remote_key the server object key
	// (Drime S3 key). A session is deleted when its upload
	// completes; an interrupted upload keeps its row so the next
	// attempt resumes from the next missing part.
	`CREATE TABLE IF NOT EXISTS upload_sessions (
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		size INTEGER NOT NULL,
		session_id TEXT NOT NULL DEFAULT '',
		remote_id TEXT NOT NULL DEFAULT '',
		remote_key TEXT NOT NULL DEFAULT '',
		parts_json TEXT NOT NULL DEFAULT '[]',
		updated_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, ref, size)
	)`,
	// v22 (2026-11-25, preview cache): the manifest of the
	// "system app open" preview cache (docs/roadmap-next.md,
	// "预览缓存管理规则"). One row per cached copy: key is
	// sha256(mount_id + ref), filename the file's name inside the
	// mount's cache dir (it keeps the original extension so the OS
	// picks the right app), size + remote_mtime the remote file
	// the copy was made from (reuse only when both still match),
	// last_access the LRU clock. The manifest is reconciled with
	// the disk at startup: a row without a file is dropped, a file
	// without a row (orphan, or a half-written .part) is deleted.
	`CREATE TABLE IF NOT EXISTS preview_cache (
		key TEXT PRIMARY KEY,
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		filename TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT -1,
		remote_mtime TEXT NOT NULL DEFAULT '',
		last_access TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	// v23 (2026-11-26, cross-cloud move): whether a copy transfer
	// deletes its source after a successful upload (see
	// domain.Transfer.DeleteSource). Default 0: every transfer
	// queued before this column existed was a plain copy.
	`ALTER TABLE transfers ADD COLUMN delete_source INTEGER NOT NULL DEFAULT 0`,
	// v24 (2026-11-26, sidebar drag-sort): per-group position of a
	// mount, 0-based and dense 0..n-1 inside its group. The
	// backfill (v25) numbers existing mounts by creation order, so
	// the visible order does not change on upgrade.
	`ALTER TABLE mounts ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`,
	// v25 (2026-11-26, sidebar drag-sort backfill): number each
	// mount by how many mounts in the same group were created
	// before it (created_at, then id as tie-break) — the same
	// order the sidebar showed before sort_order existed.
	`UPDATE mounts SET sort_order = (
		SELECT COUNT(*) FROM mounts m2
		WHERE m2.group_name = mounts.group_name
		  AND (m2.created_at < mounts.created_at
		    OR (m2.created_at = mounts.created_at AND m2.id < mounts.id))
	)`,
	// v26 (2026-11-27, FUSE mount cache): the manifest of the
	// write-back mount cache (~/ZyDrive), separate from the
	// read-only preview cache (preview_cache) — different
	// lifetime, different directory, never shared. One row per
	// cached file: key is sha256(mount_id + "\x00" + ref),
	// filename keeps the original name (sanitized) after the
	// key, size + remote_mtime describe the remote file the
	// copy was made from (reuse only when both still match),
	// local_mtime is the cached copy's own mtime, dirty marks
	// a local change not yet uploaded (never evicted, never
	// cleared by "清理缓存"), last_access is the LRU clock,
	// pinned is reserved for explicit pinning (P1; P0 only
	// ever writes 0, the implicit open/recent guard lives in
	// code, not in this column).
	`CREATE TABLE IF NOT EXISTS mount_cache (
		key TEXT PRIMARY KEY,
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		filename TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT -1,
		remote_mtime TEXT NOT NULL DEFAULT '',
		local_mtime TEXT NOT NULL DEFAULT '',
		dirty INTEGER NOT NULL DEFAULT 0,
		last_access TEXT NOT NULL,
		pinned INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL
	)`,
	// v27 (2026-11-27, FUSE mount cache fix): remote_size —
	// the remote file's size at download time. Size alone
	// cannot serve the upload compare: markDirty overwrites
	// Size with the LOCAL size after an edit, so comparing
	// remote.Size against Size would report "remote changed"
	// for every edited file and route every write-back to a
	// conflict copy. The uploader compares remote.Size
	// against RemoteSize (and remote.ModTime against
	// RemoteMtime) instead. Default -1: rows written by v26
	// (never shipped) have no remote size and compare by
	// mtime only.
	`ALTER TABLE mount_cache ADD COLUMN remote_size INTEGER NOT NULL DEFAULT -1`,
	// v28 (2026-11-28, delete safety §20): per-job delete override
	// (tri-state: NULL = follow the global sync.delete_default,
	// 0 = off for this job, 1 = on for this job). Default NULL:
	// every job saved before this column existed follows the
	// global default (off), which is exactly the §20 behaviour.
	`ALTER TABLE sync_jobs ADD COLUMN delete_enabled INTEGER`,
	// v29 (2026-11-28, delete safety §20/§22): how many deletes a
	// run held back ("删除已暂挂") — shown in the run history.
	// Default 0: every run recorded before this column existed
	// executed its deletes (or had none).
	`ALTER TABLE runs ADD COLUMN deferred_deletes INTEGER NOT NULL DEFAULT 0`,
	// v30–v32 (2026-11-28, v0.22.0 detail fields): the three
	// Node fields added in v0.22.0 — storageClass / createdAt /
	// shared — were never added to the nodes cache table, so
	// UpsertNodes dropped them and ListCached / SearchLocal
	// returned nodes without them until a live Stat refreshed
	// the detail view. Defaults match "unknown": empty tier,
	// empty creation time, not shared (false means unknown,
	// never "not shared" — see domain.Node.Shared).
	`ALTER TABLE nodes ADD COLUMN storage_class TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE nodes ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE nodes ADD COLUMN shared INTEGER NOT NULL DEFAULT 0`,
	// v33–v39 (2026-11-29, v0.23.0 resumable-upload
	// generalization, stage 2): evolve upload_sessions so one
	// table serves every driver, not just Drime. One statement
	// per migration (the runner Execs a single statement per
	// version). Every new column carries a DEFAULT, so rows
	// written by v0.9.1–v0.22.0 need no backfill: provider ''
	// (unknown driver), empty session_blob '{}', chunk_size 0
	// (derive the part size from parts_json, as before),
	// fingerprint '' (no fingerprint check), expires_at NULL
	// (no known expiry), status 'active'.
	// v33: which driver owns the session ("drime", "s3", ...).
	`ALTER TABLE upload_sessions ADD COLUMN provider TEXT NOT NULL DEFAULT ''`,
	// v34: driver-specific extras as one JSON object
	// (OneDrive expirationDateTime, Box part_size + part list,
	// S3 ETag list, MEGA chunk MAC chain). Never holds secrets.
	`ALTER TABLE upload_sessions ADD COLUMN session_blob TEXT NOT NULL DEFAULT '{}'`,
	// v35: the part size the session was created with. A resume
	// whose stored chunk_size differs from the driver's current
	// part size must be discarded and rebuilt, never resumed.
	`ALTER TABLE upload_sessions ADD COLUMN chunk_size INTEGER NOT NULL DEFAULT 0`,
	// v36: resume fingerprint — "<size>:<mtimeUnixNano>:
	// <sha256hex(first up to 1 MiB)>". Resume only when the
	// current file recomputes to the same value.
	`ALTER TABLE upload_sessions ADD COLUMN fingerprint TEXT NOT NULL DEFAULT ''`,
	// v37: server-side expiry of the upload session
	// (RFC 3339). NULL = no known expiry (Drime, S3, MEGA).
	`ALTER TABLE upload_sessions ADD COLUMN expires_at TEXT`,
	// v38: active | done | expired | abandoned. Only 'active'
	// resumes; a leftover 'done' row must never resume.
	`ALTER TABLE upload_sessions ADD COLUMN status TEXT NOT NULL DEFAULT 'active'`,
	// v39: find sessions whose server expiry has passed.
	`CREATE INDEX IF NOT EXISTS idx_upload_sessions_expires ON upload_sessions(expires_at)`,
	// v40–v44 (2026-11-29, v0.23.0 resumable-upload
	// generalization, transfer side): per-transfer resume
	// bookkeeping on transfers (see domain.Transfer). One
	// statement per migration. Defaults match "unknown, not
	// resumed": 0 parts, 0 part size, 0 resumed bytes, not
	// resumed — every transfer queued before these columns
	// existed simply never reported a resume.
	// v40: parts the server has confirmed for this transfer.
	`ALTER TABLE transfers ADD COLUMN done_parts INTEGER NOT NULL DEFAULT 0`,
	// v41: parts the file splits into.
	`ALTER TABLE transfers ADD COLUMN total_parts INTEGER NOT NULL DEFAULT 0`,
	// v42: chunk size the session was created with.
	`ALTER TABLE transfers ADD COLUMN part_size INTEGER NOT NULL DEFAULT 0`,
	// v43: confirmed bytes at the start of the latest attempt.
	`ALTER TABLE transfers ADD COLUMN resumed_bytes INTEGER NOT NULL DEFAULT 0`,
	// v44: whether any attempt resumed from a session.
	`ALTER TABLE transfers ADD COLUMN resumed INTEGER NOT NULL DEFAULT 0`,
	// v45–v46 (2026-11-29, v0.24.0 per-task bundles): the Agent
	// keeps one archived bundle file per task under
	// <config-dir>/bundles/<jobID>.json, and these two tables
	// track them. package_manifests is derived data (the job row
	// is the truth): one row per signed-for task bundle.
	// pending_cleanups holds bundle files whose deletion was
	// promised (job delete) but failed — retried at next startup
	// / push, never silently forgotten.
	// v45: the bundle manifest.
	`CREATE TABLE IF NOT EXISTS package_manifests (
		job_id TEXT PRIMARY KEY,
		bundle_file TEXT NOT NULL,
		exported_at TEXT NOT NULL DEFAULT '',
		received_at TEXT NOT NULL,
		bundle_sha256 TEXT NOT NULL DEFAULT '',
		mount_ids TEXT NOT NULL DEFAULT '[]'
	)`,
	// v46: files promised for deletion but not yet deleted.
	`CREATE TABLE IF NOT EXISTS pending_cleanups (
		job_id TEXT NOT NULL,
		path TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		PRIMARY KEY (job_id, path)
	)`,
	// v47–v48 (2026-11-30, v0.25.0 Inspector fixes E9/#7): the
	// nodes cache dropped two fields the UI re-anchor compares,
	// so a cold cache always swapped the selected object on the
	// first background refresh. v47 stores the thumbnail URL
	// (short-lived; replaced by the next live listing, never
	// trusted long-term). v48 stores the rename-proof stable
	// identity (domain.Node.StableID) so a cached listing can
	// still re-anchor a selection after a rename on another
	// computer. Defaults match "unknown": no thumbnail, no
	// stable ID — rows written before these columns existed
	// behave exactly as before (path fallback + fingerprint).
	`ALTER TABLE nodes ADD COLUMN thumb_url TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE nodes ADD COLUMN stable_id TEXT NOT NULL DEFAULT ''`,
	// v49–v52 (2026-11-30, v0.25.0分包修复轮): package_manifests
	// gains the bundle scope ("agent" whole-Agent export vs
	// "task" per-task export) so `list` can tell where a bundle
	// came from; pending_cleanups gains the retry discipline B9
	// was missing — attempts, next retry time and a max retention
	// after which an undeletable file is dropped (and logged)
	// instead of occupying a row forever.
	`ALTER TABLE package_manifests ADD COLUMN scope TEXT NOT NULL DEFAULT 'agent'`,
	`ALTER TABLE pending_cleanups ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE pending_cleanups ADD COLUMN next_retry_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE pending_cleanups ADD COLUMN expires_at TEXT NOT NULL DEFAULT ''`,
	// v53 (2026-11-30, v0.25.0 search S8): when a cached row was
	// last written (RFC 3339, UTC). The local index has no
	// freshness signal otherwise: a deleted or moved file stays
	// searchable until its old parent is re-browsed, and the UI
	// could never say how stale its "本地索引" results are.
	// Default '' (unknown): rows written before this column
	// existed simply report no update time.
	`ALTER TABLE nodes ADD COLUMN indexed_at TEXT NOT NULL DEFAULT ''`,
	// v54 (2026-11-30, v0.32.0 favorites): the local favorites
	// table. Favorites are a desktop-only feature (never synced):
	// one row per starred file, keyed by (mount_id, ref) so two
	// accounts on the same provider never share a star. path /
	// name are the display values at star time; ListFavorites
	// re-Stats each row and reports whether the file is still
	// there (see internal/app/favorites.go). ref is the
	// driver-native ref — a path for path-based providers, an
	// ID for ID-based ones — so a rename breaks path-based rows
	// (marked invalid) and leaves ID-based rows valid.
	`CREATE TABLE IF NOT EXISTS favorites (
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		path TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL DEFAULT '',
		is_dir INTEGER NOT NULL DEFAULT 0,
		added_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, ref)
	)`,
	// v55 (2026-11-30, v0.32.0 recents): the local "recently
	// used" table, same desktop-only discipline as favorites.
	// One row per file the user personally opened / previewed /
	// uploaded / downloaded / renamed (upsert on last_opened_at);
	// sync runs never write here. kind names the action
	// ("open" / "preview" / "upload" / "download" / "rename").
	// ListRecents takes the newest 50 by last_opened_at and
	// re-Stats each row like favorites do.
	`CREATE TABLE IF NOT EXISTS recents (
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT 'open',
		size INTEGER NOT NULL DEFAULT -1,
		is_dir INTEGER NOT NULL DEFAULT 0,
		last_opened_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, ref)
	)`,
	// v56 (2026-12-01, v0.43.0 browse state): one row per mount
	// remembering the last browsed directory (the crumb ref
	// verbatim — a folder ID on Google Drive / OneDrive, a path
	// everywhere else — plus the display path for rebuilding
	// the crumbs). Desktop-only, never synced; the row is
	// written on every navigation and deleted when the mount
	// is removed (see cache.DeleteMount) or when the directory
	// is provably gone (see internal/app/browse_state.go).
	// The root needs no row: no row means "open at the root".
	`CREATE TABLE IF NOT EXISTS browse_state (
		mount_id TEXT PRIMARY KEY,
		ref TEXT NOT NULL,
		path TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`,
	// v57 (2026-12-01, v0.53.0 transfer display name): the file
	// name shown in the transfer dock, so rows read as names
	// instead of IDs / paths (see domain.Transfer.DisplayName).
	// Old rows keep "" and the UI falls back to the ref.
	`ALTER TABLE transfers ADD COLUMN display_name TEXT NOT NULL DEFAULT ''`,
	// v58 (2026-12-02, v0.60.0 built-in player): playback
	// progress for resume (see internal/player/progress.go).
	// One row per (mount, ref): position/duration in
	// milliseconds, size + mtime the resume-validity check
	// (a changed file discards the row), dir_ref the folder
	// the file was played from so "继续观看" can rebuild its
	// playlist. A row whose position reaches >=95% of the
	// duration is deleted as watched-through.
	`CREATE TABLE IF NOT EXISTS playback_progress (
		mount_id TEXT NOT NULL, ref TEXT NOT NULL,
		position_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT -1, mtime TEXT NOT NULL DEFAULT '',
		dir_ref TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, ref)
	)`,
	// v59 (transfer daily stats): completed-transfer bytes
	// bucketed by LOCAL date + kind, so the transfer dock can
	// show 本日 / 本周 totals without scanning the transfers
	// table (which never sees sync-runner copies — see
	// docs/transfer-stats.md for the full definition).
	`CREATE TABLE IF NOT EXISTS transfer_daily_stats (
		day TEXT NOT NULL, kind TEXT NOT NULL, bytes INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (day, kind)
	)`,
	// v60 (v0.69.0 GPG 内置私钥): imported OpenPGP private keys.
	// key_ciphertext is the serialized private-key entity encrypted
	// with the master.key SecretsStore (AES-256-GCM) — never
	// plaintext key material, and the key passphrase is never
	// stored anywhere. id is the primary-key fingerprint (hex,
	// uppercase); subkey_ids is a JSON array of subkey key IDs
	// (hex) for recipient matching. created_at/expires_at/
	// last_used_at are Unix seconds (0 = unknown/none).
	`CREATE TABLE IF NOT EXISTS gpg_keys (
		id TEXT PRIMARY KEY,
		label TEXT NOT NULL DEFAULT '',
		fingerprint TEXT NOT NULL UNIQUE,
		user_id TEXT NOT NULL DEFAULT '',
		subkey_ids TEXT NOT NULL DEFAULT '[]',
		created_at INTEGER NOT NULL DEFAULT 0,
		expires_at INTEGER NOT NULL DEFAULT 0,
		has_passphrase INTEGER NOT NULL DEFAULT 0,
		is_default INTEGER NOT NULL DEFAULT 0,
		revoked INTEGER NOT NULL DEFAULT 0,
		last_used_at INTEGER NOT NULL DEFAULT 0,
		key_ciphertext BLOB NOT NULL,
		imported_at TEXT NOT NULL
	)`,
	// v61 (v0.69.0 GPG 解密下载): which imported key a download
	// transfer decrypts with (gpg_keys.id; '' = plain download or
	// symmetric-passphrase decrypt, whose passphrase lives only in
	// memory and is never persisted).
	`ALTER TABLE transfers ADD COLUMN gpg_key_id TEXT NOT NULL DEFAULT ''`,
	// v62 (v0.70.0 端到端加密保险库): registered vaults — mount +
	// folder path only, never key material (the master key lives
	// wrapped in the vault's zy-vault.json on the cloud and in
	// memory while unlocked). created_at is Unix seconds.
	`CREATE TABLE IF NOT EXISTS vaults (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		created_at INTEGER NOT NULL DEFAULT 0
	)`,
	// v63–v65 (v0.72.10 backend-fields display): the three Node
	// fields added for display — webUrl (Google Drive /
	// OneDrive web page), sharedReadOnly and notDownloadable
	// (Dropbox) — join the nodes cache like storageClass did
	// in v30, so a cached listing keeps its badges and web
	// link until the live refresh. Defaults match "unknown".
	// Vault rows never carry these (nodes_vault payload has no
	// such fields), so nothing about a vault leaks here.
	`ALTER TABLE nodes ADD COLUMN web_url TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE nodes ADD COLUMN shared_read_only INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE nodes ADD COLUMN not_downloadable INTEGER NOT NULL DEFAULT 0`,
	// v66 (v0.72.24 图床链接记录): every direct link the 图床
	// page or the file-list right-click menu mints, kept locally
	// so the user can find, re-copy or revoke it later. One row
	// per (mount, ref): re-minting the same file refreshes the
	// row instead of piling up duplicates. mount_name is a
	// snapshot so history still reads after the mount is
	// removed. revoked marks rows whose share was revoked here;
	// the row stays as history. Desktop-only, never synced.
	`CREATE TABLE IF NOT EXISTS image_host_links (
		id TEXT PRIMARY KEY,
		mount_id TEXT NOT NULL,
		mount_name TEXT NOT NULL DEFAULT '',
		ref TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT -1,
		direct_url TEXT NOT NULL,
		share_url TEXT NOT NULL DEFAULT '',
		revoked INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		UNIQUE (mount_id, ref)
	)`,
	// v67–v68 (v0.72.26 图床有效期): the lifetime chosen at
	// upload (days, 0 = never expires) and the resulting
	// expiry moment (RFC3339, '' = none), so history can say
	// when a hosted image will disappear. S3/R2 expiry is a
	// bucket lifecycle rule; the recorded moment is the
	// upload time + days (deletion may lag a little).
	`ALTER TABLE image_host_links ADD COLUMN expire_days INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE image_host_links ADD COLUMN expires_at TEXT NOT NULL DEFAULT ''`,
	// v69 (v0.72.39 常驻面板): persisted run detail — the full
	// JobProgress JSON (phase/counts/log/summary) per run, so a
	// job card's panel can show the last (or any) run after the
	// app/Agent restarts, not only while it is live in memory.
	`CREATE TABLE IF NOT EXISTS run_details (
		run_id TEXT PRIMARY KEY,
		job_id TEXT NOT NULL,
		progress_json TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	// v70 (v0.72.39 扫描快照复用): last scan snapshot + plan per
	// job with fingerprint + outcome, so restarting a stopped
	// task skips the full rescan (v0.72.50: unfinished rounds
	// never expire; completion deletes the row).
	`CREATE TABLE IF NOT EXISTS sync_snapshots (
		job_id TEXT PRIMARY KEY,
		fingerprint TEXT NOT NULL,
		plan_json TEXT NOT NULL,
		src_json TEXT NOT NULL DEFAULT '',
		dst_json TEXT NOT NULL DEFAULT '',
		scanned_at TEXT NOT NULL,
		outcome TEXT NOT NULL DEFAULT ''
	)`,
	// v71 (v0.72.39): plan items already completed against the
	// stored snapshot, filtered out when the plan is reused.
	`CREATE TABLE IF NOT EXISTS sync_snapshot_done (
		job_id TEXT NOT NULL,
		path TEXT NOT NULL,
		action TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (job_id, path, action, size)
	)`,
	// v72 (v0.72.51 增量同步): baseline of the last COMPLETED
	// round (source listing + post-round target listing), kept
	// apart from sync_snapshots so a preview or an unfinished
	// round never advances it. 增量同步 rescans only the source
	// and diffs against this baseline.
	`CREATE TABLE IF NOT EXISTS sync_incremental_baselines (
		job_id TEXT PRIMARY KEY,
		fingerprint TEXT NOT NULL,
		src_json TEXT NOT NULL DEFAULT '',
		dst_json TEXT NOT NULL DEFAULT '',
		scanned_at TEXT NOT NULL
	)`,
	// v73 (v0.72.57 持续同步): per-job continuous-sync switch.
	`ALTER TABLE sync_jobs ADD COLUMN continuous INTEGER NOT NULL DEFAULT 0`,
	// v74 (v0.72.57 持续同步): persisted change cursor + watcher
	// status per job, so a restart resumes watching where it
	// left off instead of replaying or missing changes.
	`CREATE TABLE IF NOT EXISTS sync_watch_state (
		job_id TEXT PRIMARY KEY,
		src_mount TEXT NOT NULL DEFAULT '',
		cursor TEXT NOT NULL DEFAULT '',
		pending INTEGER NOT NULL DEFAULT 0,
		last_check_at TEXT,
		last_error TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`,
	// v75 (v0.72.61): last successful run stamp for the
	// task list/detail ("上次成功"), corrected from the
	// executor's run records.
	`ALTER TABLE sync_jobs ADD COLUMN last_success_at TEXT`,
	// v76 (v0.72.68 不落盘流式传输): per-job no-spool switch.
	`ALTER TABLE sync_jobs ADD COLUMN no_spool INTEGER NOT NULL DEFAULT 0`,
	// v77 (v0.72.73 三大盘免重扫增量): the source change cursor
	// captured BEFORE this round's source scan, carried on the
	// snapshot so completing the round can bind it to the
	// baseline it promotes. Empty = no cursor (non-Delta source
	// or capture failed) — incremental falls back to rescanning
	// the source and captures one then.
	`ALTER TABLE sync_snapshots ADD COLUMN delta_cursor TEXT NOT NULL DEFAULT ''`,
	// v78 (v0.72.73): the baseline's change cursor — the single
	// cursor both manual 增量同步 and the continuous watcher
	// read from. Only an incremental/full round completing
	// advances it (via the snapshot it promotes), so a change
	// can never be consumed by the watcher before a plan has
	// actually covered it.
	`ALTER TABLE sync_incremental_baselines ADD COLUMN delta_cursor TEXT NOT NULL DEFAULT ''`,
	// v79 (v0.73.0, File Provider 第一版): FP domain/item
	// metadata, the change-feed log with per-consumer offsets,
	// discoverer cursors and staging-task registry. One
	// migration creates all FP tables (plan §3); a multi-
	// statement string is fine here because the sqlite driver
	// executes the whole batch in the migration transaction.
	`CREATE TABLE IF NOT EXISTS fp_domains (
		domain_id TEXT PRIMARY KEY,
		mount_id TEXT NOT NULL,
		display_name TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'off',
		token TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_fp_domains_mount ON fp_domains(mount_id);
	CREATE TABLE IF NOT EXISTS fp_items (
		domain_id TEXT NOT NULL,
		item_id TEXT NOT NULL,
		parent_id TEXT NOT NULL DEFAULT '',
		stable_id TEXT NOT NULL DEFAULT '',
		ref TEXT NOT NULL DEFAULT '',
		parent_ref TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL DEFAULT '',
		is_dir INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT -1,
		mod_time TEXT NOT NULL DEFAULT '',
		hash TEXT NOT NULL DEFAULT '',
		hash_kind TEXT NOT NULL DEFAULT '',
		mime TEXT NOT NULL DEFAULT '',
		version TEXT NOT NULL DEFAULT '',
		base_version TEXT NOT NULL DEFAULT '',
		base_hash TEXT NOT NULL DEFAULT '',
		known_scope TEXT NOT NULL DEFAULT 'enumerated',
		deleted INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (domain_id, item_id)
	);
	CREATE INDEX IF NOT EXISTS idx_fp_items_parent ON fp_items(domain_id, parent_id);
	CREATE INDEX IF NOT EXISTS idx_fp_items_stable ON fp_items(domain_id, stable_id);
	CREATE INDEX IF NOT EXISTS idx_fp_items_ref ON fp_items(domain_id, ref);
	CREATE TABLE IF NOT EXISTS change_log (
		mount_id TEXT NOT NULL,
		seq INTEGER NOT NULL,
		item_id TEXT NOT NULL DEFAULT '',
		ref TEXT NOT NULL DEFAULT '',
		parent_ref TEXT NOT NULL DEFAULT '',
		stable_id TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		is_dir INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT -1,
		mod_time TEXT NOT NULL DEFAULT '',
		hash TEXT NOT NULL DEFAULT '',
		hash_kind TEXT NOT NULL DEFAULT '',
		mime TEXT NOT NULL DEFAULT '',
		version TEXT NOT NULL DEFAULT '',
		origin TEXT NOT NULL DEFAULT 'remote',
		created_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, seq)
	);
	CREATE TABLE IF NOT EXISTS change_consumers (
		mount_id TEXT NOT NULL,
		consumer_id TEXT NOT NULL,
		offset_seq INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, consumer_id)
	);
	CREATE TABLE IF NOT EXISTS change_feed_state (
		mount_id TEXT PRIMARY KEY,
		cursor TEXT NOT NULL DEFAULT '',
		last_ok_at TEXT NOT NULL DEFAULT '',
		last_err TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS fp_staging (
		task_id TEXT PRIMARY KEY,
		domain_id TEXT NOT NULL,
		item_id TEXT NOT NULL DEFAULT '',
		direction TEXT NOT NULL,
		staging_path TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'running',
		bytes_total INTEGER NOT NULL DEFAULT -1,
		bytes_done INTEGER NOT NULL DEFAULT 0,
		idempotency_key TEXT NOT NULL DEFAULT '',
		error_code TEXT NOT NULL DEFAULT '',
		error_message TEXT NOT NULL DEFAULT '',
		skipped INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_fp_staging_idem
		ON fp_staging(domain_id, idempotency_key) WHERE idempotency_key <> ''`,
	// v80 (同步任务上传/下载并发分别设置): per-job upload /
	// download concurrency caps; 0 = follow the global
	// Settings sync concurrency.
	`ALTER TABLE sync_jobs ADD COLUMN upload_concurrency INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE sync_jobs ADD COLUMN download_concurrency INTEGER NOT NULL DEFAULT 0`,
	// v81 (v0.73.0, Finder 挂载目录元数据缓存): one row per
	// folder whose complete children listing is cached
	// locally in fp_items (parent_id = '' is the root).
	// Enumeration serves the cached listing immediately
	// (stale-while-revalidate); stale=1 means a change-feed
	// entry touched this folder and a refresh is owed.
	// File contents are never cached by this table.
	`CREATE TABLE IF NOT EXISTS fp_dir_cache (
		domain_id TEXT NOT NULL,
		parent_id TEXT NOT NULL DEFAULT '',
		parent_ref TEXT NOT NULL DEFAULT '',
		item_count INTEGER NOT NULL DEFAULT 0,
		stale INTEGER NOT NULL DEFAULT 0,
		cached_at TEXT NOT NULL,
		PRIMARY KEY (domain_id, parent_id)
	)`,
	// v82 (v0.73.9, FUSE 挂载移除): the FUSE write-back cache
	// manifest is gone with internal/mount; File Provider is
	// the only mount form. The on-disk cache directory is left
	// untouched (user data, not ours to delete).
	`DROP TABLE IF EXISTS mount_cache`,
	// v83 (画廊页): gallery sources the user picked (a whole
	// mount or one folder, recursive), the local media index
	// built by scanning them, and per-folder listing
	// fingerprints so a rescan only rewrites folders whose
	// listing actually changed. Vaults never appear here:
	// gallery sources are plain mounts only (plaintext must
	// not leave the vault). Removing a source deletes its
	// index rows only — cloud files are never touched.
	`CREATE TABLE IF NOT EXISTS gallery_sources (
		id TEXT PRIMARY KEY,
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL DEFAULT '',
		path TEXT NOT NULL DEFAULT '/',
		enabled INTEGER NOT NULL DEFAULT 1,
		item_count INTEGER NOT NULL DEFAULT 0,
		last_scan_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		UNIQUE (mount_id, ref)
	);
	CREATE TABLE IF NOT EXISTS gallery_items (
		source_id TEXT NOT NULL,
		mount_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		path TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT -1,
		mod_time TEXT NOT NULL DEFAULT '',
		width INTEGER NOT NULL DEFAULT 0,
		height INTEGER NOT NULL DEFAULT 0,
		duration_sec REAL NOT NULL DEFAULT 0,
		thumb_url TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (source_id, ref)
	);
	CREATE INDEX IF NOT EXISTS idx_gallery_items_mod
		ON gallery_items (mod_time DESC);
	CREATE TABLE IF NOT EXISTS gallery_dirs (
		source_id TEXT NOT NULL,
		dir_ref TEXT NOT NULL DEFAULT '',
		fingerprint TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (source_id, dir_ref)
	)`,
	// v84 (画廊真增量): per-source change-feed cursor +
	// last-full-scan stamp + last scan mode, item stable IDs
	// (rename-proof identity for delta matching), and folder
	// display paths (a folder rename reported by the feed
	// rewrites item paths by prefix). Sources without a
	// cursor (pre-v84 rows, non-delta drives) keep the
	// fingerprint full scan; the first full scan after this
	// migration captures a cursor where the drive has one.
	`ALTER TABLE gallery_sources ADD COLUMN delta_cursor TEXT NOT NULL DEFAULT '';
	ALTER TABLE gallery_sources ADD COLUMN last_full_scan_at TEXT NOT NULL DEFAULT '';
	ALTER TABLE gallery_sources ADD COLUMN last_scan_mode TEXT NOT NULL DEFAULT '';
	ALTER TABLE gallery_items ADD COLUMN stable_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE gallery_dirs ADD COLUMN path TEXT NOT NULL DEFAULT ''`,
	// v85 (后台目录获取进度续跑): the prefetch queue and
	// per-domain round state persist, so quitting / a helper
	// restart / a battery pause resumes the round where it
	// stopped instead of re-walking fetched folders, and
	// Settings can show round progress + pause reason from
	// another process. kind separates frontier (never
	// cached) from refresh (stale/TTL-expired).
	`CREATE TABLE IF NOT EXISTS fp_prefetch_state (
		domain_id TEXT PRIMARY KEY,
		round INTEGER NOT NULL DEFAULT 0,
		active INTEGER NOT NULL DEFAULT 0,
		done_dirs INTEGER NOT NULL DEFAULT 0,
		round_started_at TEXT NOT NULL DEFAULT '',
		last_completed_at TEXT NOT NULL DEFAULT '',
		pause_reason TEXT NOT NULL DEFAULT '',
		pause_until TEXT NOT NULL DEFAULT '',
		mode TEXT NOT NULL DEFAULT '',
		calibrating INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS fp_prefetch_jobs (
		domain_id TEXT NOT NULL,
		parent_id TEXT NOT NULL DEFAULT '',
		prio INTEGER NOT NULL DEFAULT 2,
		depth INTEGER NOT NULL DEFAULT -1,
		kind TEXT NOT NULL DEFAULT 'frontier',
		seq INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (domain_id, parent_id)
	)`,
	// v86 (挂载审计 4-6): the weekly calibration clock gets
	// its own stamp (last_calibrated_at) so a small
	// change-driven round completing no longer resets it;
	// full_round marks a baseline/calibration/scan sweep —
	// only its completion stamps last_completed_at /
	// last_calibrated_at. failed_dirs counts folders parked
	// this round. fp_dir_cache.stale_gen increments on every
	// stale mark so a refresh that listed before the mark
	// cannot clear it with its older snapshot.
	// fp_prefetch_jobs.fail_count/failed_at park a poison
	// folder (no permission / huge) after bounded retries
	// instead of starving the whole drive; it is retried
	// after a cooldown, not in a hot loop.
	`ALTER TABLE fp_prefetch_state ADD COLUMN last_calibrated_at TEXT NOT NULL DEFAULT '';
	ALTER TABLE fp_prefetch_state ADD COLUMN full_round INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE fp_prefetch_state ADD COLUMN failed_dirs INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE fp_dir_cache ADD COLUMN stale_gen INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE fp_prefetch_jobs ADD COLUMN fail_count INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE fp_prefetch_jobs ADD COLUMN failed_at TEXT NOT NULL DEFAULT ''`,
	// v87 （上传秒传）: transfers.instant marks an upload the
	// executor skipped because the destination already held
	// the same content (same size + matching hash) at the
	// target path — see domain.Transfer.Instant. Old rows
	// keep 0 (really transferred / unknown).
	`ALTER TABLE transfers ADD COLUMN instant INTEGER NOT NULL DEFAULT 0`,
}

// Migrate applies pending migrations in a transaction per migration.
func (db *DB) Migrate() error {
	if _, err := db.SQL.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("cache: migrate bootstrap: %w", err)
	}
	for i, m := range migrations {
		version := i + 1
		var exists int
		err := db.SQL.QueryRow(
			`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("cache: migrate check v%d: %w", version, err)
		}
		if exists > 0 {
			continue
		}
		tx, err := db.SQL.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(m); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("cache: migrate v%d: %w", version, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			version, time.Now().UTC().Format(time.RFC3339)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("cache: migrate record v%d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("cache: migrate commit v%d: %w", version, err)
		}
	}
	return nil
}

// SchemaVersion returns the highest applied migration version.
func (db *DB) SchemaVersion() (int, error) {
	var v sql.NullInt64
	err := db.SQL.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if err != nil {
		return 0, err
	}
	return int(v.Int64), nil
}
