// SPDX-License-Identifier: MPL-2.0
package app

import (
	"testing"
	"time"
)

// TestConfirmExit covers the exit-dialog decision (v0.19.0): "stay"
// does nothing and never arms the flag; "quit" arms the flag first
// and then calls the quit hook; without a hook (dev shell, tests)
// a quit decision only arms the flag and does not panic.
func TestConfirmExit(t *testing.T) {
	a := newTestApp(t)
	if a.ExitConfirmed() {
		t.Fatal("fresh app should not be exit-confirmed")
	}
	a.ConfirmExit(false)
	if a.ExitConfirmed() {
		t.Fatal("ConfirmExit(false) must not arm the flag")
	}

	quits := 0
	a.SetQuitHook(func() { quits++ })
	a.ConfirmExit(true)
	if !a.ExitConfirmed() {
		t.Fatal("ConfirmExit(true) must arm the flag before quitting")
	}
	if quits != 1 {
		t.Fatalf("quit hook called %d times, want 1", quits)
	}
	// A second true decision re-runs the hook (the flag is already
	// set); mygo.App.Quit itself is idempotent while quitting.
	a.ConfirmExit(true)
	if quits != 2 {
		t.Fatalf("second ConfirmExit(true): quit hook called %d times, want 2", quits)
	}
}

func TestConfirmExitWithoutHook(t *testing.T) {
	a := newTestApp(t)
	a.ConfirmExit(true) // must not panic with no hook installed
	if !a.ExitConfirmed() {
		t.Fatal("ConfirmExit(true) must arm the flag even without a hook")
	}
}

// TestExitSummaryCountsInFlightWork: the exit confirmation must
// also warn about an external player mid-stream, a 用其他应用打开
// download, and a 图床 upload — quitting kills all three.
func TestExitSummaryCountsInFlightWork(t *testing.T) {
	a := newTestApp(t)
	if got := a.ExitSummary().Total(); got != 0 {
		t.Fatalf("fresh app ExitSummary total = %d, want 0", got)
	}
	a.sysOpenJobs = map[string]bool{"openwith:m1:ref1:/Applications/X.app": true}
	a.imageHostUploads.Add(2)
	// One live external video stream + its subtitle sidecar
	// (not a playback of its own) + one long-finished stream.
	p := a.previewProxy()
	now := time.Now()
	mk := func(mime string, lastUsed time.Time) {
		tok := &previewToken{kind: "external", mime: mime, expires: now.Add(time.Hour)}
		tok.lastUsedNano.Store(lastUsed.UnixNano())
		p.tokens[mime+lastUsed.String()] = tok
	}
	mk("video/mp4", now)
	mk("application/x-subrip", now)
	mk("video/x-matroska", now.Add(-time.Hour))

	sum := a.ExitSummary()
	if sum.SystemOpenDownloads != 1 || sum.ImageHostUploads != 2 || sum.ExternalPlaybacks != 1 {
		t.Fatalf("ExitSummary = %+v, want downloads=1 uploads=2 external=1", sum)
	}
	if sum.Total() != 4 {
		t.Fatalf("Total = %d, want 4", sum.Total())
	}
}
