// SPDX-License-Identifier: MPL-2.0
package player

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// visualizer.go — the music-player visualizer data source (M2,
// design docs/music-player-design.md §9, spike
// docs/music-visualizer-spike.md).
//
// mpv's JSON IPC gives no audio levels or spectrum (§9.1), so
// the data comes from two ffmpeg sidecars reading the same
// loopback playback URL as mpv — analysis only, no sound:
//
//   - levels: astats + four ametadata prints (Overall RMS /
//     Peak, channel 1 / 2 RMS), stdout, line by line.
//   - spectrum: showspectrum 64x16, fps=30, raw gray video,
//     stdout, one 1024-byte frame per video frame.
//
// The commands below are the spike's corrected ones — NOT the
// §9.2 draft, which does not work on ffmpeg 8.1.2:
//
//   - ametadata MUST have direct=1, or stdout stays fully
//     buffered and the first line arrives ~10s late.
//   - showspectrum MUST go through -filter_complex + -map
//     "[v]": -af leaves the A→V filter with no video stream to
//     map ("Output file does not contain any stream").
//   - showspectrum runs at ~1435 fps unthrottled; fps=fps=30
//     is part of the filter chain.
//   - ametadata key= is a literal match, not a regex: one key
//     per ametadata instance, four instances in series.
//   - the first frame's values are -inf (seek landed on a
//     partial frame): discarded, never shown.
//
// Both sidecars run ONLY while the visualizer (or the VU player
// style, which needs the same levels) is open: starting one
// doubles the download for the track, stopping kills both
// processes at once — no orphan ffmpeg. The sidecars are fully
// independent of mpv: one dying only stops the picture, never
// the music. Pause is SIGSTOP / SIGCONT (no restart, no gap);
// seek / track change restarts both at the new position.
//
// The frontend polls VisualizerState at 100ms while the
// visualizer or the VU style is active; nothing here pushes.

// ffmpegSearchPaths are the Homebrew locations checked before
// the PATH fallback (same idea as findMpv's mpvSearchPaths).
var ffmpegSearchPaths = []string{
	"/opt/homebrew/bin/ffmpeg",
	"/usr/local/bin/ffmpeg",
}

// findFfmpeg locates the ffmpeg binary: the directory of the
// configured mpv path first (brew installs mpv and ffmpeg
// side by side, so a custom mpv path usually has a sibling
// ffmpeg), then the two Homebrew locations, then PATH. A GUI
// app launched from Finder never sees the user's shell PATH,
// so PATH is only the last resort — never the only one.
func findFfmpeg(mpvPath string) (string, error) {
	if strings.TrimSpace(mpvPath) != "" {
		if p := filepath.Join(filepath.Dir(strings.TrimSpace(mpvPath)), "ffmpeg"); statExecutable(p) {
			return p, nil
		}
	}
	for _, p := range ffmpegSearchPaths {
		if statExecutable(p) {
			return p, nil
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("找不到 ffmpeg：音乐可视化需要 ffmpeg 分析音频（装 mpv 时一般会一起装上：macOS 请运行 brew install ffmpeg，或重装 mpv；也可以在设置里把 mpv 路径指到与 ffmpeg 同一个文件夹）")
}

func statExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
}

// levelsArgs builds the level sidecar's command line (spike
// §2.4, exact): -re reads in real time, -ss seeks to the
// current position before the input, and the four ametadata
// prints (each direct=1) write one key per audio frame to
// stdout. -f null - discards the audio itself.
func levelsArgs(ffmpeg, url string, pos float64) []string {
	filter := "astats=metadata=1:reset=10," +
		"ametadata=print:key=lavfi.astats.Overall.RMS_level:file=-:direct=1," +
		"ametadata=print:key=lavfi.astats.Overall.Peak_level:file=-:direct=1," +
		"ametadata=print:key=lavfi.astats.1.RMS_level:file=-:direct=1," +
		"ametadata=print:key=lavfi.astats.2.RMS_level:file=-:direct=1"
	return []string{
		"-hide_banner", "-loglevel", "error",
		"-re", "-ss", strconv.FormatFloat(pos, 'f', 3, 64),
		"-i", url,
		"-af", filter,
		"-f", "null", "-",
	}
}

// spectrumArgs builds the spectrum sidecar's command line
// (spike §3.3, exact): showspectrum through -filter_complex
// (it is an A→V filter, -af cannot map it), fps=fps=30 to
// throttle the ~1435 fps native rate, raw gray video on
// stdout — one 64x16 frame per video frame (1024 bytes).
// The x-th spectrum band is the mean of column x over the 16
// rows; the raw column means top out around 42/255 (spike
// §3.2), so the reader normalizes against a running maximum
// instead of treating the gray value as 0–1.
func spectrumArgs(ffmpeg, url string, pos float64) []string {
	return []string{
		"-hide_banner", "-loglevel", "error",
		"-re", "-ss", strconv.FormatFloat(pos, 'f', 3, 64),
		"-i", url,
		"-filter_complex", "[0:a]showspectrum=s=64x16:mode=separate,fps=fps=30[v]",
		"-map", "[v]",
		"-f", "rawvideo", "-pix_fmt", "gray", "-",
	}
}

// spectrumFrameBytes is one showspectrum frame: 64 columns x
// 16 rows of gray, row-major.
const spectrumFrameBytes = 64 * 16

// levelLineRe finds one astats key=value anywhere in a line
// (the ametadata output is `lavfi.astats.<scope>.<key>=<dB>`;
// matching by substring keeps the parse working even if a
// future ffmpeg prefixes the line).
var levelLineRe = regexp.MustCompile(`lavfi\.astats\.(Overall|1|2)\.(RMS_level|Peak_level)=(-inf|[-+0-9.eE]+)`)

// parseLevelLine extracts one (scope, key, dB) triple from an
// ametadata output line. ok=false means the line carries no
// level (frame header, banner, progress). -inf (the first,
// partial frame after a seek) parses as -Inf and the caller
// discards it.
func parseLevelLine(line string) (scope, key string, db float64, ok bool) {
	m := levelLineRe.FindStringSubmatch(line)
	if m == nil {
		return "", "", 0, false
	}
	if m[3] == "-inf" {
		return m[1], m[2], math.Inf(-1), true
	}
	v, err := strconv.ParseFloat(m[3], 64)
	if err != nil {
		return "", "", 0, false
	}
	return m[1], m[2], v, true
}

// spectrumFrameToBands turns one 1024-byte gray frame into 64
// band values in 0..1: each band is its column's mean over
// the 16 rows, divided by 255.
func spectrumFrameToBands(frame []byte) [64]float64 {
	var bands [64]float64
	for x := 0; x < 64; x++ {
		sum := 0
		for y := 0; y < 16; y++ {
			sum += int(frame[y*64+x])
		}
		bands[x] = float64(sum) / 16 / 255
	}
	return bands
}

// VisualizerLevels is the latest level sample, in dB: per-
// channel RMS plus the overall peak. A mono file has no
// channel 2: RightRMS then falls back to the overall RMS
// (spike §2.4). Zero values mean "no sample yet" — the
// frontend must not draw them as silence; VisualizerState's
// UpdatedAt tells whether the data is fresh.
type VisualizerLevels struct {
	LeftRMS  float64 `json:"leftRms"`
	RightRMS float64 `json:"rightRms"`
	Peak     float64 `json:"peak"`
}

// VisualizerState is what the frontend's 100ms poll reads:
// only visualizer data, never the whole PlayerState. Running
// is false when no sidecar is up (never started, stopped, or
// died — Error then says why, in human words). ReferenceDB
// is the auto reference for the VU meter: the loudest Overall
// RMS seen since this track started, so 0 VU tracks the
// song's own loudness (design §7.2). UpdatedAt is the Unix
// millisecond of the last level or spectrum sample: the
// frontend freezes the picture (never invents bars) when it
// goes stale.
type VisualizerState struct {
	Running     bool             `json:"running"`
	Error       string           `json:"error,omitempty"`
	Levels      VisualizerLevels `json:"levels"`
	Spectrum    [64]float64      `json:"spectrum"`
	ReferenceDB float64          `json:"referenceDb"`
	UpdatedAt   int64            `json:"updatedAt"`
}

// Visualizer owns the two ffmpeg sidecars. All fields are
// guarded by mu; the reader goroutines only touch state
// through the locked apply methods, and a generation counter
// keeps a dead process from an old start from marking a new
// one dead.
type Visualizer struct {
	mu        sync.Mutex
	mpvPath   func() string // configured mpv path ("" = auto)
	ffmpeg    string        // resolved ffmpeg path ("" = unresolved)
	logf      func(format string, args ...any)
	gen       uint64
	running   bool
	paused    bool
	levelsCmd *exec.Cmd
	specCmd   *exec.Cmd
	stopCh    chan struct{}
	doneCh    chan struct{} // closed when both readers exit
	// Raw level parts: per-channel RMS is preferred, but a
	// mono file has no channel 2 — State() falls back to the
	// overall RMS for a channel whose key never arrived (a
	// zero dB value is real data, never a "not seen" flag).
	overallRMS float64
	ch1RMS     float64
	ch2RMS     float64
	hasCh1     bool
	hasCh2     bool
	peak       float64
	spectrum   [64]float64
	specMax    float64 // running max raw band, for normalization
	refDB      float64 // running max Overall RMS for this track
	updated    time.Time
	lastErr    string
}

// newVisualizer builds a stopped Visualizer. mpvPath may be
// nil (tests); ffmpeg is resolved lazily on Start so a
// mid-session install is picked up.
func newVisualizer(mpvPath func() string, logf func(format string, args ...any)) *Visualizer {
	if logf == nil {
		logf = func(format string, args ...any) {}
	}
	return &Visualizer{mpvPath: mpvPath, logf: logf, refDB: -60}
}

// ffmpegPath resolves (and caches) the ffmpeg binary.
func (v *Visualizer) ffmpegPath() (string, error) {
	v.mu.Lock()
	if v.ffmpeg != "" {
		p := v.ffmpeg
		v.mu.Unlock()
		return p, nil
	}
	mpv := ""
	if v.mpvPath != nil {
		mpv = v.mpvPath()
	}
	v.mu.Unlock()
	p, err := findFfmpeg(mpv)
	if err != nil {
		return "", err
	}
	v.mu.Lock()
	v.ffmpeg = p
	v.mu.Unlock()
	return p, nil
}

// Start launches both sidecars on url at pos seconds. A
// running pair is restarted at the new position (seek / track
// change). paused starts the pair already stopped (SIGSTOP):
// the caller (Service) passes mpv's pause state so a paused
// song never shows a moving picture.
func (v *Visualizer) Start(url string, pos float64, paused bool) error {
	if strings.TrimSpace(url) == "" {
		return fmt.Errorf("可视化启动失败：没有可分析的播放链接")
	}
	ffmpeg, err := v.ffmpegPath()
	if err != nil {
		// Record the failure too: State() must say why the
		// picture never started, not just the Start error.
		v.mu.Lock()
		v.lastErr = err.Error()
		v.mu.Unlock()
		return err
	}
	v.mu.Lock()
	// Stop any running pair first (same lock: stopLocked
	// expects mu held).
	v.stopLocked()
	v.gen++
	gen := v.gen
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	v.stopCh, v.doneCh = stopCh, doneCh
	v.overallRMS, v.ch1RMS, v.ch2RMS = 0, 0, 0
	v.hasCh1, v.hasCh2, v.peak = false, false, 0
	v.spectrum = [64]float64{}
	v.specMax = 0
	v.refDB = -60
	v.updated = time.Time{}
	v.lastErr = ""
	v.paused = paused
	v.running = true
	lvlArgs := levelsArgs(ffmpeg, url, pos)
	specArgs := spectrumArgs(ffmpeg, url, pos)
	v.mu.Unlock()

	lvlCmd := exec.Command(ffmpeg, lvlArgs...)
	lvlOut, err := lvlCmd.StdoutPipe()
	if err != nil {
		v.failStart(gen, fmt.Errorf("可视化启动失败：%v", err))
		return fmt.Errorf("可视化启动失败：%v", err)
	}
	lvlCmd.Stderr = nil // progress goes nowhere; never a pipe
	specCmd := exec.Command(ffmpeg, specArgs...)
	specOut, err := specCmd.StdoutPipe()
	if err != nil {
		v.failStart(gen, fmt.Errorf("可视化启动失败：%v", err))
		return fmt.Errorf("可视化启动失败：%v", err)
	}
	specCmd.Stderr = nil
	if err := lvlCmd.Start(); err != nil {
		v.failStart(gen, fmt.Errorf("可视化启动失败：ffmpeg 打不开这首歌：%v", err))
		return fmt.Errorf("可视化启动失败：ffmpeg 打不开这首歌：%v", err)
	}
	if err := specCmd.Start(); err != nil {
		_ = lvlCmd.Process.Kill()
		_ = lvlCmd.Wait()
		v.failStart(gen, fmt.Errorf("可视化启动失败：ffmpeg 打不开这首歌：%v", err))
		return fmt.Errorf("可视化启动失败：ffmpeg 打不开这首歌：%v", err)
	}
	v.mu.Lock()
	// A concurrent Stop may have landed while spawning: if
	// this generation is already dead, kill what just
	// started instead of leaking it, and close doneCh (no
	// watch goroutine exists yet on this path).
	if v.gen != gen || !v.running {
		v.mu.Unlock()
		_ = lvlCmd.Process.Kill()
		_ = specCmd.Process.Kill()
		_ = lvlCmd.Wait()
		_ = specCmd.Wait()
		close(doneCh)
		return fmt.Errorf("可视化已停止")
	}
	v.levelsCmd, v.specCmd = lvlCmd, specCmd
	v.mu.Unlock()

	if paused {
		v.Pause()
	}
	go v.readLevels(gen, lvlOut, stopCh)
	go v.readSpectrum(gen, specOut, stopCh)
	go v.watchPair(gen, lvlCmd, specCmd, doneCh)
	return nil
}

// failStart marks a start that died before the readers were
// up, so State() reports the reason instead of pretending
// the picture is live. No watch goroutine exists on this path,
// so it also closes doneCh (Stop waits on it).
func (v *Visualizer) failStart(gen uint64, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gen != gen {
		return
	}
	v.running = false
	v.lastErr = err.Error()
	if v.doneCh != nil {
		close(v.doneCh)
		v.doneCh = nil
	}
}

// watchPair waits for the first ffmpeg process to exit, kills
// the sibling so the pair dies together, then reports the
// death. A process that exits on its own (not via Stop) is a
// dead sidecar: the picture stops, the music does not. A
// SIGSTOP-paused ffmpeg is still alive (Wait only returns on
// exit), so a pause can never land here.
func (v *Visualizer) watchPair(gen uint64, lvlCmd, specCmd *exec.Cmd, doneCh chan struct{}) {
	exited := make(chan error, 2)
	go func() { exited <- lvlCmd.Wait() }()
	go func() { exited <- specCmd.Wait() }()
	firstErr := <-exited
	// One side is gone: kill the other so a half-dead pair
	// never leaves one stale data source behind. Killing an
	// already-exited process is a no-op, so signal both and
	// let the second Wait sort it out.
	for _, cmd := range []*exec.Cmd{lvlCmd, specCmd} {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	<-exited // wait for the sibling to actually exit
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gen != gen || !v.running {
		close(doneCh)
		return
	}
	v.running = false
	v.levelsCmd, v.specCmd = nil, nil
	reason := "ffmpeg 已退出，可视化已停止（音乐继续播放）"
	if firstErr != nil {
		reason = fmt.Sprintf("ffmpeg 已退出（%v），可视化已停止（音乐继续播放）", firstErr)
	}
	v.lastErr = reason
	v.logf("visualizer: sidecar exited: %v", firstErr)
	close(doneCh)
}

// readLevels parses the level sidecar's stdout until it ends
// or Stop closes stopCh.
func (v *Visualizer) readLevels(gen uint64, r io.Reader, stopCh chan struct{}) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	for sc.Scan() {
		select {
		case <-stopCh:
			return
		default:
		}
		v.applyLevelLine(gen, sc.Text())
	}
}

// applyLevelLine folds one ametadata line into the latest
// sample. -inf (first partial frame) is discarded. Channel 2
// is missing on mono files: RightRMS then follows Overall.
// The auto reference tracks the loudest Overall RMS seen.
func (v *Visualizer) applyLevelLine(gen uint64, line string) {
	scope, key, db, ok := parseLevelLine(line)
	if !ok || math.IsInf(db, -1) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gen != gen || !v.running {
		return
	}
	switch scope {
	case "Overall":
		switch key {
		case "RMS_level":
			v.overallRMS = db
			if db > v.refDB {
				v.refDB = db
			}
		case "Peak_level":
			v.peak = db
		}
	case "1":
		if key == "RMS_level" {
			v.ch1RMS = db
			v.hasCh1 = true
		}
	case "2":
		if key == "RMS_level" {
			v.ch2RMS = db
			v.hasCh2 = true
		}
	}
	v.updated = time.Now()
}

// readSpectrum parses the spectrum sidecar's stdout, one
// 1024-byte frame at a time, until it ends or Stop closes
// stopCh.
func (v *Visualizer) readSpectrum(gen uint64, r io.Reader, stopCh chan struct{}) {
	frame := make([]byte, spectrumFrameBytes)
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		if _, err := io.ReadFull(r, frame); err != nil {
			return
		}
		v.applySpectrumFrame(gen, frame)
	}
}

// applySpectrumFrame folds one frame into the latest 64
// bands. Normalization is against a running maximum with a
// slow decay, so the bars fill the range on any track (the
// raw gray values top out around 42/255 — spike §3.2 — and
// must never be drawn as 0–1 directly).
func (v *Visualizer) applySpectrumFrame(gen uint64, frame []byte) {
	raw := spectrumFrameToBands(frame)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gen != gen || !v.running {
		return
	}
	maxRaw := 0.0
	for _, b := range raw {
		if b > maxRaw {
			maxRaw = b
		}
	}
	if maxRaw > v.specMax {
		v.specMax = maxRaw
	} else {
		// Slow decay (~3% per second at 30 fps) so a quiet
		// passage after a loud one re-fills the range.
		v.specMax *= 0.999
	}
	if v.specMax > 0 {
		for i, b := range raw {
			n := b / v.specMax
			if n > 1 {
				n = 1
			}
			v.spectrum[i] = n
		}
	}
	v.updated = time.Now()
}

// Pause freezes both sidecars with SIGSTOP (spike §5.3): no
// restart, no gap in the picture when playback resumes.
func (v *Visualizer) Pause() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.running || v.paused {
		return
	}
	v.paused = true
	v.signalLocked(syscall.SIGSTOP)
}

// Resume thaws both sidecars with SIGCONT.
func (v *Visualizer) Resume() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.running || !v.paused {
		return
	}
	v.paused = false
	v.signalLocked(syscall.SIGCONT)
}

// signalLocked signals both live processes (mu held); a dead
// process's error is ignored — the watch goroutine reports
// the death instead.
func (v *Visualizer) signalLocked(sig syscall.Signal) {
	for _, cmd := range []*exec.Cmd{v.levelsCmd, v.specCmd} {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Signal(sig)
		}
	}
}

// Stop kills both sidecars at once and waits for the readers
// to exit. Safe to call when nothing is running. No orphan
// ffmpeg may survive: the processes are killed, then the
// done channel is awaited (bounded, so a wedged ffmpeg
// cannot hang Stop forever).
func (v *Visualizer) Stop() {
	v.mu.Lock()
	v.stopLocked()
	doneCh := v.doneCh
	v.mu.Unlock()
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
		}
	}
}

// stopLocked kills the pair (mu held) and marks it stopped.
// The watch goroutine sees running=false and only closes
// doneCh.
func (v *Visualizer) stopLocked() {
	if !v.running && v.levelsCmd == nil && v.specCmd == nil {
		return
	}
	v.running = false
	v.paused = false
	if v.stopCh != nil {
		// Closing twice panics: stopLocked only runs once
		// per generation (running flips false first), and
		// Start replaces stopCh after stopping.
		close(v.stopCh)
		v.stopCh = nil
	}
	for _, cmd := range []*exec.Cmd{v.levelsCmd, v.specCmd} {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	v.levelsCmd, v.specCmd = nil, nil
}

// Running reports whether the pair is up.
func (v *Visualizer) Running() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.running
}

// levelsLeft is the left channel RMS: channel 1 when its key
// arrived, else the overall RMS (mono files have no channel
// keys at all — spike §2.4). Callers hold mu.
func (v *Visualizer) levelsLeft() float64 {
	if v.hasCh1 {
		return v.ch1RMS
	}
	return v.overallRMS
}

// levelsRight is the right channel RMS: channel 2 when its
// key arrived, else the overall RMS. Callers hold mu.
func (v *Visualizer) levelsRight() float64 {
	if v.hasCh2 {
		return v.ch2RMS
	}
	return v.overallRMS
}

// State snapshots the latest data for the frontend's 100ms
// poll. It never blocks on ffmpeg and never invents data: no
// sample yet means zero levels and a zero spectrum.
func (v *Visualizer) State() VisualizerState {
	v.mu.Lock()
	defer v.mu.Unlock()
	st := VisualizerState{
		Running:     v.running,
		Error:       v.lastErr,
		Levels:      VisualizerLevels{LeftRMS: v.levelsLeft(), RightRMS: v.levelsRight(), Peak: v.peak},
		Spectrum:    v.spectrum,
		ReferenceDB: v.refDB,
	}
	if !v.updated.IsZero() {
		st.UpdatedAt = v.updated.UnixMilli()
	}
	return st
}
