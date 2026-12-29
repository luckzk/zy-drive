// SPDX-License-Identifier: MPL-2.0
//go:build !darwin

package app

import "os"

// No File Provider placeholders off macOS (dev/tests):
// every regular file's content is really on disk.
func fpIsDataless(info os.FileInfo) bool { return false }
