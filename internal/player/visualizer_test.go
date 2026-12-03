// SPDX-License-Identifier: MPL-2.0
package player

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// visualizer_test.go — the music visualizer (M2): level /
// spectrum parsing against the spike report's real sample
// formats, ffmpeg discovery, and the sidecar lifecycle
// against real ffmpeg. Service-level coverage (sidecar death
// while mpv keeps playing, seek/track-change restarts) lives
// in real_mpv_test.go (TestRealMpvVisualizer).

func TestParseLevelLine(t *testing.T) {
	// Spike §2.1/§2.3 samples, verbatim (including the
	// bracketed prefix form, which the regex must survive).
	cases := []struct {
		line       string
		scope, key string
		db         float64
	}{
		{"lavfi.astats.Overall.RMS_level=-21.986028", "Overall", "RMS_level", -21.986028},
		{"lavfi.astats.Overall.Peak_level=-14.111187", "Overall", "Peak_level", -14.111187},
		{"lavfi.astats.1.RMS_level=-15.997715", "1", "RMS_level", -15.997715},
		{"lavfi.astats.2.RMS_level=-40.175239", "2", "RMS_level", -40.175239},
		{"[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.RMS_level=-21.986028", "1", "RMS_level", -21.986028},
		{"frame:0    pts:0       pts_time:0", "", "", 0},
		{"lavfi.astats.Overall.RMS_level=-inf", "Overall", "RMS_level", math.Inf(-1)},
		{"lavfi.astats.Overall.Number_of_samples=1152", "", "", 0},
		{"garbage line", "", "", 0},
	}
	for _, c := range cases {
		scope, key, db, ok := parseLevelLine(c.line)
		if c.scope == "" {
			if ok {
				t.Fatalf("parseLevelLine(%q) = ok, want no match", c.line)
			}
			continue
		}
		if !ok || scope != c.scope || key != c.key || db != c.db {
			t.Fatalf("parseLevelLine(%q) = (%q, %q, %v, %v), want (%q, %q, %v, true)",
				c.line, scope, key, db, ok, c.scope, c.key, c.db)
		}
	}
}

func TestSpectrumFrameToBands(t *testing.T) {
	frame := make([]byte, spectrumFrameBytes)
	for y := 0; y < 16; y++ {
		frame[y*64+0] = 255 // column 0: full
		frame[y*64+1] = 128 // column 1: half
		frame[y*64+2] = 42  // column 2: the spike's observed ceiling
	}
	bands := spectrumFrameToBands(frame)
	if bands[0] != 1 {
		t.Fatalf("bands[0] = %v, want 1", bands[0])
	}
	if math.Abs(bands[1]-128.0/255) > 1e-9 {
		t.Fatalf("bands[1] = %v, want %v", bands[1], 128.0/255)
	}
	if math.Abs(bands[2]-42.0/255) > 1e-9 {
		t.Fatalf("bands[2] = %v, want %v", bands[2], 42.0/255)
	}
	for i := 3; i < 64; i++ {
		if bands[i] != 0 {
			t.Fatalf("bands[%d] = %v, want 0", i, bands[i])
		}
	}
}

func TestVisualizerApplyLevels(t *testing.T) {
	v := newVisualizer(nil, nil)
	v.running = true // unit-level feed: no sidecar, so mark it live
	// Stereo: per-channel keys win; the first frame's -inf
	// is discarded and never becomes the reference.
	v.applyLevelLine(0, "lavfi.astats.Overall.RMS_level=-inf")
	v.applyLevelLine(0, "lavfi.astats.Overall.RMS_level=-20.0")
	v.applyLevelLine(0, "lavfi.astats.Overall.Peak_level=-12.0")
	v.applyLevelLine(0, "lavfi.astats.1.RMS_level=-16.0")
	v.applyLevelLine(0, "lavfi.astats.2.RMS_level=-40.0")
	st := v.State()
	if st.Levels.LeftRMS != -16 || st.Levels.RightRMS != -40 || st.Levels.Peak != -12 {
		t.Fatalf("levels = %+v, want L=-16 R=-40 Peak=-12", st.Levels)
	}
	if st.ReferenceDB != -20 {
		t.Fatalf("reference = %v, want -20 (loudest Overall RMS)", st.ReferenceDB)
	}
	// Mono: no channel keys — both channels fall back to
	// Overall (spike §2.4).
	v2 := newVisualizer(nil, nil)
	v2.running = true
	v2.applyLevelLine(0, "lavfi.astats.Overall.RMS_level=-18.5")
	v2.applyLevelLine(0, "lavfi.astats.Overall.Peak_level=-10.0")
	st2 := v2.State()
	if st2.Levels.LeftRMS != -18.5 || st2.Levels.RightRMS != -18.5 || st2.Levels.Peak != -10 {
		t.Fatalf("mono levels = %+v, want L=R=-18.5 Peak=-10", st2.Levels)
	}
	// A stale generation never writes (restarted pair's
	// late lines cannot corrupt the new one).
	v.applyLevelLine(999, "lavfi.astats.1.RMS_level=-1.0")
	if got := v.State().Levels.LeftRMS; got != -16 {
		t.Fatalf("stale-gen line changed LeftRMS to %v", got)
	}
}

func TestVisualizerApplySpectrumNormalization(t *testing.T) {
	v := newVisualizer(nil, nil)
	v.running = true // unit-level feed: no sidecar, so mark it live
	// All-zero frame: no division by zero, bands stay 0.
	frame := make([]byte, spectrumFrameBytes)
	v.applySpectrumFrame(0, frame)
	for i, b := range v.State().Spectrum {
		if b != 0 {
			t.Fatalf("zero frame: spectrum[%d] = %v, want 0", i, b)
		}
	}
	// A frame whose loudest column is 42/255 (the spike's
	// observed ceiling): normalization stretches it to 1 —
	// the raw gray value is never drawn as 0–1 directly.
	for y := 0; y < 16; y++ {
		frame[y*64+0] = 42
		frame[y*64+1] = 21
	}
	v.applySpectrumFrame(0, frame)
	st := v.State()
	if st.Spectrum[0] != 1 {
		t.Fatalf("spectrum[0] = %v, want 1 (normalized to running max)", st.Spectrum[0])
	}
	if math.Abs(st.Spectrum[1]-0.5) > 1e-9 {
		t.Fatalf("spectrum[1] = %v, want 0.5", st.Spectrum[1])
	}
	// A later, quieter frame keeps the old max (one frame of
	// decay barely moves it): the same 21-gray column still
	// reads ~0.5, not 1.
	for y := 0; y < 16; y++ {
		frame[y*64+0] = 0
		frame[y*64+1] = 21
	}
	v.applySpectrumFrame(0, frame)
	if got := v.State().Spectrum[1]; got < 0.49 || got > 0.55 {
		t.Fatalf("after quiet frame: spectrum[1] = %v, want ~0.5", got)
	}
	// And the slow decay re-fills the range: 300 quiet frames
	// (0.999^300 ≈ 0.74) pull the same column up past 0.6.
	for i := 0; i < 300; i++ {
		v.applySpectrumFrame(0, frame)
	}
	if got := v.State().Spectrum[1]; got <= 0.6 {
		t.Fatalf("after 300 quiet frames: spectrum[1] = %v, want > 0.6 (decay)", got)
	}
}

func TestNormalizeReplayGain(t *testing.T) {
	for in, want := range map[string]string{
		"track": "track", "album": "album", "off": "no",
		"": "track", "bogus": "track", " TRACK ": "track",
	} {
		if got := normalizeReplayGain(in); got != want {
			t.Fatalf("normalizeReplayGain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSpawnArgsReplayGain(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"track", "--replaygain=track"},
		{"album", "--replaygain=album"},
		{"off", "--replaygain=no"},
		{"", "--replaygain=track"},
		{"bogus", "--replaygain=track"},
	} {
		args, err := spawnArgs("/tmp/x.sock", "", "song", 0, false, true, c.in, nil, "http://u")
		if err != nil {
			t.Fatalf("spawnArgs(%q): %v", c.in, err)
		}
		if joined := strings.Join(args, " "); !strings.Contains(joined, c.want) {
			t.Fatalf("spawnArgs(%q) = %q, want %q", c.in, joined, c.want)
		}
		// --input-media-keys=yes rides the audio branch in
		// every mode (M2: the flag must be in the args, not
		// just in a comment — the macOS key delivery itself
		// can only be checked on a real Mac).
		args2, err := spawnArgs("/tmp/x.sock", "", "song", 0, false, true, c.in, nil, "http://u")
		if err != nil {
			t.Fatalf("spawnArgs(%q): %v", c.in, err)
		}
		if joined := strings.Join(args2, " "); !strings.Contains(joined, "--input-media-keys=yes") {
			t.Fatalf("spawnArgs(%q) = %q, want --input-media-keys=yes", c.in, joined)
		}
	}
}

func TestFindFfmpeg(t *testing.T) {
	dir := t.TempDir()
	// A sibling ffmpeg next to a configured mpv path wins.
	fake := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho fake\n"), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	if got, err := findFfmpeg(filepath.Join(dir, "mpv")); err != nil || got != fake {
		t.Fatalf("findFfmpeg(mpv sibling) = (%q, %v), want %q", got, err, fake)
	}
	// Without a sibling, the real ffmpeg on this VM is found
	// (PATH fallback — /usr/bin/ffmpeg here).
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skipf("no real ffmpeg on PATH: %v", err)
	}
	got, err := findFfmpeg("")
	if err != nil || got == "" {
		t.Fatalf("findFfmpeg(\"\") = (%q, %v), want the real ffmpeg", got, err)
	}
	// With ffmpeg hidden from every location, the error is
	// human (install guidance, not a bare "not found"). A
	// fresh empty dir for PATH: the temp dir above holds the
	// fake ffmpeg from the sibling case.
	emptyDir := t.TempDir()
	t.Setenv("PATH", emptyDir)
	if _, err := findFfmpeg(""); err == nil || !strings.Contains(err.Error(), "brew install ffmpeg") {
		t.Fatalf("findFfmpeg with no ffmpeg = %v, want install guidance", err)
	}
}

// visualizerTestFile is the real audio the sidecar lifecycle
// runs against. The file path doubles as the sidecar's input
// URL — ffmpeg reads a plain path the same way it reads the
// loopback HTTP URL (the URL form is covered by the real-mpv
// integration test, which hands the sidecar the same URL mpv
// plays from).
func visualizerTestFile(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skipf("ffmpeg not installed: %v", err)
	}
	dir := os.Getenv("ZYDRIVE_PLAYER_TESTDATA")
	if dir == "" {
		dir = "/tmp/player-test"
	}
	f := filepath.Join(dir, "test-song01.mp3")
	if _, err := os.Stat(f); err != nil {
		t.Skipf("test audio %s missing: %v", f, err)
	}
	return f
}

// waitVizStable waits until UpdatedAt stops moving: after a
// SIGSTOP the pipe can still hold seconds of buffered lines,
// so a fixed drain is not enough under load — stability
// (two samples 500ms apart equal) is the actual condition.
// Returns the stable timestamp.
func waitVizStable(t *testing.T, v *Visualizer, timeout time.Duration) int64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	prev := v.State().UpdatedAt
	prevAt := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		cur := v.State().UpdatedAt
		if cur == prev && time.Since(prevAt) >= 500*time.Millisecond {
			return cur
		}
		if cur != prev {
			prev, prevAt = cur, time.Now()
		}
	}
	t.Fatalf("visualizer: UpdatedAt never stabilized (last %d)", v.State().UpdatedAt)
	return 0
}

// waitViz waits until cond holds on the visualizer state, or
// fails the test. Levels flow at ~40 frames/s (mp3), spectrum
// at 30 fps — both should show within a few seconds.
func waitViz(t *testing.T, v *Visualizer, timeout time.Duration, what string, cond func(VisualizerState) bool) VisualizerState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var st VisualizerState
	for time.Now().Before(deadline) {
		st = v.State()
		if cond(st) {
			return st
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("visualizer: %s not reached within %s (last state: %+v)", what, timeout, st)
	return st
}

func TestVisualizerLifecycle(t *testing.T) {
	f := visualizerTestFile(t)
	v := newVisualizer(nil, nil)
	t.Cleanup(v.Stop)

	if err := v.Start(f, 5, false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Levels flow: RMS is real music data (negative dB, not
	// zero), and the auto reference tracks the loudest frame.
	st := waitViz(t, v, 10*time.Second, "levels flowing", func(st VisualizerState) bool {
		return st.Running && st.UpdatedAt > 0 &&
			st.Levels.LeftRMS < 0 && st.Levels.LeftRMS > -60 &&
			st.ReferenceDB <= 0 && st.ReferenceDB > -60
	})
	t.Logf("levels: L=%.1f R=%.1f peak=%.1f ref=%.1f",
		st.Levels.LeftRMS, st.Levels.RightRMS, st.Levels.Peak, st.ReferenceDB)
	// Spectrum flows: at least one band is non-zero, and no
	// band ever exceeds the normalized 0–1 range.
	st = waitViz(t, v, 10*time.Second, "spectrum flowing", func(st VisualizerState) bool {
		for _, b := range st.Spectrum {
			if b > 0 {
				return true
			}
		}
		return false
	})
	for i, b := range st.Spectrum {
		if b < 0 || b > 1 {
			t.Fatalf("spectrum[%d] = %v, want 0..1", i, b)
		}
	}
	t.Logf("spectrum: max band %.2f", maxBand(st.Spectrum))

	// Pause: the sample timestamp freezes (SIGSTOP, spike
	// §5.1). waitVizStable waits for the pipe to actually
	// drain — a fixed sleep flakes under load.
	v.Pause()
	frozen := waitVizStable(t, v, 5*time.Second)
	time.Sleep(700 * time.Millisecond)
	if got := v.State().UpdatedAt; got != frozen {
		t.Fatalf("paused: UpdatedAt moved %d -> %d, want frozen", frozen, got)
	}
	if !v.Running() {
		t.Fatalf("paused: Running = false, want true (pause must not kill the pair)")
	}
	// Resume: data flows again (SIGCONT).
	v.Resume()
	waitViz(t, v, 10*time.Second, "levels flowing after resume", func(st VisualizerState) bool {
		return st.Running && st.UpdatedAt > frozen
	})

	// Seek restart: Start at a new position restarts the pair
	// (same call the Service uses on Seek / track change).
	if err := v.Start(f, 30, false); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	waitViz(t, v, 10*time.Second, "levels flowing after seek restart", func(st VisualizerState) bool {
		return st.Running && st.UpdatedAt > 0
	})

	// Stop: no ffmpeg from this pair may survive. Poll
	// briefly — under load the reaping can lag the Stop
	// return by a little.
	v.Stop()
	if v.Running() {
		t.Fatalf("after Stop: Running = true")
	}
	for _, pat := range []string{"ametadata=print", "showspectrum=s=64x16"} {
		deadline := time.Now().Add(3 * time.Second)
		for {
			out, _ := exec.Command("pgrep", "-f", pat).Output()
			if len(out) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("ffmpeg sidecar still running after Stop (%s): %s", pat, out)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

func maxBand(s [64]float64) float64 {
	m := 0.0
	for _, b := range s {
		if b > m {
			m = b
		}
	}
	return m
}

// TestVisualizerStartMissingFfmpeg pins the honest error:
// no ffmpeg anywhere means Start fails with install guidance
// instead of a silent dead picture.
func TestVisualizerStartMissingFfmpeg(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	v := newVisualizer(nil, nil)
	err := v.Start("/tmp/player-test/test-song01.mp3", 0, false)
	if err == nil {
		v.Stop()
		t.Fatalf("Start with no ffmpeg = nil, want an error")
	}
	if !strings.Contains(err.Error(), "brew install ffmpeg") {
		t.Fatalf("Start with no ffmpeg = %q, want install guidance", err)
	}
	// And the state says so too: not running, error set.
	st := v.State()
	if st.Running || st.Error == "" {
		t.Fatalf("State after failed Start = %+v, want not running with an error", st)
	}
	t.Logf("missing-ffmpeg error: %v", err)
}
