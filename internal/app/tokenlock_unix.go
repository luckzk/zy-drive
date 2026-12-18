// SPDX-License-Identifier: MPL-2.0
//go:build darwin || linux

package app

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// lockTokenWriteBack serialises OAuth token write-back
// across processes (desktop + resident helper both hold
// providers for FP mounts; both may refresh). The blob
// read-modify-write in applyTokenRefresh must not
// interleave, or one process can resurrect a rotated-away
// refresh token. Returns a release func; locking failure
// degrades to unlocked (best effort, never blocks refresh).
func (a *App) lockTokenWriteBack() func() {
	if a.configDir == "" {
		return func() {}
	}
	f, err := os.OpenFile(filepath.Join(a.configDir, "token-refresh.lock"),
		os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return func() {}
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}
}
