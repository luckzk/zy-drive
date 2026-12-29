// SPDX-License-Identifier: MPL-2.0
// Package fileops is the unified file-operation service
// layer (v0.73.0, architecture §3.4): list / stat / download /
// upload-with-conflict-rules / mkdir / rename / delete over
// the storage.Provider interface. The File Provider API is
// its first consumer; extracting the existing UI binds and
// sync engine onto it is tracked debt (plan §1.3 allows the
// first version to ship with fpapi on fileops while binds
// keep their paths — the WP-14 conclusion must say so).
package fileops

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// ProviderFor resolves a mount's live provider.
type ProviderFor func(mountID string) (storage.Provider, error)

// Service is the fileops entry point.
type Service struct {
	ProviderFor ProviderFor
	// Limiter, when set, wraps download/upload byte streams
	// (transfer.Limiter in the app). Nil = unlimited.
	Limiter func(r io.Reader) io.Reader
}

func New(pf ProviderFor) *Service { return &Service{ProviderFor: pf} }

func (s *Service) provider(mountID string) (storage.Provider, error) {
	return s.ProviderFor(mountID)
}

// List returns direct children of ref.
func (s *Service) List(ctx context.Context, mountID, ref string) ([]domain.Node, error) {
	p, err := s.provider(mountID)
	if err != nil {
		return nil, err
	}
	return p.List(ctx, ref)
}

// Stat returns one node.
func (s *Service) Stat(ctx context.Context, mountID, ref string) (domain.Node, error) {
	p, err := s.provider(mountID)
	if err != nil {
		return domain.Node{}, err
	}
	return p.Stat(ctx, ref)
}

// DownloadTiming is the per-segment latency of one
// Download, for [fp-fetch] diagnosis: small files are all
// latency, and the segments say whose — Stat (metadata
// round-trip), Open (download-address fetch + connect +
// response headers), FirstByte (open → first body byte).
type DownloadTiming struct {
	Stat      time.Duration
	Open      time.Duration
	FirstByte time.Duration // from Download start; 0 = no byte read
	Total     time.Duration
}

// ErrVersionMismatch reports that the downloaded bytes
// could not be proven to be the same version as the Stat
// node returned alongside them (the cloud copy changed
// while Stat and OpenRead raced), even after one
// re-download. Callers must discard the staging file and
// must not record the node's version/hash as the
// materialisation base for those bytes.
var ErrVersionMismatch = errors.New("fileops: 文件在下载期间被云端修改，下载到的内容与版本信息对不上，请重试")

// Download streams ref into w, reporting progress. The
// caller owns w (staging file); bytes never pass through
// the extension process (architecture §2.3).
//
// Stat and OpenRead run in parallel: serially they were two
// cloud round-trips before the first byte (OneDrive: Graph
// item + downloadUrl item + content GET; Drive: getFile
// twice over), which is the whole wait for a small file
// (2026-12-29 user report). The node is only needed at the
// end (base version/hash, empty-body guard), so bytes flow
// while Stat is still in flight. A Stat failure still fails
// the download — the caller discards the staging file —
// exactly as the serial version behaved.
//
// Parallel Stat/OpenRead can straddle a cloud edit: Stat
// names version N+1 while OpenRead still serves version N
// (or the reverse). Recording N+1 as the base for N's bytes
// would serve the stale copy from the content cache under
// the new fingerprint and let a later save hash-skip /
// conditional-write against a version the user never saw.
// So the bytes are verified against the node before
// success: by content hash when the provider reports a
// verifiable one, otherwise by a second Stat bracketing
// the read (any comparable field that moved means the read
// may have straddled the edit). A mismatch discards the
// bytes and re-downloads once; a second mismatch fails
// with ErrVersionMismatch instead of handing back
// unverified bytes with a fingerprint.
func (s *Service) Download(ctx context.Context, mountID, ref string, w io.Writer, progress func(done, total int64)) (node domain.Node, timing DownloadTiming, err error) {
	started := time.Now()
	defer func() { timing.Total = time.Since(started) }()
	p, err := s.provider(mountID)
	if err != nil {
		return domain.Node{}, timing, err
	}
	for attempt := 0; ; attempt++ {
		var done int64
		node, done, err = s.downloadOnce(ctx, p, ref, w, progress, started, &timing)
		if err != nil {
			return node, timing, err
		}
		mismatch, verr := verifyDownloaded(ctx, p, ref, w, node, done)
		if verr != nil {
			return domain.Node{}, timing, verr
		}
		if !mismatch {
			return node, timing, nil
		}
		if attempt >= 1 || !resetDownloadWriter(w) {
			return domain.Node{}, timing, ErrVersionMismatch
		}
		// Bytes discarded; progress restarts from zero on
		// the re-download, which the caller's task row
		// reflects honestly.
	}
}

// downloadOnce is one parallel Stat+OpenRead pass.
func (s *Service) downloadOnce(ctx context.Context, p storage.Provider, ref string, w io.Writer, progress func(done, total int64), started time.Time, timing *DownloadTiming) (node domain.Node, done int64, err error) {
	type statResult struct {
		node domain.Node
		err  error
		dur  time.Duration
	}
	statCh := make(chan statResult, 1)
	go func() {
		t0 := time.Now()
		n, serr := p.Stat(ctx, ref)
		statCh <- statResult{n, serr, time.Since(t0)}
	}()
	statDone := false
	// drainStat collects the Stat verdict exactly once;
	// error paths after it already landed must not block
	// waiting for a second result that never comes.
	drainStat := func() statResult {
		if statDone {
			return statResult{node: node, dur: timing.Stat}
		}
		sr := <-statCh
		statDone = true
		timing.Stat = sr.dur
		if sr.err == nil {
			node = sr.node
		}
		return sr
	}
	openStart := time.Now()
	rc, err := p.OpenRead(ctx, ref)
	timing.Open = time.Since(openStart)
	if err != nil {
		drainStat()
		return domain.Node{}, 0, err
	}
	defer func() { _ = rc.Close() }()
	var r io.Reader = rc
	if s.Limiter != nil {
		r = s.Limiter(r)
	}
	buf := make([]byte, 256*1024)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if timing.FirstByte == 0 {
				timing.FirstByte = time.Since(started)
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				drainStat()
				return node, done, werr
			}
			done += int64(n)
			if progress != nil {
				// Total is 0 until Stat lands; the caller's
				// task row already carries the enumerated
				// size, so progress stays honest.
				progress(done, node.Size)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			drainStat()
			return node, done, rerr
		}
		if !statDone {
			select {
			case sr := <-statCh:
				statDone = true
				timing.Stat = sr.dur
				if sr.err != nil {
					return domain.Node{}, done, sr.err
				}
				node = sr.node
			default:
			}
		}
	}
	if sr := drainStat(); sr.err != nil {
		return domain.Node{}, done, sr.err
	}
	return node, done, nil
}

// resetDownloadWriter truncates w for a re-download.
// Staging files (*os.File) and bytes.Buffer qualify; a
// writer that cannot be reset makes a mismatch fatal
// rather than appending the second copy to the first.
func resetDownloadWriter(w io.Writer) bool {
	if tw, ok := w.(interface {
		Truncate(int64) error
		Seek(int64, int) (int64, error)
	}); ok {
		if err := tw.Truncate(0); err != nil {
			return false
		}
		_, err := tw.Seek(0, io.SeekStart)
		return err == nil
	}
	if rw, ok := w.(interface{ Reset() }); ok {
		rw.Reset()
		return true
	}
	return false
}

// verifyDownloaded proves the bytes in w are node's
// version. mismatch=true means they provably are not (or
// may not be); a non-nil error means verification itself
// failed and the bytes are unverified either way.
func verifyDownloaded(ctx context.Context, p storage.Provider, ref string, w io.Writer, node domain.Node, done int64) (mismatch bool, err error) {
	native := strings.HasPrefix(node.Mime, "application/vnd.google-apps.") &&
		node.Mime != "application/vnd.google-apps.folder"
	if !native && node.Size > 0 && done != node.Size {
		// Truncated body or a version change mid-read:
		// either way the bytes are not node's version.
		// (Native exports legitimately differ in size.)
		return true, nil
	}
	if !native {
		if kind, ok := verifiableHashKind(node.Hash, node.HashKind); ok {
			if sum, herr := hashDownloaded(w, done, kind); herr == nil {
				return !strings.EqualFold(sum, node.Hash), nil
			}
			// Writer cannot be read back: fall through to
			// the bracketing Stat.
		}
	}
	// No verifiable content hash (version-only providers,
	// native exports, S3 multipart ETags): bracket the
	// read with a second Stat. If every comparable field
	// still agrees with the first Stat, the read did not
	// straddle an edit those fields can see.
	after, serr := p.Stat(ctx, ref)
	if serr != nil {
		return false, serr
	}
	if node.Version != "" && after.Version != "" && node.Version != after.Version {
		return true, nil
	}
	if node.Hash != "" && after.Hash != "" && !strings.EqualFold(node.Hash, after.Hash) {
		return true, nil
	}
	if !native && node.Size >= 0 && after.Size >= 0 && node.Size != after.Size {
		return true, nil
	}
	if !node.ModTime.IsZero() && !after.ModTime.IsZero() &&
		!node.ModTime.Equal(after.ModTime) {
		return true, nil
	}
	return false, nil
}

// verifiableHashKind maps a provider hash to an algorithm
// HashFile can recompute, but only when the value has the
// exact hex shape that algorithm produces — a hash in any
// other shape (base64, truncated, a mock's placeholder)
// is not evidence about the bytes and must not fail an
// otherwise good download. A single-part S3 ETag is the
// object's MD5; multipart ETags carry a "-N" suffix and
// are not verifiable this way.
func verifiableHashKind(hash, kind string) (string, bool) {
	kind = strings.ToLower(kind)
	if kind == "etag" {
		kind = "md5"
	}
	want := map[string]int{"md5": 32, "sha1": 40, "sha256": 64, "content_hash": 64}[kind]
	if want == 0 || len(hash) != want {
		return "", false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return "", false
		}
	}
	return kind, true
}

// hashDownloaded recomputes kind over the first done bytes
// written to w, when w can be read back (staging file via
// ReaderAt, in-memory buffer via Bytes).
func hashDownloaded(w io.Writer, done int64, kind string) (string, error) {
	if ra, ok := w.(io.ReaderAt); ok {
		return hashReader(io.NewSectionReader(ra, 0, done), kind)
	}
	if bw, ok := w.(interface{ Bytes() []byte }); ok {
		b := bw.Bytes()
		if int64(len(b)) > done {
			b = b[:done]
		}
		return hashReader(strings.NewReader(string(b)), kind)
	}
	return "", fmt.Errorf("fileops: download writer cannot be read back for hash verification")
}

// UploadOpts carries the conflict-rule inputs captured at
// materialisation time (plan §3.2).
type UploadOpts struct {
	// BaseVersion is the remote version when the local copy
	// was materialised; "" for a brand-new file.
	BaseVersion string
	// BaseHash is the trusted content hash at that moment;
	// hash-skip compares the staged file against this, not
	// against the current remote hash.
	BaseHash string
	// HashKind names BaseHash's algorithm (sha1 / md5).
	HashKind string
	// PreserveModTime is stamped on the remote file when the
	// driver supports it.
	PreserveModTime time.Time
	// Progress reports uploaded bytes (best effort: drivers
	// without progress hooks report completion only).
	Progress func(done, total int64)
	// ForceConflictCopy: the item row is already tombstoned
	// (the cloud copy was deleted and the change feed has
	// told Finder) but a local edit is being saved. The
	// edit must be preserved as a conflict copy, never
	// resurrected under the original name and never refused
	// as not-found. Content provably unchanged vs BaseHash
	// still skips: an untouched copy lets the delete stand.
	ForceConflictCopy bool
}

// UploadResult is the outcome of an upload.
type UploadResult struct {
	Node domain.Node
	// Skipped: content hash matched BaseHash, nothing sent.
	Skipped bool
	// RemoteChanged is set on a hash-skip when the remote
	// no longer matches the base the local bytes belong
	// to: nothing was uploaded (the local copy is
	// unchanged, so overwriting would destroy the newer
	// cloud version), but Node describes that newer cloud
	// version, NOT the local bytes. Callers must not
	// advance the materialisation base to Node or store
	// the local bytes in a cache under Node's fingerprint.
	RemoteChanged bool
	// ConflictCopy: the remote had changed; the local version
	// was uploaded under a conflict-copy name instead of
	// overwriting. Node is the conflict copy.
	ConflictCopy bool
}

// UploadFile uploads the staged local file at localPath to
// ref (full driver ref including the file name), applying
// the FP conflict rules (architecture §6.3/§6.4):
//
//  1. hash unchanged vs BaseHash → skip, no API call;
//  2. conditional write when the driver supports it and a
//     BaseVersion exists — precondition failure becomes a
//     conflict copy, never an overwrite;
//  3. otherwise Stat+hash comparison: remote changed since
//     materialisation → conflict copy; unchanged → upload;
//  4. brand-new file (no base) → plain upload (resumable
//     when the driver supports it).
//
// Local-vs-cloud mtime is never compared (conflict.go rule).
func (s *Service) UploadFile(ctx context.Context, mountID, ref, localPath string, size int64, opts UploadOpts) (UploadResult, error) {
	p, err := s.provider(mountID)
	if err != nil {
		return UploadResult{}, err
	}
	if !opts.PreserveModTime.IsZero() {
		ctx = storage.WithUploadModTime(ctx, opts.PreserveModTime)
	}

	// 1. Hash skip.
	if opts.BaseHash != "" && opts.HashKind != "" {
		localHash, herr := HashFile(localPath, opts.HashKind)
		if herr == nil && strings.EqualFold(localHash, opts.BaseHash) {
			node, serr := p.Stat(ctx, ref)
			if serr != nil {
				if !IsNotFound(serr) {
					// Transient Stat failure (429/5xx/auth):
					// content is unchanged locally, so there
					// is nothing to upload — falling through
					// would re-upload stale bytes over a
					// possibly-changed remote (2026-12-25
					// audit). Fail retryable instead.
					return UploadResult{}, serr
				}
				if opts.ForceConflictCopy {
					// Tombstoned remotely and the local
					// content is provably unchanged: no
					// edit to preserve, the delete stands.
					return UploadResult{Skipped: true}, nil
				}
				// Remote vanished but content unchanged:
				// fall through; the base comparison below
				// conflict-copies rather than resurrecting.
				goto upload
			}
			changed := (opts.BaseVersion != "" && node.Version != "" &&
				node.Version != opts.BaseVersion) ||
				(node.Hash != "" && !strings.EqualFold(node.Hash, opts.BaseHash)) ||
				(node.Size > 0 && size > 0 && node.Size != size)
			return UploadResult{Node: node, Skipped: true, RemoteChanged: changed}, nil
		}
	}

upload:
	if opts.ForceConflictCopy {
		// Content changed (or cannot be proven unchanged):
		// preserve it as a conflict copy whatever the remote
		// holds now — gone, restored, or recreated. A plain
		// or conditional write would resurrect the original
		// name over the delete the user already saw.
		return s.uploadConflictCopy(ctx, p, ref, localPath, size, opts)
	}
	open := func() (*os.File, error) { return os.Open(localPath) }

	// 2. Conditional write.
	if opts.BaseVersion != "" && p.Caps().SupportsConditionalWrite {
		if cu, ok := p.(storage.ConditionalUploader); ok {
			f, err := open()
			if err != nil {
				return UploadResult{}, err
			}
			node, uerr := cu.UploadConditional(ctx, ref,
				newCountingReader(s.limit(f), size, opts.Progress), size, opts.BaseVersion)
			_ = f.Close()
			if uerr == nil {
				if opts.Progress != nil {
					opts.Progress(size, size)
				}
				return UploadResult{Node: node}, nil
			}
			if errors.Is(uerr, storage.ErrConflict) {
				return s.uploadConflictCopy(ctx, p, ref, localPath, size, opts)
			}
			if IsNotFound(uerr) {
				// The conditional target vanished remotely
				// (OneDrive resolves the path before the
				// If-Match PUT and 404s): same rule as the
				// Stat branch below — conflict copy in
				// place, never a silent resurrection under
				// the original name or a bare not-found
				// failure (2026-12-19 audit).
				return s.uploadConflictCopy(ctx, p, ref, localPath, size, opts)
			}
			if !errors.Is(uerr, storage.ErrNotImplemented) {
				return UploadResult{}, uerr
			}
			// Driver cannot precondition this upload (e.g.
			// OneDrive session upload): fall through to the
			// Stat+hash comparison below. The staged file
			// was not consumed on this path by contract —
			// drivers return ErrNotImplemented before
			// reading the body.
		}
	}

	// 3. Stat+hash fallback when we have a base to compare.
	if opts.BaseVersion != "" || opts.BaseHash != "" {
		remote, serr := p.Stat(ctx, ref)
		if serr == nil {
			changed := false
			if opts.BaseVersion != "" && remote.Version != "" &&
				remote.Version != opts.BaseVersion {
				changed = true
			}
			if opts.BaseHash != "" && remote.Hash != "" &&
				!strings.EqualFold(remote.Hash, opts.BaseHash) {
				changed = true
			}
			if changed {
				return s.uploadConflictCopy(ctx, p, ref, localPath, size, opts)
			}
		} else if IsNotFound(serr) {
			// Remote deleted while editing locally: keep the
			// local version as a conflict copy in place
			// (plan §10 matrix), do not silently resurrect
			// under the original name. Applies with a
			// version-only base too — the conditional path
			// already conflict-copies on not-found.
			return s.uploadConflictCopy(ctx, p, ref, localPath, size, opts)
		} else {
			// Stat failed transiently: the remote may have
			// changed since materialisation and we cannot
			// tell. Falling through to a plain upload would
			// silently overwrite that change (2026-12-25
			// audit). Fail; the system retries the save.
			return UploadResult{}, serr
		}
	}

	// 4. Plain / resumable upload.
	node, err := s.uploadPlain(ctx, p, ref, localPath, size, opts)
	if err != nil {
		return UploadResult{}, err
	}
	return UploadResult{Node: node}, nil
}

// countingReader reports upload progress as the driver
// pulls bytes. No driver interface carries a progress
// callback, so without this the FP task's bytesDone stayed
// 0 for the whole upload: the extension's 300s no-progress
// guard killed every save taking over 5 minutes and the
// daemon's 10-minute stall watchdog cancelled the rest —
// large-file saves through the mount could never succeed
// (2026-12-25 audit). Reports are throttled (256 KiB or
// 5s) because the FP callback writes the task row.
type countingReader struct {
	r        io.Reader
	total    int64
	progress func(done, total int64)
	done     int64
	reported int64
	lastAt   time.Time
}

func newCountingReader(r io.Reader, total int64, progress func(done, total int64)) io.Reader {
	if progress == nil {
		return r
	}
	return &countingReader{r: r, total: total, progress: progress, lastAt: time.Now()}
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if n > 0 {
		c.done += int64(n)
		c.maybeReport()
	}
	return n, err
}

func (c *countingReader) maybeReport() {
	now := time.Now()
	if c.done-c.reported < 256<<10 && now.Sub(c.lastAt) < 5*time.Second {
		return
	}
	c.reported = c.done
	c.lastAt = now
	done := c.done
	if c.total > 0 && done > c.total {
		done = c.total
	}
	c.progress(done, c.total)
}

// countingSeekable is the resumable-upload counterpart:
// drivers read parts through SectionReader (ReadAt), while
// Seek+Read is hashing/verification and must not count
// (the same convention as the app layer's resumableReader).
// Part retries re-read bytes, so the reported count is
// capped at the file size. Stat forwards so drivers can
// fingerprint the source mtime.
type countingSeekable struct {
	rs       storage.SeekableSource
	total    int64
	progress func(done, total int64)
	done     int64
	reported int64
	lastAt   time.Time
}

func (c *countingSeekable) Read(b []byte) (int, error) { return c.rs.Read(b) }
func (c *countingSeekable) Seek(off int64, whence int) (int64, error) {
	return c.rs.Seek(off, whence)
}
func (c *countingSeekable) Stat() (os.FileInfo, error) {
	if st, ok := c.rs.(interface{ Stat() (os.FileInfo, error) }); ok {
		return st.Stat()
	}
	return nil, fmt.Errorf("fileops: underlying source cannot Stat")
}
func (c *countingSeekable) ReadAt(b []byte, off int64) (int, error) {
	n, err := c.rs.ReadAt(b, off)
	if n > 0 && c.progress != nil {
		if c.lastAt.IsZero() {
			c.lastAt = time.Now()
		}
		c.done += int64(n)
		now := time.Now()
		if c.done-c.reported >= 256<<10 || now.Sub(c.lastAt) >= 5*time.Second {
			c.reported = c.done
			c.lastAt = now
			done := c.done
			if c.total > 0 && done > c.total {
				done = c.total
			}
			c.progress(done, c.total)
		}
	}
	return n, err
}

func (s *Service) limit(r io.Reader) io.Reader {
	if s.Limiter != nil {
		return s.Limiter(r)
	}
	return r
}

func (s *Service) uploadPlain(ctx context.Context, p storage.Provider, ref, localPath string, size int64, opts UploadOpts) (domain.Node, error) {
	if ru, ok := p.(storage.ResumableUploader); ok && size > 0 {
		src, err := os.Open(localPath) // *os.File is a SeekableSource
		if err == nil {
			node, uerr := ru.UploadResumable(ctx, ref,
				&countingSeekable{rs: src, total: size, progress: opts.Progress}, size)
			_ = src.Close()
			if uerr == nil {
				if opts.Progress != nil {
					opts.Progress(size, size)
				}
				return node, nil
			}
			// Resumable failure is reported, not silently
			// retried as a fresh upload (429 discipline).
			return domain.Node{}, uerr
		}
	}
	f, err := os.Open(localPath)
	if err != nil {
		return domain.Node{}, err
	}
	defer func() { _ = f.Close() }()
	node, err := p.Upload(ctx, ref, newCountingReader(s.limit(f), size, opts.Progress), size)
	if err == nil && opts.Progress != nil {
		opts.Progress(size, size)
	}
	return node, err
}

// uploadConflictCopy uploads under "name (conflict copy from
// this Mac <date> <time>).ext" — the same format as
// internal/sync.ConflictCopyName so Finder and sync copies
// read identically. The name is existence-checked and
// sequence-numbered past taken names: a date-only name (the
// old format) made a second same-day conflict overwrite the
// first preserved copy. A Stat failure that is not a
// provable not-found aborts the save for retry instead of
// risking that overwrite.
func (s *Service) uploadConflictCopy(ctx context.Context, p storage.Provider, ref, localPath string, size int64, opts UploadOpts) (UploadResult, error) {
	now := time.Now()
	var copyRef string
	for n := 1; n <= 1000; n++ {
		cand := ConflictCopyRefN(ref, now, n)
		if _, err := p.Stat(ctx, cand); err == nil {
			continue // taken; next sequence number
		} else if IsNotFound(err) {
			copyRef = cand
			break
		} else {
			return UploadResult{}, err
		}
	}
	if copyRef == "" {
		return UploadResult{}, fmt.Errorf("冲突副本太多，找不到没被占用的名字，请先清理旧的冲突副本后重试")
	}
	node, err := s.uploadPlain(ctx, p, copyRef, localPath, size, opts)
	if err != nil {
		return UploadResult{}, err
	}
	return UploadResult{Node: node, ConflictCopy: true}, nil
}

// ConflictCopyRef mirrors sync.ConflictCopyName for a ref.
func ConflictCopyRef(ref string, mod time.Time) string {
	return ConflictCopyRefN(ref, mod, 1)
}

// ConflictCopyRefN is ConflictCopyRef with a sequence number
// (n>=2 appends " <n>" inside the parentheses) for when even
// the timestamped name is taken.
func ConflictCopyRefN(ref string, mod time.Time, n int) string {
	dir, base := path.Split(strings.Trim(ref, "/"))
	ext := ""
	if i := strings.LastIndex(base, "."); i > 0 {
		ext, base = base[i:], base[:i]
	}
	seq := ""
	if n >= 2 {
		seq = fmt.Sprintf(" %d", n)
	}
	name := fmt.Sprintf("%s (conflict copy from this Mac %s%s)%s",
		base, mod.Format("2006-01-02 15-04-05"), seq, ext)
	if dir == "" {
		return name
	}
	return strings.Trim(dir, "/") + "/" + name
}

// Mkdir creates a folder at ref.
func (s *Service) Mkdir(ctx context.Context, mountID, ref string) error {
	p, err := s.provider(mountID)
	if err != nil {
		return err
	}
	return p.Mkdir(ctx, ref)
}

// Rename moves/renames within the mount.
func (s *Service) Rename(ctx context.Context, mountID, src, dst string) error {
	p, err := s.provider(mountID)
	if err != nil {
		return err
	}
	return p.Rename(ctx, src, dst)
}

// Delete removes ref (trash vs permanent per Caps).
func (s *Service) Delete(ctx context.Context, mountID, ref string) error {
	p, err := s.provider(mountID)
	if err != nil {
		return err
	}
	return p.Delete(ctx, ref)
}

// HashFile computes a trusted content hash: sha1/md5/sha256
// (the kinds OneDrive/Google Drive/Box/天翼/Drime report)
// and Dropbox's
// content_hash (sha256 of the concatenated per-4MiB-block
// sha256 digests). Other kinds return an error so callers
// skip hash logic instead of comparing incomparable values.
func HashFile(localPath, kind string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return hashReader(f, kind)
}

// hashReader is HashFile over an already-open stream
// (download verification reads the staging file back).
func hashReader(r io.Reader, kind string) (string, error) {
	if strings.EqualFold(kind, "content_hash") {
		return dropboxContentHashReader(r)
	}
	var h hash.Hash
	switch strings.ToLower(kind) {
	case "sha1":
		h = sha1.New()
	case "md5":
		h = md5.New()
	case "sha256":
		h = sha256.New()
	default:
		return "", fmt.Errorf("fileops: unsupported hash kind %q", kind)
	}
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// IsNotFound classifies provider "missing" errors by the
// shapes drivers return (HTTP 404 text / not found). It is
// deliberately conservative: unknown errors are not
// not-found. "not_found" is Dropbox's spelling: its API
// answers a missing path with 409 path/not_found (also
// from_lookup/not_found on move), which without this case
// fell through to the 409 already_exists mapping — deleting
// an already-gone Dropbox file reported "已有同名文件"
// instead of succeeding idempotently (2026-12-19 audit).
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "notfound") ||
		strings.Contains(msg, "not_found") ||
		strings.Contains(msg, "no such") ||
		strings.Contains(msg, "itemnotfound")
}

// --- filename rules (plan §9) ---

// NameError is a rejected filename with the human reason.
type NameError struct{ Reason string }

func (e *NameError) Error() string { return e.Reason }

// ValidateName checks one path segment against the mount's
// Caps rules. Reject-over-rename (plan §9.2): the reason
// names the offending character/limit for the Finder error.
func ValidateName(caps domain.Caps, name string) error {
	if name == "" {
		return &NameError{"文件名不能为空"}
	}
	if name == "." || name == ".." {
		return &NameError{"文件名不能是「.」或「..」"}
	}
	if strings.ContainsAny(name, "/:") {
		return &NameError{"文件名不能包含「/」或「:」，请改名后重试"}
	}
	for _, r := range caps.IllegalChars {
		if r == '/' {
			continue // covered above with the Finder wording
		}
		if strings.ContainsRune(name, r) {
			return &NameError{fmt.Sprintf("文件名不能包含「%c」，请改名后重试", r)}
		}
	}
	if strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
		return &NameError{"文件名不能以空格或点结尾，请改名后重试"}
	}
	upper := strings.ToUpper(name)
	for _, reserved := range caps.ReservedNames {
		if upper == reserved || strings.HasPrefix(upper, reserved+".") {
			return &NameError{fmt.Sprintf("「%s」是该网盘的保留名，请换个名字", name)}
		}
	}
	if len(name) > 255 {
		return &NameError{"文件名太长（单段最多 255 字节），请改短后重试"}
	}
	if !utf8.ValidString(name) {
		return &NameError{"文件名包含无法识别的字符，请改名后重试"}
	}
	return nil
}

// ValidatePathLen checks the full display path against
// Caps.MaxPathLen (OneDrive ~400 chars, plan §8.1).
func ValidatePathLen(caps domain.Caps, displayPath string) error {
	if caps.MaxPathLen > 0 && utf8.RuneCountInString(displayPath) > caps.MaxPathLen {
		return &NameError{fmt.Sprintf(
			"路径太长：该网盘完整路径最多 %d 个字符，请把文件放到更浅的文件夹或改短名字",
			caps.MaxPathLen)}
	}
	return nil
}

func dropboxContentHashReader(f io.Reader) (string, error) {
	outer := sha256.New()
	buf := make([]byte, 4<<20)
	for {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			block := sha256.Sum256(buf[:n])
			_, _ = outer.Write(block[:])
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(outer.Sum(nil)), nil
}
