// SPDX-License-Identifier: MPL-2.0
//go:build !darwin

package app

// Non-macOS builds have no File Provider bridge; the
// helper subprocess path is skipped in dev mode anyway.
func runFPBridge(args []string) (handled bool, err error) {
	return false, nil
}

func fpBridgeSystemDomains() []FPSystemDomain { return nil }
