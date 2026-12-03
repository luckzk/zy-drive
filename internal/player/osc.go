// SPDX-License-Identifier: MPL-2.0
package player

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// osc.go — the self-drawn mpv control bar script (design §3.6).
//
// The script is embedded in the binary and written to a temp
// file at spawn time, because mpv only accepts a script path,
// not stdin. osc.lua is owned by the Lua agent (the full control
// bar: menus, playlist drawer, A-B loop, timer display); this Go
// file only handles the embedding and the temp-file handoff.
// The script's only channel back to Go is the user-data
// property (user-data/zydrive/timer, read by the 1-second
// ticker); it never touches the socket or the database.

//go:embed osc.lua
var oscScript []byte

// writeOSCFile writes the embedded script to
// $TMPDIR/zydrive-osc-<pid>.lua and returns the path. The file
// is removed when the session ends.
func writeOSCFile() (string, error) {
	path := filepath.Join(os.TempDir(), fmt.Sprintf("zydrive-osc-%d.lua", os.Getpid()))
	if err := os.WriteFile(path, oscScript, 0o644); err != nil {
		return "", fmt.Errorf("写 OSC 脚本临时文件失败：%v", err)
	}
	// A ZyDrive that died mid-session (crash, SIGKILL, VM
	// reclaim) never ran its cleanup, so its OSC file stays
	// behind. The name carries the owner's pid: sweep the
	// leftovers now, keeping only files whose owner is still
	// alive (another ZyDrive instance). Best effort — a failed
	// sweep never fails the spawn.
	cleanupStaleOSCFiles(path)
	return path, nil
}

// cleanupStaleOSCFiles removes $TMPDIR/zydrive-osc-*.lua files
// whose owner process is gone, except keep (the file this
// spawn just wrote). A file whose name carries no parsable pid
// is stale by definition. Files owned by a live pid are left
// alone: a second ZyDrive instance may be playing right now.
func cleanupStaleOSCFiles(keep string) {
	entries, err := filepath.Glob(filepath.Join(os.TempDir(), "zydrive-osc-*.lua"))
	if err != nil {
		return
	}
	for _, p := range entries {
		if p == keep {
			continue
		}
		if pid, ok := oscFilePID(p); ok && pidAlive(pid) {
			continue
		}
		_ = os.Remove(p)
	}
}

// oscFilePID parses the pid out of a zydrive-osc-<pid>.lua name.
func oscFilePID(path string) (int, bool) {
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "zydrive-osc-") || !strings.HasSuffix(base, ".lua") {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(base, "zydrive-osc-"), ".lua"))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// pidAlive reports whether pid is a running process. Signal 0
// does not deliver anything: nil means alive, EPERM means
// alive but owned by someone else, ESRCH (or any other error)
// means gone.
func pidAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
