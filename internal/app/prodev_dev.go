// SPDX-License-Identifier: MPL-2.0
//go:build dev

package app

import "os"

// devOverride is the developer Pro unlock, compiled in only
// for `dev`-tagged builds (local File Provider verification
// before/without a real license). Release builds use
// prodev_nodev.go, where the switch does not exist.
func devOverride() bool {
	return os.Getenv("ZYDRIVE_PRO_DEV") == "1"
}
