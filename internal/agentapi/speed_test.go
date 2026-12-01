// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"testing"
	"time"
)

// AverageSpeedBps is the live/history speed formula (v0.48.0):
// bytes over elapsed, in bytes per second. The boundaries that
// matter: zero bytes and zero/negative windows are 0 (a run that
// has not moved anything has no speed, not a crash), and
// sub-second windows stay exact (a 100ms burst of 100 bytes is
// 1000 B/s, not 0 from integer-second truncation).
func TestAverageSpeedBps(t *testing.T) {
	cases := []struct {
		name  string
		bytes int64
		el    time.Duration
		want  int64
	}{
		{"zero bytes", 0, time.Second, 0},
		{"zero window", 1000, 0, 0},
		{"negative window", 1000, -time.Second, 0},
		{"one second", 1000, time.Second, 1000},
		{"two seconds", 1048576, 2 * time.Second, 524288},
		{"sub-second window", 100, 100 * time.Millisecond, 1000},
		{"truncates down", 1500, time.Second, 1500},
		{"fractional byte rate", 5, 2 * time.Second, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AverageSpeedBps(c.bytes, c.el); got != c.want {
				t.Errorf("AverageSpeedBps(%d, %v) = %d, want %d", c.bytes, c.el, got, c.want)
			}
		})
	}
}
