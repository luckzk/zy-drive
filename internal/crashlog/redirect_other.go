// SPDX-License-Identifier: MPL-2.0
//go:build !darwin && !linux

package crashlog

import (
	"errors"
	"os"
)

// redirectStderr has no fd 2 to move on this platform;
// Open falls back to debug.SetCrashOutput, which captures
// panics and fatals but not ordinary stderr.
func redirectStderr(f *os.File) (original *os.File, restore func(), err error) {
	return nil, nil, errors.New("crashlog: stderr redirect unsupported on this platform")
}
