// SPDX-License-Identifier: MPL-2.0
package domain

import "time"

// TransferKind is what a Transfer moves.
type TransferKind string

const (
	TransferUpload   TransferKind = "upload"
	TransferDownload TransferKind = "download"
	TransferCopy     TransferKind = "copy" // cross-cloud copy, streamed, never staged on disk
)

// TransferStatus is persisted to SQLite so a killed process can resume
// or clearly mark the transfer interrupted — never pretend it is running.
type TransferStatus string

const (
	TransferQueued      TransferStatus = "queued"
	TransferRunning     TransferStatus = "running"
	TransferPaused      TransferStatus = "paused"
	TransferCompleted   TransferStatus = "completed"
	TransferFailed      TransferStatus = "failed"
	TransferCancelled   TransferStatus = "cancelled"
	TransferInterrupted TransferStatus = "interrupted"
)

// Transfer is one one-off move: an upload, a download or a cross-cloud
// copy. Sync jobs decompose their plans into Transfers, so pause, speed
// limit, retry and progress exist in exactly one implementation.
type Transfer struct {
	ID       string       `json:"id"`
	Kind     TransferKind `json:"kind"`
	JobID    string       `json:"jobId,omitempty"` // owning SyncJob, if any
	RunID    string       `json:"runId,omitempty"`
	SrcMount string       `json:"srcMount"`
	SrcRef   string       `json:"srcRef"`
	DstMount string       `json:"dstMount"`
	DstRef   string       `json:"dstRef"`
	// DisplayName is the human-readable row title shown in the
	// transfer dock (v0.53.0): the file name, not an ID or a
	// path. Set at creation time from the source node name
	// (batch entries) or the local path basename (uploads);
	// old rows have "" and the UI falls back to the ref.
	// Persisted (transfers.display_name, migration v57).
	DisplayName string         `json:"displayName,omitempty"`
	Size        int64          `json:"size"`
	Done        int64          `json:"done"`
	Status      TransferStatus `json:"status"`
	SpeedBps    int64          `json:"speedBps"`
	Retries     int            `json:"retries"`
	Error       string         `json:"error,omitempty"`
	// SessionID references a resumable upload session persisted by the
	// transfer engine, so an interrupted upload continues, not restarts.
	SessionID string `json:"sessionId,omitempty"`
	// DeleteSource marks a cross-cloud copy as a move (v0.10.0):
	// executeCopy deletes the source file after the upload
	// succeeded, and only then. A failed copy never deletes
	// anything — the source stays put, and a retry re-copies
	// first. Persisted (transfers.delete_source, migration v23)
	// so a move survives a restart mid-queue.
	DeleteSource bool `json:"deleteSource,omitempty"`
	// Resumable-upload progress (v0.23.0): how far the last
	// attempt got in whole parts, and whether it resumed from a
	// persisted session instead of restarting. DoneParts is the
	// number of parts the server has confirmed, TotalParts the
	// number of parts the file splits into, PartSize the chunk
	// size the session was created with; ResumedBytes is the
	// confirmed byte count at the start of the latest attempt
	// (the ResumeState return value), Resumed whether any
	// attempt resumed at all. All five are display-only
	// bookkeeping — the driver session in upload_sessions is
	// the source of truth for what resumes, never these fields.
	// Persisted (transfers.done_parts / total_parts /
	// part_size / resumed_bytes / resumed, migrations
	// v40–v44). Zero / false means "unknown, not resumed":
	// the UI renders nothing for them, it never derives a
	// number from size/partSize.
	DoneParts    int   `json:"doneParts,omitempty"`
	TotalParts   int   `json:"totalParts,omitempty"`
	PartSize     int64 `json:"partSize,omitempty"`
	ResumedBytes int64 `json:"resumedBytes,omitempty"`
	Resumed      bool  `json:"resumed,omitempty"`
	// GPGKeyID, when non-empty, marks a download that decrypts
	// with the imported OpenPGP private key of this ID
	// (gpg_keys.id, the key fingerprint) while streaming
	// (v0.69.0). Persisted (transfers.gpg_key_id, migration
	// v61) so a queued decrypt survives a restart — the key
	// itself must be unlocked again after a restart, the
	// executor says so in human words. Symmetric-passphrase
	// decrypts leave this empty: that passphrase lives only in
	// process memory, never in this record.
	GPGKeyID string `json:"gpgKeyId,omitempty"`
	// Instant marks an upload that never moved bytes: the
	// destination already held a file at the target path with
	// the same size and a matching content hash, so the
	// executor skipped the transfer (秒传). It completes like
	// a normal upload, but the dock counts it separately
	// (已上传 vs 秒传） and the daily-stats ledger never counts
	// its bytes — nothing crossed the wire. Persisted
	// (transfers.instant, migration v87) so the finished row
	// keeps saying 秒传 after a restart. Cleared on Requeue:
	// a retry re-checks and may really upload.
	Instant   bool      `json:"instant,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// TransferStats is the 本日 / 本周 completed-transfer totals shown
// in the transfer dock. The full counting definition lives in
// docs/transfer-stats.md; the short version:
//   - Only bytes of transfers that COMPLETED are counted, at their
//     full file size, attributed to the day they completed —
//     failed / cancelled / interrupted attempts contribute
//     nothing, even for bytes that crossed the wire before the
//     failure.
//   - "本日" is the local calendar day (00:00–24:00 machine-local
//     time); "本周" is the local week starting Monday 00:00.
//   - Upload / download / copy are counted separately. A sync
//     copy counts as upload (local → cloud), download (cloud →
//     local) or copy (cloud → cloud) by the job's sides.
//
// DayStart / WeekStart are the period boundaries in local time,
// so the UI can show the exact range instead of guessing.
type TransferStats struct {
	DayStart      time.Time `json:"dayStart"`
	WeekStart     time.Time `json:"weekStart"`
	TodayUpload   int64     `json:"todayUpload"`
	TodayDownload int64     `json:"todayDownload"`
	TodayCopy     int64     `json:"todayCopy"`
	WeekUpload    int64     `json:"weekUpload"`
	WeekDownload  int64     `json:"weekDownload"`
	WeekCopy      int64     `json:"weekCopy"`
}
