// SPDX-License-Identifier: MPL-2.0
//go:build darwin || linux

package app

import (
	"os/exec"
	"syscall"
)

// launchUpdateScript starts the installer in its own session so
// it survives the app quitting (the whole point: it swaps the
// bundle after we exit). Not waited on.
func launchUpdateScript(scriptPath string) error {
	cmd := exec.Command("/bin/sh", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap in the background so no zombie lingers if the core
	// somehow outlives the script.
	go func() { _ = cmd.Wait() }()
	return nil
}
