// SPDX-License-Identifier: MPL-2.0
// Package crashlog captures the desktop's raw stderr —
// including Go runtime fatal throws and unhandled panics —
// into <configDir>/logs/desktop-stderr.log.
//
// Why this exists (2026-12-20): the desktop died with
// EXC_BREAKPOINT/SIGTRAP (Go runtime.raise) and desktop.log
// held no panic text, because the standard logger is the
// only thing mirrored to that file; a runtime fatal writes
// straight to fd 2, which a Finder-launched app throws
// away. Without the fatal's first line ("concurrent map
// iteration and map write", "all goroutines are asleep",
// ...) a crash report alone cannot name the cause.
//
// Mechanism: on Unix, fd 2 itself is dup2'ed onto the log
// file, so ordinary stderr, native-library stderr and the
// runtime's fatal dump all land in the file directly — no
// pipe and no draining goroutine that a dying process
// might not schedule. The original stderr is kept as a
// dup'ed fd so the standard logger can still mirror to
// the terminal in dev runs. On other platforms there is
// no fd 2 to steal, so runtime/debug.SetCrashOutput
// covers panics/fatals (ordinary stderr is not captured
// there).
//
// Redaction: raw stderr bypasses logredact.Writer, and a
// panic value can embed a token-bearing URL. The file is
// therefore 0600, and every startup re-redacts the
// previous run's file in place (logredact.Redact per
// line) before appending — a crash dump sits raw on disk
// only until the next launch, inside the user's own
// config dir. Do not paste the file into a bug report
// before relaunching the app once (or redacting it).
package crashlog

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/luckzk/zy-drive/internal/logredact"
)

// FileName is the stderr/crash log inside the logs dir.
const FileName = "desktop-stderr.log"

// maxSize rotates the file to desktop-stderr.log.1 at
// startup, matching desktop.log's 10MB policy.
const maxSize = 10 << 20

// Sink is a live stderr capture. Keep it for the process
// lifetime; Close exists for tests.
type Sink struct {
	path     string
	file     *os.File
	original *os.File
	restore  func()
}

// Path returns the capture file's path.
func (s *Sink) Path() string { return s.path }

// OriginalStderr is the pre-redirect stderr (the terminal
// in dev runs), for the standard logger's mirror. Writing
// the logger there instead of os.Stderr keeps log lines
// out of the crash file (they already land in
// desktop.log).
func (s *Sink) OriginalStderr() *os.File { return s.original }

// Close restores fd 2 and closes the capture. The desktop
// never calls it; tests do.
func (s *Sink) Close() {
	if s.restore != nil {
		s.restore()
		s.restore = nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if s.original != nil && s.original != os.Stderr {
		_ = s.original.Close()
	}
	s.original = nil
}

// Open prepares logDir/desktop-stderr.log (rotate past
// 10MB, redact the previous run's content), appends a
// startup marker carrying version, and redirects stderr
// onto it. A redirect failure degrades to
// debug.SetCrashOutput on the same file, so panics and
// fatals are still captured even when fd 2 cannot move.
func Open(logDir, version string) (*Sink, error) {
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(logDir, FileName)
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxSize {
		rotated := path + ".1"
		if err := os.Rename(path, rotated); err == nil {
			// The rotated file may hold a raw crash dump;
			// redact it too, best effort.
			_ = redactFile(rotated)
		}
	} else if err == nil {
		// Previous run's raw stderr (possibly a fatal
		// dump): mask credentials before anything appends.
		_ = redactFile(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	// Recurring EXC_BREAKPOINT/SIGTRAP on the JSC heap
	// collector thread (2026-12-18/20/22, v0.73.0–0.73.6)
	// left no fatal text even with fd 2 captured: the Go
	// runtime re-raised the signal (runtime.raise via
	// asmcgocall) without a traceback. "crash" traceback
	// makes the next fatal/signal death dump every
	// goroutine into this file first, so the dying state
	// is on record instead of only the .ips signature.
	debug.SetTraceback("crash")
	// An existing file may predate the 0600 policy.
	_ = f.Chmod(0o600)
	fmt.Fprintf(f, "=== zy-drive desktop %s pid %d started %s (stderr + crash capture) ===\n",
		version, os.Getpid(), time.Now().Format(time.RFC3339))

	s := &Sink{path: path, file: f, original: os.Stderr}
	original, restore, err := redirectStderr(f)
	if err != nil {
		// No fd-2 redirect on this platform (or it
		// failed): at least capture panics/fatals.
		if cerr := debug.SetCrashOutput(f, debug.CrashOptions{}); cerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("crashlog: redirect stderr: %w; SetCrashOutput: %v", err, cerr)
		}
		s.restore = func() { _ = debug.SetCrashOutput(nil, debug.CrashOptions{}) }
		return s, nil
	}
	s.original = original
	s.restore = restore
	return s, nil
}

// redactFile rewrites path with logredact.Redact applied
// per line, via a same-directory temp file + rename so a
// failure mid-way never truncates the only crash copy.
// Permissions end at 0600 regardless of what the file had.
func redactFile(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".desktop-stderr-redact-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	r := bufio.NewReaderSize(in, 64<<10)
	w := bufio.NewWriter(tmp)
	// Redact line by line, but cap the accumulation: a
	// newline-free multi-MB stderr blob must not turn
	// startup redaction into a regex marathon. A secret
	// split exactly at the 1MB cut is the accepted cost.
	var pending []byte
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		_, err := w.WriteString(logredact.Redact(string(pending)))
		pending = pending[:0]
		return err
	}
	for {
		frag, rerr := r.ReadSlice('\n')
		pending = append(pending, frag...)
		if len(pending) >= 1<<20 || rerr == nil || rerr == io.EOF {
			if werr := flush(); werr != nil {
				_ = tmp.Close()
				return werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil && rerr != bufio.ErrBufferFull {
			_ = tmp.Close()
			return rerr
		}
	}
	if err := flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := w.Flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := in.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
