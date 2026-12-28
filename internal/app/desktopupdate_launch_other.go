// SPDX-License-Identifier: MPL-2.0
//go:build !darwin && !linux

package app

import "os/exec"

// launchUpdateScript on non-unix: in-app desktop update is
// darwin-only (desktopInstallBlockReason gates it), this only
// keeps the package building elsewhere.
func launchUpdateScript(scriptPath string) error {
	cmd := exec.Command("/bin/sh", scriptPath)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
