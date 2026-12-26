// SPDX-License-Identifier: MPL-2.0
package transfer

import (
	"testing"
	"time"
)

// A chunk bigger than the per-second rate must not deadlock:
// tokens cap at the rate, so Wait(32KiB) at 1KiB/s used to
// sleep forever and hang any stream through the limiter.
func TestLimiterWaitChunkLargerThanRate(t *testing.T) {
	l := NewLimiter(1024)
	done := make(chan struct{})
	go func() {
		l.Wait(32 * 1024)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait(32KiB) at 1KiB/s did not return")
	}
}
