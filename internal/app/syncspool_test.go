// SPDX-License-Identifier: MPL-2.0
package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestSyncSpoolDirAgentVsDesktop (v0.72.67): with SyncSpoolDir
// set (the Agent process), the spool lives under the Agent's
// config dir; without it (desktop), the cache-dir default is
// used and never points into an Agent config dir.
func TestSyncSpoolDirAgentVsDesktop(t *testing.T) {
	agent := &App{SyncSpoolDir: filepath.Join("/var/lib/zy-drive-agent", "sync-spool")}
	dir, ok := agent.syncSpoolDir()
	if !ok || dir != "/var/lib/zy-drive-agent/sync-spool" {
		t.Fatalf("agent syncSpoolDir = %q, %v; want /var/lib/zy-drive-agent/sync-spool, true", dir, ok)
	}

	desktop := &App{}
	dir, ok = desktop.syncSpoolDir()
	if !ok || dir == "" {
		t.Fatalf("desktop syncSpoolDir = %q, %v; want the cache-dir default", dir, ok)
	}
	if strings.Contains(dir, "zy-drive-agent") {
		t.Fatalf("desktop spool dir %q must not be an Agent path", dir)
	}
	if !strings.HasSuffix(dir, "sync-spool") {
		t.Fatalf("desktop spool dir %q, want .../sync-spool", dir)
	}
}

// TestSpoolDirForJobNoSpool (v0.72.68 不落盘流式传输): a
// NoSpool job gets an empty spool dir (runner pipe path) on
// both Agent and desktop wiring; other jobs keep theirs.
func TestSpoolDirForJobNoSpool(t *testing.T) {
	agent := &App{SyncSpoolDir: filepath.Join("/var/lib/zy-drive-agent", "sync-spool")}
	if got := agent.spoolDirForJob(&domain.SyncJob{NoSpool: true}); got != "" {
		t.Fatalf("agent NoSpool spoolDirForJob = %q, want empty (pipe streaming)", got)
	}
	if got := agent.spoolDirForJob(&domain.SyncJob{}); got != "/var/lib/zy-drive-agent/sync-spool" {
		t.Fatalf("agent default spoolDirForJob = %q, want the Agent spool dir", got)
	}
	desktop := &App{}
	if got := desktop.spoolDirForJob(&domain.SyncJob{NoSpool: true}); got != "" {
		t.Fatalf("desktop NoSpool spoolDirForJob = %q, want empty (pipe streaming)", got)
	}
	if got := desktop.spoolDirForJob(&domain.SyncJob{}); got == "" {
		t.Fatal("desktop default spoolDirForJob = empty, want the cache-dir default")
	}
}
