// SPDX-License-Identifier: MPL-2.0
//go:build darwin

package app

import (
	"os"
	"syscall"
)

// sfDataless is SF_DATALESS (sys/stat.h): the file is a
// File Provider placeholder whose content is not on disk.
// Reading it would trigger a materialisation download, so
// local-copy inspection must skip it — a placeholder by
// definition holds no local edit.
const sfDataless = 0x40000000

func fpIsDataless(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Flags&sfDataless != 0
}
