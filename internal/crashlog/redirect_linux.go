// SPDX-License-Identifier: MPL-2.0
//go:build linux

package crashlog

import (
	"os"

	"golang.org/x/sys/unix"
)

// redirectStderr dup2'es f onto fd 2 and returns the
// original stderr as its own file plus a restore func.
// os.Stderr keeps pointing at fd 2, so every existing
// os.Stderr writer (and the Go runtime's fatal path,
// which writes fd 2 directly) lands in the capture file
// without code changes.
func redirectStderr(f *os.File) (original *os.File, restore func(), err error) {
	dup, err := unix.Dup(2)
	if err != nil {
		return nil, nil, err
	}
	// Keep the dup out of child processes: helpers that
	// inherit stderr should write to the capture file
	// (fd 2), not to the terminal fd we keep for the
	// logger mirror.
	unix.CloseOnExec(dup)
	if err := unix.Dup3(int(f.Fd()), 2, 0); err != nil {
		_ = unix.Close(dup)
		return nil, nil, err
	}
	original = os.NewFile(uintptr(dup), "stderr-original")
	restore = func() {
		_ = unix.Dup3(dup, 2, 0)
	}
	return original, restore, nil
}
