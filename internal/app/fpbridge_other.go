// SPDX-License-Identifier: MPL-2.0
//go:build !darwin

package app

// Non-macOS builds have no File Provider bridge; the
// helper subprocess path is skipped in dev mode anyway.
func runFPBridge(args []string) (handled bool, err error) {
	return false, nil
}

type fpSystemDomain struct {
	ID           string `json:"id"`
	DisplayName  string `json:"displayName"`
	UserEnabled  bool   `json:"userEnabled"`
	Disconnected bool   `json:"disconnected"`
}

func fpSystemDomains() []fpSystemDomain { return nil }
