// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// Sync spool (v0.49.0): resumable upload needs a seekable source,
// but a sync copy streams from the source cloud through a pipe,
// and a pipe cannot re-read the parts it already sent. So a large
// copy first downloads the source into a spool file in SpoolDir
// (or skips the spool when the source stream is already seekable,
// i.e. a local file), and the destination driver uploads from the
// spool with UploadResumable, resuming a persisted session after
// an interruption instead of restarting from zero.
//
// The spool is a cache, not the data: the upload session in
// SQLite is the authority on what the server holds, and the
// driver's fingerprint (size + source mtime + head hash, verified
// per part by MD5) rejects a spool whose content no longer
// matches. A spool that disappears (cache purge, manual delete)
// only costs a re-download — the session still resumes the upload.

// DefaultSpoolDir returns the platform spool directory for sync
// copies, mirroring the preview cache's convention (UserCacheDir,
// ~/.cache fallback; com.luckzk.zy-drive on macOS). It does not
// create the directory — copyFileResumable makes it lazily, and a
// failure there only disables spooling (the pipe path still runs).
func DefaultSpoolDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("sync: 找不到缓存目录：%w", err)
		}
		base = filepath.Join(home, ".cache")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(base, "com.luckzk.zy-drive", "sync-spool"), nil
	}
	return filepath.Join(base, "zy-drive", "sync-spool"), nil
}

// spoolName is the stable spool filename for one source file in
// one job: sha256 of job + source path + size + source mtime.
// Stable across restarts of the same job, so a retry reuses a
// complete spool instead of downloading again; a changed source
// (different mtime) gets a different spool, and the driver's
// fingerprint check rejects the old session. Two jobs copying
// the same source file get different spools (jobID differs) —
// slightly more disk, never a cross-job mix-up.
func spoolName(jobID, srcPath string, size int64, srcModTime time.Time) string {
	h := sha256.New()
	_, _ = h.Write([]byte("zydrive-spool-v1\x00"))
	_, _ = h.Write([]byte(jobID))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(srcPath))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(strconv.FormatInt(size, 10)))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(strconv.FormatInt(srcModTime.UnixNano(), 10)))
	return "v1-" + hex.EncodeToString(h.Sum(nil)) + ".bin"
}

// sweepOldSpools deletes spool files older than maxAge, best
// effort: a spool belongs to a job that may never run again (job
// deleted, file finished elsewhere), and without a sweep the dir
// grows without bound. It only runs at spool creation time, and
// only touches files old enough that no live copy can be writing
// them. All errors are ignored — a failed sweep never fails a copy.
func sweepOldSpools(dir string, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// ctxReader aborts its Read with ctx.Err() as soon as the context
// is done, so a spool download (a bare io.Copy, which takes no
// context) still stops promptly when the run is cancelled — the
// pipe path gets the same responsiveness from closing the pipe.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	select {
	case <-c.ctx.Done():
		return 0, c.ctx.Err()
	default:
	}
	return c.r.Read(p)
}

// countingSeekableSource adapts a seekable source for
// UploadResumable, mirroring internal/app's resumableReader:
// the driver reads parts with io.SectionReader (ReadAt) and
// verifies already-uploaded parts with Seek+Read. Only ReadAt
// counts toward progress and the limiter — that is the upload
// path. Read is deliberately uncounted: verification reads are
// local disk reads, not uploads, and counting them would push
// the bar past the file size.
//
// Counting is by high-water mark, not by raw bytes: counted is
// the end of the highest byte range reported so far, seeded with
// the ResumeState bytes the server already holds. A re-read
// below the mark — a driver rebuilding an expired session and
// restarting from part 1 — reports nothing, so a byte is never
// counted twice and the bar lands exactly on the file size when
// the upload completes, in the fresh, resumed, and
// expired-and-rebuilt cases alike. Drivers read parts in
// ascending order, so the mark only ever moves forward within
// one UploadResumable call.
type countingSeekableSource struct {
	rs storage.SeekableSource
	// onRead reports newly-uploaded bytes; nil disables it.
	onRead  func(n int64)
	limiter *transfer.Limiter

	mu      sync.Mutex
	counted int64

	// modTime overrides Stat's ModTime when non-zero: spool
	// files report the SOURCE file's mtime, so the resume
	// fingerprint is stable across re-spools (a spool file's
	// own mtime is its creation time, which changes on every
	// re-download and would discard the session). Zero means
	// delegate Stat to the underlying source (a local file
	// reports its real mtime).
	modTime time.Time

	// ctx/gate (v0.72.37): pause holds ReadAt in place.
	ctx  context.Context
	gate *PauseGate
}

func (c *countingSeekableSource) Read(b []byte) (int, error) {
	return c.rs.Read(b)
}

func (c *countingSeekableSource) Seek(offset int64, whence int) (int64, error) {
	return c.rs.Seek(offset, whence)
}

func (c *countingSeekableSource) ReadAt(b []byte, off int64) (int, error) {
	if c.gate != nil && c.ctx != nil {
		if err := c.gate.Wait(c.ctx); err != nil {
			return 0, err
		}
	}
	n, err := c.rs.ReadAt(b, off)
	if n > 0 {
		if c.limiter != nil {
			c.limiter.Wait(int64(n))
		}
		c.mu.Lock()
		end := off + int64(n)
		fresh := int64(0)
		if end > c.counted {
			fresh = end - max(c.counted, off)
			c.counted = end
		}
		c.mu.Unlock()
		if fresh > 0 && c.onRead != nil {
			c.onRead(fresh)
		}
	}
	return n, err
}

// Stat forwards to the underlying source, with ModTime replaced
// when the source is a spool (see modTime). A source that cannot
// Stat reports an error instead of a fake zero time — the drivers
// treat that as non-fatal and fall back to size + head hash.
func (c *countingSeekableSource) Stat() (os.FileInfo, error) {
	st, ok := c.rs.(interface{ Stat() (os.FileInfo, error) })
	if !ok {
		return nil, fmt.Errorf("sync: spool source cannot Stat")
	}
	fi, err := st.Stat()
	if err != nil {
		return nil, err
	}
	if c.modTime.IsZero() {
		return fi, nil
	}
	return modTimeFileInfo{FileInfo: fi, modTime: c.modTime}, nil
}

// modTimeFileInfo is an os.FileInfo that reports a fixed ModTime.
type modTimeFileInfo struct {
	os.FileInfo
	modTime time.Time
}

func (f modTimeFileInfo) ModTime() time.Time { return f.modTime }
