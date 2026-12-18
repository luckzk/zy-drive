// SPDX-License-Identifier: MPL-2.0
//go:build !darwin && !linux

package app

// lockTokenWriteBack: no flock on this platform; the
// resident helper is macOS-only, so cross-process token
// write-back cannot happen here.
func (a *App) lockTokenWriteBack() func() { return func() {} }
