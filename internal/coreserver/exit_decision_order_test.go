// SPDX-License-Identifier: MPL-2.0
package coreserver

import "testing"

// TestConfirmExitBroadcastsBeforeQuitHook (2026-12-29 一键更新
// 没换上): ConfirmExit(true) fires the quit hook, which tears
// down SSE. The shell:exit-decision broadcast must already be
// queued to subscribers when the hook runs, or the shell never
// learns of the quit and relaunches the old core.
func TestConfirmExitBroadcastsBeforeQuitHook(t *testing.T) {
	s := newTestServer(t)
	ch := make(chan sseEvent, 4)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()

	queuedAtHook := -1
	s.app.SetQuitHook(func() { queuedAtHook = len(ch) })

	code, _ := rpc(t, s, `{"method":"DesktopService.ConfirmExit","args":[true]}`, "test-token")
	if code != 200 {
		t.Fatalf("ConfirmExit code = %d", code)
	}
	if queuedAtHook < 1 {
		t.Fatalf("exit-decision queued at quit-hook time = %d, want >= 1 (broadcast must precede the hook)", queuedAtHook)
	}
	select {
	case ev := <-ch:
		if ev.name != "shell:exit-decision" {
			t.Fatalf("first queued event = %q, want shell:exit-decision", ev.name)
		}
	default:
		t.Fatal("no exit-decision event queued")
	}
}
