// SPDX-License-Identifier: MPL-2.0
package main

import (
	"path/filepath"
	"testing"
)

// TestBuildAgentAppSpoolDir (v0.72.67): the Agent's sync spool
// must live under its config dir — the service user's home may
// not exist, so the desktop ~/.cache default can never be
// created and resumable upload silently never engaged.
func TestBuildAgentAppSpoolDir(t *testing.T) {
	dir := t.TempDir()
	a, db, err := buildAgentApp(dir)
	if err != nil {
		t.Fatalf("buildAgentApp: %v", err)
	}
	defer db.Close()
	want := filepath.Join(dir, "sync-spool")
	if a.SyncSpoolDir != want {
		t.Fatalf("SyncSpoolDir = %q, want %q (under the config dir)", a.SyncSpoolDir, want)
	}
}
