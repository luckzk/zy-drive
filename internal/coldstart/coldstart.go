// SPDX-License-Identifier: MPL-2.0
// Package coldstart is the shared cold-start timing probe for
// the Swift-shell vs mygo comparison (docs/swift-shell-plan.md
// stage 3). Both shells log the same line shape to the same
// desktop.log so a dual-machine run is directly comparable:
//
//	[cold-start] shell=swift stage=first-rpc elapsed_ms=1234
//	[cold-start] shell=mygo  stage=first-rpc elapsed_ms=1234
//
// Stages: process-start (t0), window-created (mygo) /
// core-ready + page-loaded (swift), first-rpc (the frontend
// probe's DesktopService.GetVersions call reaching Go — the
// page has loaded and the bridge round-trips). The probe is
// opt-in via ZYDRIVE_COLD_START_PROBE=1 so normal launches log
// nothing and the frontend only probes with ?coldstart=1.
package coldstart

import (
	"log"
	"os"
	"strconv"
	"sync"
	"time"
)

var (
	mu     sync.Mutex
	shell  string
	t0     time.Time
	marked = map[string]bool{}
)

// Enabled reports whether the probe is switched on.
func Enabled() bool { return os.Getenv("ZYDRIVE_COLD_START_PROBE") == "1" }

// Start records t0 for this shell ("swift" or "mygo") and logs
// process-start. The Swift shell passes its own launch time to
// the core via ZYDRIVE_COLD_START_T0_MS (epoch ms) so core-side
// stages measure from shell launch, not core launch — the same
// t0 the mygo single process measures from.
func Start(shellName string) {
	if !Enabled() {
		return
	}
	mu.Lock()
	shell = shellName
	t0 = time.Now()
	if v := os.Getenv("ZYDRIVE_COLD_START_T0_MS"); v != "" {
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil && ms > 0 {
			t0 = time.UnixMilli(ms)
		}
	}
	mu.Unlock()
	Mark("process-start")
}

// Mark logs one stage once. Later calls with the same stage
// (page reloads, repeated GetVersions) are ignored.
func Mark(stage string) {
	if !Enabled() {
		return
	}
	mu.Lock()
	if shell == "" || marked[stage] {
		mu.Unlock()
		return
	}
	marked[stage] = true
	elapsed := time.Since(t0).Milliseconds()
	name := shell
	mu.Unlock()
	log.Printf("[cold-start] shell=%s stage=%s elapsed_ms=%d", name, stage, elapsed)
}

// LogProcessStart re-emits the process-start line once the log
// file is open (Start runs before it, so its line only reached
// stderr). elapsed_ms stays 0: it is the t0 marker.
func LogProcessStart() {
	if !Enabled() {
		return
	}
	mu.Lock()
	name := shell
	mu.Unlock()
	if name != "" {
		log.Printf("[cold-start] shell=%s stage=process-start elapsed_ms=0", name)
	}
}
