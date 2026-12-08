// SPDX-License-Identifier: MPL-2.0
package player

import "testing"

func TestParseMpvVersion(t *testing.T) {
	cases := []struct{ out, want string }{
		{"mpv 0.40.0 Copyright © 2000-2025 mpv/MPlayer/mplayer2 projects\n", "0.40.0"},
		{"mpv v0.42.0 Copyright © 2000-2026 mpv/MPlayer/mplayer2 projects\nlibplacebo version: v7.387.0\n", "0.42.0"},
		{"mpv 0.37.0 Copyright © 2000-2023 mpv/MPlayer/mplayer2 projects\n", "0.37.0"},
	}
	for _, c := range cases {
		_, _, full, err := parseMpvVersion(c.out)
		if err != nil {
			t.Fatalf("parseMpvVersion(%q): %v", c.out, err)
		}
		if full != c.want {
			t.Fatalf("parseMpvVersion(%q) = %q, want %q", c.out, full, c.want)
		}
		if !mpvVersionOK(full) {
			t.Fatalf("mpvVersionOK(%q) = false, want true", full)
		}
	}
}
