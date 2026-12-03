// SPDX-License-Identifier: MPL-2.0
package player

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// service.go — the player service: mpv process + IPC + state
// machine (design §2/§3). One mpv process owns one playback
// session; the playlist lives in mpv (loadfile append-play),
// ZyDrive mirrors it for the UI. All state the frontend polls
// lives in memory (State()); nothing in State() ever talks IPC.

// observeProps are the mpv properties subscribed at connect
// time. Their changes arrive as property-change events.
var observeProps = []struct {
	id   int
	name string
}{
	{1, "time-pos"}, {2, "pause"}, {3, "duration"},
	{4, "playlist-pos"}, {5, "track-list"}, {6, "playlist"},
	{7, "chapter-list"}, {8, "sid"}, {9, "aid"},
	{10, "secondary-sid"}, {11, "volume"}, {12, "mute"},
	{13, "speed"}, {14, "fullscreen"}, {15, "ontop"},
	{16, "metadata"},
}

// Service is one player session manager.
type Service struct {
	deps Deps
	opts Options
	logf func(format string, args ...any)

	mu    sync.Mutex // guards everything below except runMu
	runMu sync.Mutex // serializes Play/Stop/... operations

	cmd      *exec.Cmd
	ipc      *ipcClient
	sockPath string
	oscPath  string
	logFile  *os.File
	waitCh   chan struct{}

	// sessionID identifies the current spawn; the process
	// monitor captures it so a late exit callback can never
	// clean up a newer session. cleaned marks the session
	// cleanup as done (replaces sync.Once, which cannot be
	// reset safely across spawns).
	sessionID uint64
	cleaned   bool

	// stopping is set by stopSessionLocked before it asks mpv
	// to quit: the monitor then knows the exit was requested
	// (Stop / Shutdown) and must not record an exit reason.
	// Cleared on every new spawn and every cleanup.
	stopping bool

	gen uint64 // bumped on every file load; guards subtitle loads

	// subsLoadedKey guards duplicate subtitle loads: the
	// file-loaded handling can run twice for one file (the
	// event plus the playback-active reconcile after
	// connect), and sub-add'ing the same sidecar twice would
	// list it twice. Keyed by (gen, ref).
	subsLoadedGen uint64
	subsLoadedRef string

	active bool
	st     PlayerState

	itemTokens []string // playback tokens, parallel to st.Playlist
	itemURLs   []string // playable URLs, parallel to st.Playlist
	origItems  []PlaylistItem
	origURLs   []string
	origTokens []string

	curSize   int64
	curMtime  time.Time
	curDirRef string

	pendingResume float64 // seek target for the next file-loaded, -1 = none
	recoveryTried bool
	lastPos       float64
	lastPosRef    string
	pauseOnNext   bool // episode timer: pause when the next file loads

	abA, abB *float64 // A-B loop points (mirrored into st.ABLoop)

	timerLastSeen     string
	progressLastWrite time.Time
	tickerStop        chan struct{}

	// viz is the music visualizer's ffmpeg sidecar pair (M2):
	// created lazily, only ever runs while the visualizer or
	// the VU player style is open on an audio session.
	viz *Visualizer

	mpvInstalled bool
	mpvVersion   string
	mpvPath      string
}

// New builds a Service. It does not probe for mpv: MpvStatus /
// Play do that on first use, so constructing the service never
// spawns a process.
func New(deps Deps) *Service { return NewWithOptions(deps, Options{}) }

// NewWithOptions builds a Service with test hooks (ExtraArgs).
func NewWithOptions(deps Deps, opts Options) *Service {
	logf := deps.Logf
	if logf == nil {
		logf = log.Printf
	}
	s := &Service{
		deps: deps, opts: opts, logf: logf,
		pendingResume: -1,
	}
	s.st.Speed = 1
	s.st.Volume = 100
	s.st.Loop = "off"
	s.st.Timer = "off"
	return s
}

// --- mpv status ---

// MpvStatus discovers mpv and checks its version (minimum
// 0.36). The result is cached for State().MpvInstalled.
func (s *Service) MpvStatus() PlayerMpvStatus {
	custom := ""
	if s.deps.MpvPath != nil {
		custom = s.deps.MpvPath()
	}
	path, err := findMpv(custom)
	if err != nil {
		return PlayerMpvStatus{Installed: false}
	}
	ver, err := mpvVersion(path)
	if err != nil {
		return PlayerMpvStatus{Installed: false, Path: path}
	}
	if !mpvVersionOK(ver) {
		return PlayerMpvStatus{Installed: false, Path: path, Version: ver}
	}
	s.mu.Lock()
	s.mpvInstalled, s.mpvVersion, s.mpvPath = true, ver, path
	s.mu.Unlock()
	return PlayerMpvStatus{Installed: true, Path: path, Version: ver}
}

// mpvBin returns the cached mpv path, discovering it first when
// needed.
func (s *Service) mpvBin() (string, error) {
	s.mu.Lock()
	path, ok := s.mpvPath, s.mpvInstalled
	s.mu.Unlock()
	if ok && path != "" {
		return path, nil
	}
	st := s.MpvStatus()
	if !st.Installed {
		if st.Version != "" {
			return "", fmt.Errorf("mpv 版本太低（%s），需要 0.36 或更高，请升级 mpv", st.Version)
		}
		return "", fmt.Errorf("未安装 mpv：macOS 请运行 brew install mpv，Linux 请运行 apt install mpv；也可以在设置里填写 mpv 路径")
	}
	return st.Path, nil
}

// --- session helpers ---

func (s *Service) isActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

// sessionAlive reports whether the mpv process is still up.
// A dead process with a not-yet-cleaned state counts as dead.
func (s *Service) sessionAlive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.cmd == nil || s.waitCh == nil {
		return false
	}
	select {
	case <-s.waitCh:
		return false
	default:
		return true
	}
}

func (s *Service) sameGen(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active && s.gen == gen
}

// requireIPC returns the live IPC client, or a plain Chinese
// error when nothing is playing. Callers never panic on a dead
// session.
func (s *Service) requireIPC() (*ipcClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.ipc == nil {
		return nil, fmt.Errorf("播放器未运行，请先播放一个视频")
	}
	return s.ipc, nil
}

// --- Play ---

// Play starts (or switches to) one file, building the playlist
// from its directory. resume=true resumes from the stored
// breakpoint when one counts as resumable (design §8).
func (s *Service) Play(ctx context.Context, mountID, ref, dirRef string, resume bool) error {
	var resumePos float64 = -1
	if resume {
		info, err := s.ResumeInfo(ctx, mountID, ref)
		if err != nil {
			return err
		}
		if info != nil {
			resumePos = info.Position
		}
	}
	return s.playAt(ctx, mountID, ref, dirRef, resumePos, "video")
}

// PlayAudio starts (or switches to) one audio file (music
// player M1): the same playAt as video, with kind=audio — an
// audio-mode mpv (no window, no OSC script), an audio queue,
// and the audio resume thresholds.
func (s *Service) PlayAudio(ctx context.Context, mountID, ref, dirRef string, resume bool) error {
	var resumePos float64 = -1
	if resume {
		info, err := s.ResumeInfo(ctx, mountID, ref)
		if err != nil {
			return err
		}
		if info != nil {
			resumePos = info.Position
		}
	}
	return s.playAt(ctx, mountID, ref, dirRef, resumePos, "audio")
}

// PlayAt starts one file at an absolute position in seconds.
// It routes by file type (music player M1): the frontend's
// resume paths (ResumePrompt, 继续听) all come through here,
// so an audio breakpoint must land in an audio session, not a
// video one. The kind is read off the live file name (Stat),
// not the ref — ID-type mounts (Google Drive, …) carry
// opaque refs with no extension to judge by. A Stat failure
// leaves the kind at video; playAt then fails with the same
// "找不到这个文件" error it would have anyway.
func (s *Service) PlayAt(ctx context.Context, mountID, ref, dirRef string, positionSec float64) error {
	if positionSec < 0 {
		positionSec = 0
	}
	kind := "video"
	if s.deps.Stat != nil {
		if _, _, name, err := s.deps.Stat(ctx, mountID, ref); err == nil && isAudioFile(name) {
			kind = "audio"
		}
	}
	return s.playAt(ctx, mountID, ref, dirRef, positionSec, kind)
}

// currentKind reads the running session's kind ("video" or
// "audio"; "" when nothing is running).
func (s *Service) currentKind() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Kind
}

func (s *Service) playAt(ctx context.Context, mountID, ref, dirRef string, positionSec float64, kind string) error {
	s.runMu.Lock()
	defer s.runMu.Unlock()

	if _, err := s.mpvBin(); err != nil {
		return err
	}
	if s.deps.Stat == nil || s.deps.PlaybackURL == nil {
		return fmt.Errorf("播放器没有接好网盘（缺少 Stat/PlaybackURL），无法播放")
	}
	size, mtime, name, err := s.deps.Stat(ctx, mountID, ref)
	if err != nil {
		return fmt.Errorf("播放失败：找不到这个文件：%v", err)
	}

	// Build the playlist from the directory (design §9): every
	// video file in listing order for video, every audio file
	// for audio; the requested file is the start index. A
	// Browse failure degrades to a one-item queue instead of
	// failing playback of the file itself.
	items, idx := s.buildPlaylist(ctx, mountID, ref, dirRef, name, kind == "audio")

	// A dead session lingers (process exited, cleanup not yet
	// run): clear it BEFORE minting, so its cleanup revokes
	// the old tokens — never the new ones minted below. No
	// exit reason here: whatever ended it already recorded
	// its own (or none, if Stop did it).
	if !s.sessionAlive() {
		s.cleanupSession(s.currentSessionID(), "")
	}

	// A live session of the other kind must die first: an
	// audio session runs mpv without a window or the OSC
	// script, a video session with them — reusing the process
	// would keep the wrong flags. Same-kind switches reuse
	// the running mpv (loadfile replace), as before. One
	// Service, one session, one kind (design §3.4).
	if s.sessionAlive() && s.currentKind() != kind {
		s.stopSessionLocked()
	}

	// Mint one playback URL per item. A mint failure drops
	// that item (except the requested file, which fails Play).
	// The returned items/idx are the kept ones: dropping an
	// item shifts the start index, so the caller must use
	// these, not the buildPlaylist result.
	items, urls, tokens, idx, err := s.mintPlaylist(ctx, mountID, items, idx)
	if err != nil {
		return err
	}

	// The old session's tokens die now (reuse path): the new
	// loadfile replaces the old file within milliseconds. On
	// the spawn path the dead-session cleanup above already
	// revoked them, so this is a no-op there.
	s.revokeTokens()

	s.mu.Lock()
	s.gen++
	s.pendingResume = positionSec
	s.recoveryTried = false
	s.curSize, s.curMtime, s.curDirRef = size, mtime, dirRef
	s.itemTokens, s.itemURLs = tokens, urls
	s.origItems, s.origURLs, s.origTokens = append([]PlaylistItem(nil), items...), append([]string(nil), urls...), append([]string(nil), tokens...)
	s.st.Playlist = append([]PlaylistItem(nil), items...)
	s.st.PlaylistPos = idx
	s.st.MountID, s.st.Ref, s.st.Name = mountID, ref, name
	s.st.Kind = kind
	s.st.Metadata = nil
	s.refreshAccentLocked()
	s.st.Position, s.st.Duration, s.st.Buffered = 0, 0, 0
	s.st.Playing = true
	s.st.Error = ""
	s.st.Loop = "off"
	s.st.ABLoop = nil
	s.abA, s.abB = nil, nil
	s.st.Timer, s.st.TimerLeft, s.timerLastSeen = "off", 0, ""
	s.st.Chapters = nil
	s.st.Subtitles, s.st.Audios = nil, nil
	s.st.SubtitleID, s.st.SecondarySubtitleID, s.st.AudioID = "", "", ""
	s.progressLastWrite = time.Now()
	s.mu.Unlock()

	if s.sessionAlive() {
		// Reuse the running mpv: replace the current file,
		// then append the rest of the queue.
		ipc, err := s.requireIPC()
		if err != nil {
			return err
		}
		if _, err := ipc.Command([]any{"loadfile", urls[idx], "replace"}); err != nil {
			return fmt.Errorf("播放失败：%v", err)
		}
		s.appendRest(ipc, urls, idx)
		return nil
	}
	// Spawn a fresh mpv on the requested item (design §3.2).
	// The URL argument starts playback immediately; the
	// remaining items are appended after IPC connects.
	resumeForScript := 0.0
	if positionSec > 0 {
		resumeForScript = positionSec
	}
	if err := s.spawn(ctx, urls[idx], name, resumeForScript, kind); err != nil {
		// The socket-timeout path already revoked them via
		// cleanup; this covers the early failures (no mpv,
		// bad flags) so a failed spawn never leaks tokens.
		s.revokeTokens()
		s.mu.Lock()
		s.st.Playing = false
		s.st.Error = err.Error()
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	s.active = true
	s.progressLastWrite = time.Now()
	s.mu.Unlock()

	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	s.appendRest(ipc, urls, idx)
	// The file may already be loaded (mpv starts fast): if the
	// resume seek has not been consumed by file-loaded yet,
	// apply it now; a failure leaves it for file-loaded.
	if positionSec > 0 {
		if _, err := ipc.Command([]any{"seek", positionSec, "absolute"}); err == nil {
			s.mu.Lock()
			s.pendingResume = -1
			s.mu.Unlock()
		}
	}
	s.refreshState(ipc)
	// mpv may have fired file-loaded before IPC connected
	// (the URL argument loads immediately at startup): the
	// event is then lost to the active-guard in
	// handleFileLoaded, so reconcile here — if a file is
	// already playing, run the file-loaded handling now
	// (subtitle load, resume seek, Stat). It is idempotent
	// per (gen, ref): a later real file-loaded for the same
	// file skips the subtitle load instead of sub-add'ing
	// twice.
	if v, err := ipc.GetProperty("playback-active"); err == nil {
		if active, ok := v.(bool); ok && active {
			s.handleFileLoaded()
		}
	}
	s.startTicker()
	return nil
}

// buildPlaylist lists dirRef and returns the queue plus the
// index of ref: video files for video, audio files for audio
// (music player M1, design §5). Falls back to a single-item
// queue.
// dirRef "" is the mount root (Browse("") lists it, the same
// ref the file browser uses for the root) — not "unknown":
// every real play path knows its directory, and the root is
// the most common playlist (a whole season in one folder).
func (s *Service) buildPlaylist(ctx context.Context, mountID, ref, dirRef, name string, audio bool) ([]PlaylistItem, int) {
	only := []PlaylistItem{{Name: name, Ref: ref}}
	if s.deps.Browse == nil {
		return only, 0
	}
	entries, err := s.deps.Browse(ctx, mountID, dirRef)
	if err != nil {
		s.logf("player: 播放列表目录读取失败 %s: %v", dirRef, err)
		return only, 0
	}
	var items []PlaylistItem
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		if audio {
			if !isAudioFile(e.Name) {
				continue
			}
		} else if !isVideoFile(e.Name) {
			continue
		}
		items = append(items, PlaylistItem{Name: e.Name, Ref: e.Ref})
	}
	for i, it := range items {
		if it.Ref == ref {
			return items, i
		}
	}
	// The file is not in its own directory listing (stale
	// cache, renamed): play it alone.
	return only, 0
}

// mintPlaylist mints a playback URL per item. The requested
// item's failure fails Play; other items are skipped. It
// returns the kept items plus the start index inside them.
func (s *Service) mintPlaylist(ctx context.Context, mountID string, items []PlaylistItem, idx int) ([]PlaylistItem, []string, []string, int, error) {
	kept := make([]PlaylistItem, 0, len(items))
	var urls, tokens []string
	newIdx := 0
	for i, it := range items {
		url, tok, err := s.deps.PlaybackURL(ctx, mountID, it.Ref)
		if err != nil {
			if i == idx {
				return nil, nil, nil, 0, fmt.Errorf("播放失败：取播放链接失败：%v", err)
			}
			s.logf("player: 跳过无法取链接的 %s: %v", it.Name, err)
			continue
		}
		if i == idx {
			newIdx = len(kept)
		}
		kept = append(kept, it)
		urls = append(urls, url)
		tokens = append(tokens, tok)
	}
	return kept, urls, tokens, newIdx, nil
}

// appendRest appends every playlist URL except the start index
// to mpv (append-play keeps the current item playing).
func (s *Service) appendRest(ipc *ipcClient, urls []string, idx int) {
	for i, u := range urls {
		if i == idx {
			continue
		}
		if _, err := ipc.Command([]any{"loadfile", u, "append-play"}); err != nil {
			s.logf("player: 追加 %s 到播放列表失败：%v", u, err)
		}
	}
}

// revokeTokens revokes the current session's playback tokens
// (best effort, never errors).
func (s *Service) revokeTokens() {
	if s.deps.RevokeToken == nil {
		return
	}
	s.mu.Lock()
	tokens := s.itemTokens
	s.mu.Unlock()
	for _, tok := range tokens {
		if tok != "" {
			s.deps.RevokeToken(tok)
		}
	}
}

// currentSessionID reads the session id under lock.
func (s *Service) currentSessionID() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// --- spawn / monitor ---

// spawn starts mpv on one URL, connects IPC and subscribes to
// properties. runMu is held by the caller; the process monitor
// is started here. kind is "video" or "audio": audio skips the
// OSC script entirely (no window to draw on) and gets the
// audio spawn flags instead.
func (s *Service) spawn(ctx context.Context, mediaURL, title string, resumeSec float64, kind string) (err error) {
	mpvPath, err := s.mpvBin()
	if err != nil {
		return err
	}
	audio := kind == "audio"
	useBuiltinOSC := false
	if !audio && s.deps.UseBuiltinOSC != nil {
		useBuiltinOSC = s.deps.UseBuiltinOSC()
	}
	oscPath := ""
	if !audio && !useBuiltinOSC {
		oscPath, err = writeOSCFile()
		if err != nil {
			return err
		}
		// A failed spawn must not leave the OSC temp file
		// behind: every error return below removes it (the
		// success path hands it to cleanupSession instead).
		defer func() {
			if err != nil {
				_ = os.Remove(oscPath)
			}
		}()
	}
	sockPath := filepath.Join(os.TempDir(), fmt.Sprintf("zydrive-mpv-%d.sock", os.Getpid()))
	_ = os.Remove(sockPath)
	args, err := spawnArgs(sockPath, oscPath, title, resumeSec, useBuiltinOSC, audio, s.replayGainSetting(), s.opts.ExtraArgs, mediaURL)
	if err != nil {
		return err
	}
	logFile, err := os.Create("/tmp/zydrive-mpv.log")
	if err != nil {
		return fmt.Errorf("写 mpv 日志文件失败：%v", err)
	}
	cmd := exec.Command(mpvPath, args...)
	cmd.Stderr = logFile
	cmd.Stdout = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("启动 mpv 失败：%v", err)
	}

	s.mu.Lock()
	s.sessionID++
	id := s.sessionID
	s.cleaned = false
	s.stopping = false
	s.cmd = cmd
	s.logFile = logFile
	s.sockPath = sockPath
	s.oscPath = oscPath
	s.waitCh = make(chan struct{})
	s.mu.Unlock()

	go s.monitor(id)

	// Wait for mpv to create the socket (up to 5s), then dial.
	deadline := time.Now().Add(5 * time.Second)
	var ipc *ipcClient
	for time.Now().Before(deadline) {
		select {
		case <-s.waitCh:
			return fmt.Errorf("mpv 启动后立即退出（见 /tmp/zydrive-mpv.log）")
		default:
		}
		if _, err := os.Stat(sockPath); err == nil {
			// Best effort: the socket is mpv's; tighten it.
			_ = os.Chmod(sockPath, 0o600)
			c, err := dialIPC(sockPath, s.onEvent)
			if err == nil {
				ipc = c
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ipc == nil {
		s.stopSessionLocked()
		return fmt.Errorf("mpv 启动了但连不上它的控制接口（见 /tmp/zydrive-mpv.log）")
	}
	s.mu.Lock()
	s.ipc = ipc
	s.mu.Unlock()
	for _, p := range observeProps {
		if err := ipc.Observe(p.id, p.name); err != nil {
			s.logf("player: 订阅 %s 失败：%v", p.name, err)
		}
	}
	return nil
}

// monitor waits for mpv to exit and cleans the session up.
// The wait error is kept: it tells onProcessExit whether mpv
// closed normally (user closed the window, exit 0) or crashed.
func (s *Service) monitor(id uint64) {
	s.mu.Lock()
	cmd := s.cmd
	waitCh := s.waitCh
	s.mu.Unlock()
	var waitErr error
	if cmd != nil {
		waitErr = cmd.Wait()
	}
	if waitCh != nil {
		// Close once: only this monitor owns waitCh.
		select {
		case <-waitCh:
		default:
			close(waitCh)
		}
	}
	s.onProcessExit(id, waitErr)
}

// onProcessExit runs when mpv exits on its own (user closed the
// window, or it crashed): save progress, revoke tokens, clear
// state — and record why, so the frontend can say more than
// "the player exited". A user-closed window is normal, so the
// reason is plain wording, never an error; a crash names the
// exit code and the mpv log. When Stop/Shutdown asked for the
// exit (stopping), no reason is recorded at all.
func (s *Service) onProcessExit(id uint64, waitErr error) {
	s.saveProgress()
	reason := ""
	s.mu.Lock()
	stopping := s.stopping
	kind := s.st.Kind
	s.mu.Unlock()
	if !stopping {
		reason = exitReasonFor(kind, waitErr)
		if waitErr != nil {
			s.logf("player: mpv 意外退出：%v", waitErr)
		}
	}
	s.cleanupSession(id, reason)
}

// exitReasonFor is the human exit reason for a session that
// ended on its own (never called for a Stop/Shutdown exit).
// Video names the window ("播放器窗口已关闭"); audio has no
// window, so its normal exit is "音乐已停止" (design §3.4).
// A crash names the exit code in both kinds.
func exitReasonFor(kind string, waitErr error) string {
	switch waitErr {
	case nil:
		if kind == "audio" {
			return "音乐已停止"
		}
		return "播放器窗口已关闭"
	default:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0 {
			if kind == "audio" {
				return fmt.Sprintf("mpv 意外退出（退出码 %d）", exitErr.ExitCode())
			}
			return fmt.Sprintf("mpv 意外退出（退出码 %d），详见 /tmp/zydrive-mpv.log", exitErr.ExitCode())
		}
		if kind == "audio" {
			return "mpv 意外退出（被信号终止）"
		}
		return "mpv 意外退出（被信号终止），详见 /tmp/zydrive-mpv.log"
	}
}

// cleanupSession clears one session's state, tokens and temp
// files. Exactly once per session id (a late monitor callback
// for an old id is a no-op). reason is the human exit reason
// for the fresh inactive state ("" when Stop asked for the
// exit, or the session never ran).
func (s *Service) cleanupSession(id uint64, reason string) {
	s.mu.Lock()
	if s.sessionID != id || s.cleaned {
		s.mu.Unlock()
		return
	}
	s.cleaned = true
	s.stopping = false
	tokens := s.itemTokens
	s.itemTokens = nil
	s.itemURLs = nil
	s.origItems, s.origURLs, s.origTokens = nil, nil, nil
	if s.ipc != nil {
		_ = s.ipc.Close()
		s.ipc = nil
	}
	s.cmd = nil
	sock, osc := s.sockPath, s.oscPath
	s.sockPath, s.oscPath = "", ""
	logFile := s.logFile
	s.logFile = nil
	if s.tickerStop != nil {
		close(s.tickerStop)
		s.tickerStop = nil
	}
	installed, _ := s.mpvInstalled, s.mpvVersion
	s.active = false
	s.st = PlayerState{MpvInstalled: installed, ExitReason: reason}
	s.st.Speed = 1
	s.st.Volume = 100
	s.st.Loop = "off"
	s.st.Timer = "off"
	s.curSize, s.curMtime, s.curDirRef = 0, time.Time{}, ""
	s.pendingResume = -1
	s.recoveryTried = false
	s.lastPos = 0
	s.lastPosRef = ""
	s.pauseOnNext = false
	s.abA, s.abB = nil, nil
	s.timerLastSeen = ""
	viz := s.viz
	s.mu.Unlock()

	// No session, no picture: the sidecar pair dies with the
	// session (its own lock; never under s.mu).
	if viz != nil {
		viz.Stop()
	}

	if s.deps.RevokeToken != nil {
		for _, tok := range tokens {
			if tok != "" {
				s.deps.RevokeToken(tok)
			}
		}
	}
	if sock != "" {
		_ = os.Remove(sock)
	}
	if osc != "" {
		_ = os.Remove(osc)
	}
	if logFile != nil {
		_ = logFile.Close()
	}
}

// --- stop / shutdown ---

// Stop ends the session: save progress, quit mpv, revoke
// tokens, clear state. An error when nothing is playing is
// honest, not fatal — Shutdown (app exit) never errors.
func (s *Service) Stop() error {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if !s.sessionAlive() {
		return fmt.Errorf("播放器未运行，没有可停止的播放")
	}
	s.stopSessionLocked()
	return nil
}

// stopSessionLocked quits mpv and waits for it (runMu held).
// stopping is set first so the monitor knows this exit was
// asked for and records no exit reason.
func (s *Service) stopSessionLocked() {
	s.saveProgress()
	s.mu.Lock()
	s.stopping = true
	ipc := s.ipc
	cmd := s.cmd
	waitCh := s.waitCh
	id := s.sessionID
	s.mu.Unlock()
	if ipc != nil {
		done := make(chan struct{})
		go func() {
			_, _ = ipc.Command([]any{"quit"})
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	if cmd != nil && cmd.Process != nil && waitCh != nil {
		select {
		case <-waitCh:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			select {
			case <-waitCh:
			case <-time.After(3 * time.Second):
			}
		}
	}
	s.cleanupSession(id, "")
}

// Shutdown kills mpv if it is still running and clears the
// session. Called when ZyDrive quits: no orphan mpv may keep
// playing after the app is gone. Never errors, never panics.
func (s *Service) Shutdown() {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.mu.Lock()
	hasProc := s.cmd != nil
	s.mu.Unlock()
	if !s.isActive() && !hasProc {
		return
	}
	s.stopSessionLocked()
}

// --- transport controls ---

// Pause pauses playback (and saves progress).
func (s *Service) Pause() error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("pause", true); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Playing = false
	s.mu.Unlock()
	s.saveProgress()
	// The picture freezes with the music (SIGSTOP, no
	// restart — visualizer.go).
	if viz := s.vizOrNil(); viz != nil {
		viz.Pause()
	}
	return nil
}

// Resume resumes playback.
func (s *Service) Resume() error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("pause", false); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Playing = true
	s.mu.Unlock()
	// Thaw the sidecars (SIGCONT).
	if viz := s.vizOrNil(); viz != nil {
		viz.Resume()
	}
	return nil
}

// Seek seeks to an absolute position in seconds (and saves progress).
func (s *Service) Seek(sec float64) error {
	if sec < 0 {
		sec = 0
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"seek", sec, "absolute"}); err != nil {
		return fmt.Errorf("跳转失败：%v", err)
	}
	s.mu.Lock()
	s.st.Position = sec
	s.mu.Unlock()
	s.saveProgress()
	// The picture restarts at the new position (spike §5.3:
	// seek restarts the sidecar; the music is unaffected).
	s.restartVisualizer()
	return nil
}

// SeekRelative seeks by a relative offset in seconds.
func (s *Service) SeekRelative(sec float64) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"seek", sec, "relative"}); err != nil {
		return fmt.Errorf("跳转失败：%v", err)
	}
	s.saveProgress()
	return nil
}

// FrameStep steps one frame forward (paused state).
func (s *Service) FrameStep() error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"frame-step"}); err != nil {
		return fmt.Errorf("逐帧失败：%v", err)
	}
	return nil
}

// SkipIntro jumps 85 seconds forward (design §9: fixed value v1).
func (s *Service) SkipIntro() error { return s.SeekRelative(85) }

// SetSpeed sets the playback rate.
func (s *Service) SetSpeed(f float64) error {
	if f <= 0 || f > 8 {
		return fmt.Errorf("倍速要在 0–8 之间")
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("speed", f); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Speed = f
	s.mu.Unlock()
	return nil
}

// SetVolume sets the volume, 0..130 (clamped, never errors on range).
func (s *Service) SetVolume(v float64) error {
	if v < 0 {
		v = 0
	}
	if v > 130 {
		v = 130
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("volume", v); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Volume = v
	s.mu.Unlock()
	return nil
}

// SetMuted mutes or unmutes.
func (s *Service) SetMuted(b bool) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("mute", b); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Muted = b
	s.mu.Unlock()
	return nil
}

// SetFullscreen toggles fullscreen.
func (s *Service) SetFullscreen(b bool) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("fullscreen", b); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Fullscreen = b
	s.mu.Unlock()
	return nil
}

// SetOnTop toggles always-on-top.
func (s *Service) SetOnTop(b bool) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("ontop", b); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.OnTop = b
	s.mu.Unlock()
	return nil
}

// --- subtitles / audio ---

// SelectSubtitle selects a subtitle track by id; "" or "no"
// turns subtitles off.
func (s *Service) SelectSubtitle(id string) error {
	return s.selectTrack("sid", id)
}

// SelectSecondarySubtitle selects the second subtitle track.
func (s *Service) SelectSecondarySubtitle(id string) error {
	return s.selectTrack("secondary-sid", id)
}

// SelectAudio selects an audio track by id.
func (s *Service) SelectAudio(id string) error {
	return s.selectTrack("aid", id)
}

func (s *Service) selectTrack(prop, id string) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" || id == "no" {
		return ipc.SetProperty(prop, "no")
	}
	n, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("无效的轨道编号 %q", id)
	}
	return ipc.SetProperty(prop, n)
}

// SetSubtitleDelay sets the subtitle delay in seconds.
func (s *Service) SetSubtitleDelay(sec float64) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("sub-delay", sec); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.SubtitleDelay = sec
	s.mu.Unlock()
	return nil
}

// SetAudioDelay sets the audio delay in seconds.
func (s *Service) SetAudioDelay(sec float64) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("audio-delay", sec); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.AudioDelay = sec
	s.mu.Unlock()
	return nil
}

// SubSeek jumps to the previous (dir<0) or next (dir>0)
// subtitle line.
func (s *Service) SubSeek(dir int) error {
	if dir == 0 {
		return fmt.Errorf("字幕跳转方向不能是 0")
	}
	if dir > 0 {
		dir = 1
	} else {
		dir = -1
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"sub-seek", dir}); err != nil {
		return fmt.Errorf("字幕跳转失败：%v", err)
	}
	return nil
}

// SetSubtitleSize sets the subtitle font size (mpv sub-font-size).
func (s *Service) SetSubtitleSize(pct int) error {
	if pct < 10 {
		pct = 10
	}
	if pct > 200 {
		pct = 200
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("sub-font-size", pct); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.SubtitleSize = pct
	s.mu.Unlock()
	return nil
}

// SetSubtitlePos sets the subtitle vertical position, 0..100.
func (s *Service) SetSubtitlePos(pct int) error {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("sub-pos", pct); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.SubtitlePos = pct
	s.mu.Unlock()
	return nil
}

// SetAudioDevice switches the audio output device by mpv device name.
func (s *Service) SetAudioDevice(id string) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("audio-device", id); err != nil {
		return fmt.Errorf("切换音频输出设备失败：%v", err)
	}
	s.mu.Lock()
	s.st.AudioDeviceID = id
	s.mu.Unlock()
	s.refreshTracks()
	return nil
}

// SetPitchCorrection toggles pitch correction at non-1x speed.
func (s *Service) SetPitchCorrection(on bool) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("audio-pitch-correction", on); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.PitchCorrection = on
	s.mu.Unlock()
	return nil
}

// --- playlist ---

// Next plays the next item.
func (s *Service) Next() error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.gen++
	s.mu.Unlock()
	if _, err := ipc.Command([]any{"playlist-next"}); err != nil {
		return fmt.Errorf("下一曲失败：%v", err)
	}
	return nil
}

// Prev plays the previous item.
func (s *Service) Prev() error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.gen++
	s.mu.Unlock()
	if _, err := ipc.Command([]any{"playlist-prev"}); err != nil {
		return fmt.Errorf("上一曲失败：%v", err)
	}
	return nil
}

// PlayIndex jumps to playlist index n.
func (s *Service) PlayIndex(n int) error {
	s.mu.Lock()
	if n < 0 || n >= len(s.st.Playlist) {
		s.mu.Unlock()
		return fmt.Errorf("播放列表没有第 %d 项", n)
	}
	s.gen++
	s.mu.Unlock()
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"playlist-play-index", n}); err != nil {
		return fmt.Errorf("跳播失败：%v", err)
	}
	return nil
}

// Shuffle shuffles the queue (on=true) or restores the original
// order (on=false). mpv has no unshuffle: restoring rebuilds
// the playlist from the order Play captured, then jumps back
// to the item that was playing, at its position.
func (s *Service) Shuffle(on bool) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if on {
		if _, err := ipc.Command([]any{"playlist-shuffle"}); err != nil {
			return fmt.Errorf("随机播放失败：%v", err)
		}
		s.mu.Lock()
		s.st.Shuffle = true
		s.mu.Unlock()
		s.refreshPlaylistMirror()
		return nil
	}
	// Restore original order.
	s.mu.Lock()
	origItems := append([]PlaylistItem(nil), s.origItems...)
	origURLs := append([]string(nil), s.origURLs...)
	origTokens := append([]string(nil), s.origTokens...)
	curRef := s.st.Ref
	pos := s.st.Position
	s.mu.Unlock()
	if len(origItems) == 0 {
		return fmt.Errorf("没有可恢复的原始播放顺序")
	}
	curIdx := 0
	for i, it := range origItems {
		if it.Ref == curRef {
			curIdx = i
			break
		}
	}
	s.mu.Lock()
	s.gen++
	s.st.Shuffle = false
	s.mu.Unlock()
	if _, err := ipc.Command([]any{"playlist-clear"}); err != nil {
		return fmt.Errorf("恢复播放顺序失败：%v", err)
	}
	if _, err := ipc.Command([]any{"loadfile", origURLs[0], "replace"}); err != nil {
		return fmt.Errorf("恢复播放顺序失败：%v", err)
	}
	for _, u := range origURLs[1:] {
		_, _ = ipc.Command([]any{"loadfile", u, "append-play"})
	}
	s.mu.Lock()
	s.st.Playlist = append([]PlaylistItem(nil), origItems...)
	s.itemURLs = append([]string(nil), origURLs...)
	s.itemTokens = append([]string(nil), origTokens...)
	s.st.PlaylistPos = curIdx
	if curIdx < len(origItems) {
		s.st.Ref = origItems[curIdx].Ref
		s.st.Name = origItems[curIdx].Name
	}
	s.pendingResume = pos
	s.mu.Unlock()
	if _, err := ipc.Command([]any{"playlist-play-index", curIdx}); err != nil {
		return fmt.Errorf("恢复播放顺序失败：%v", err)
	}
	return nil
}

// RemoveFromPlaylist removes item n from the queue. The
// currently playing item can be removed (mpv advances), but
// not when it is the only item left.
func (s *Service) RemoveFromPlaylist(n int) error {
	s.mu.Lock()
	if n < 0 || n >= len(s.st.Playlist) {
		s.mu.Unlock()
		return fmt.Errorf("播放列表没有第 %d 项", n)
	}
	if len(s.st.Playlist) == 1 {
		s.mu.Unlock()
		return fmt.Errorf("不能移除正在播放的唯一曲目")
	}
	cur := s.st.PlaylistPos
	s.mu.Unlock()
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"playlist-remove", n}); err != nil {
		return fmt.Errorf("移除失败：%v", err)
	}
	s.mu.Lock()
	s.st.Playlist = append(s.st.Playlist[:n], s.st.Playlist[n+1:]...)
	s.itemURLs = append(s.itemURLs[:n], s.itemURLs[n+1:]...)
	s.itemTokens = append(s.itemTokens[:n], s.itemTokens[n+1:]...)
	if n < cur {
		s.st.PlaylistPos--
	} else if n == cur && s.st.PlaylistPos >= len(s.st.Playlist) {
		s.st.PlaylistPos = len(s.st.Playlist) - 1
	}
	if s.st.PlaylistPos >= 0 && s.st.PlaylistPos < len(s.st.Playlist) {
		s.st.Ref = s.st.Playlist[s.st.PlaylistPos].Ref
		s.st.Name = s.st.Playlist[s.st.PlaylistPos].Name
	}
	s.mu.Unlock()
	return nil
}

// ClearPlaylist removes every item except the one playing.
func (s *Service) ClearPlaylist() error {
	s.mu.Lock()
	n := len(s.st.Playlist)
	cur := s.st.PlaylistPos
	s.mu.Unlock()
	if n <= 1 {
		return fmt.Errorf("播放列表里没有可清空的其他曲目")
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	for i := n - 1; i >= 0; i-- {
		if i == cur {
			continue
		}
		if _, err := ipc.Command([]any{"playlist-remove", i}); err != nil {
			return fmt.Errorf("清空失败：%v", err)
		}
	}
	s.mu.Lock()
	if cur >= 0 && cur < len(s.st.Playlist) {
		keep := s.st.Playlist[cur]
		keepURL := s.itemURLs[cur]
		keepTok := s.itemTokens[cur]
		s.st.Playlist = []PlaylistItem{keep}
		s.itemURLs = []string{keepURL}
		s.itemTokens = []string{keepTok}
		s.st.PlaylistPos = 0
	}
	s.mu.Unlock()
	return nil
}

// refreshAccentLocked recomputes the theme colour from the
// current album (or file name when there is no album). The
// caller holds s.mu. Audio only: a video session has no theme
// colour, so its accent stays empty even though the same
// helper runs on every file change.
func (s *Service) refreshAccentLocked() {
	if s.st.Kind != "audio" {
		s.st.Accent = ""
		return
	}
	key := s.st.Name
	if s.st.Metadata != nil && s.st.Metadata.Album != "" {
		key = s.st.Metadata.Album
	}
	if key == "" {
		s.st.Accent = ""
		return
	}
	s.st.Accent = accentFor(key)
}

// MoveInPlaylist moves playlist item from to index to (music
// player M1, design §5: the 待播 drag-to-reorder). It sends
// mpv's playlist-move — verified 2026-12-03 against real mpv
// 0.37 over IPC, with playlist-pos and the playlist property
// read back after each move:
//   - move 1→0 in [ep01, ep02] yields [ep02, ep01], and
//     playlist-pos follows the playing file;
//   - move 0→2 in [s1, s2, s3] yields [s2, s1, s3] (the item
//     lands at to-1 when from < to: mpv removes first, then
//     inserts — so a naive remove+insert-at-to in Go would
//     disagree with mpv);
//   - an out-of-range index fails with "error running command".
//
// (mpv's command-list takes an argument in 0.37 and reports
// "invalid parameter" bare, so the move itself, not the
// command list, is the verification.)
// The Go mirror is therefore NOT computed from from/to: after
// the command, refreshPlaylistMirror re-reads mpv's playlist
// property as the authority on order, and the parallel URL /
// token slices are reordered to match it (via the pre-move
// snapshot, matched by ref) — the frontend never keeps its
// own order.
func (s *Service) MoveInPlaylist(from, to int) error {
	s.mu.Lock()
	n := len(s.st.Playlist)
	if from < 0 || from >= n || to < 0 || to >= n {
		s.mu.Unlock()
		return fmt.Errorf("播放列表没有第 %d 项", from)
	}
	if from == to {
		s.mu.Unlock()
		return nil
	}
	// Snapshot the pre-move parallel slices: after the
	// refresh below, st.Playlist is in mpv's order and the
	// only way to pair a URL/token with its item is the ref.
	oldItems := append([]PlaylistItem(nil), s.st.Playlist...)
	oldURLs := append([]string(nil), s.itemURLs...)
	oldToks := append([]string(nil), s.itemTokens...)
	s.mu.Unlock()
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if _, err := ipc.Command([]any{"playlist-move", from, to}); err != nil {
		return fmt.Errorf("移动失败：%v", err)
	}
	s.refreshPlaylistMirror()
	s.mu.Lock()
	defer s.mu.Unlock()
	byRef := map[string][2]string{}
	for i, it := range oldItems {
		if i < len(oldURLs) && i < len(oldToks) {
			byRef[it.Ref] = [2]string{oldURLs[i], oldToks[i]}
		}
	}
	urls := make([]string, 0, len(s.st.Playlist))
	toks := make([]string, 0, len(s.st.Playlist))
	for _, it := range s.st.Playlist {
		pair, ok := byRef[it.Ref]
		if !ok {
			// mpv's playlist disagrees with Go's snapshot
			// (should not happen after a move): keep the
			// old slices untouched rather than pairing
			// URLs to the wrong items.
			return nil
		}
		urls = append(urls, pair[0])
		toks = append(toks, pair[1])
	}
	s.itemURLs, s.itemTokens = urls, toks
	return nil
}

// SetLoop sets the loop mode: "off", "all" or "one". mpv owns
// the looping (loop-playlist / loop-file); Go mirrors the mode
// in PlayerState and drives the end-of-list behaviour in the end-file
// handler only when looping is off.
func (s *Service) SetLoop(mode string) error {
	var lp, lf string
	switch mode {
	case "off":
		lp, lf = "no", "no"
	case "all":
		lp, lf = "inf", "no"
	case "one":
		lp, lf = "no", "inf"
	default:
		return fmt.Errorf("未知的循环模式 %q（应为 off/all/one）", mode)
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	if err := ipc.SetProperty("loop-playlist", lp); err != nil {
		return err
	}
	if err := ipc.SetProperty("loop-file", lf); err != nil {
		return err
	}
	s.mu.Lock()
	s.st.Loop = mode
	s.mu.Unlock()
	return nil
}

// SetABLoop cycles the A-B loop: none → set A → set B → clear.
// The points are the current position each time.
func (s *Service) SetABLoop() error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	s.mu.Lock()
	pos := s.st.Position
	a, b := s.abA, s.abB
	s.mu.Unlock()
	switch {
	case a == nil:
		if err := ipc.SetProperty("ab-loop-a", pos); err != nil {
			return fmt.Errorf("设置 A 点失败：%v", err)
		}
		v := pos
		s.mu.Lock()
		s.abA = &v
		s.mu.Unlock()
	case b == nil:
		if pos <= *a {
			return fmt.Errorf("结束点要在开始点之后（当前 %.1f 秒，A 点 %.1f 秒）", pos, *a)
		}
		if err := ipc.SetProperty("ab-loop-b", pos); err != nil {
			return fmt.Errorf("设置 B 点失败：%v", err)
		}
		v := pos
		s.mu.Lock()
		s.abB = &v
		s.st.ABLoop = &ABLoop{A: *a, B: v}
		s.mu.Unlock()
	default:
		if err := ipc.SetProperty("ab-loop-a", "no"); err != nil {
			return fmt.Errorf("清除 A-B 循环失败：%v", err)
		}
		if err := ipc.SetProperty("ab-loop-b", "no"); err != nil {
			return fmt.Errorf("清除 A-B 循环失败：%v", err)
		}
		s.mu.Lock()
		s.abA, s.abB = nil, nil
		s.st.ABLoop = nil
		s.mu.Unlock()
	}
	return nil
}

// --- picture / timer / video ---

// SetVideoEQ sets brightness/contrast/saturation/hue, -100..100.
func (s *Service) SetVideoEQ(b, c, sat, hue int) error {
	for name, v := range map[string]int{"亮度": b, "对比度": c, "饱和度": sat, "色调": hue} {
		if v < -100 || v > 100 {
			return fmt.Errorf("%s要在 -100–100 之间", name)
		}
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	for prop, v := range map[string]int{"brightness": b, "contrast": c, "saturation": sat, "hue": hue} {
		if err := ipc.SetProperty(prop, v); err != nil {
			return fmt.Errorf("画面设置失败：%v", err)
		}
	}
	return nil
}

// SetRotate rotates the video: 0, 90, 180 or 270 degrees.
func (s *Service) SetRotate(deg int) error {
	switch deg {
	case 0, 90, 180, 270:
	default:
		return fmt.Errorf("旋转角度只能是 0、90、180 或 270")
	}
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	return ipc.SetProperty("video-rotate", deg)
}

// SetAspect overrides the aspect ratio ("16:9", "4:3", ...).
// "" or "auto" clears the override.
func (s *Service) SetAspect(aspect string) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	aspect = strings.TrimSpace(aspect)
	if aspect == "" || aspect == "auto" {
		return ipc.SetProperty("video-aspect-override", -1)
	}
	return ipc.SetProperty("video-aspect-override", aspect)
}

// Screenshot takes a screenshot into ~/Pictures/ZyDrive and
// returns its path.
func (s *Service) Screenshot() (string, error) {
	ipc, err := s.requireIPC()
	if err != nil {
		return "", err
	}
	dir, err := screenshotDir()
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("zydrive-%s.png", time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	// screenshot-to-file writes exactly this path. If mpv
	// rejects it (old build, headless VO), fall back to the
	// plain screenshot command and take the newest file in
	// the directory.
	if _, err := ipc.Command([]any{"screenshot-to-file", path, "video"}); err == nil {
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	if _, err := ipc.Command([]any{"screenshot"}); err != nil {
		return "", fmt.Errorf("截图失败：%v", err)
	}
	// Newest screenshot in the directory (mpv names its own
	// files mpv-shotNNNN.jpg there).
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("截图失败：找不到截图文件：%v", err)
	}
	var newest string
	var newestTime time.Time
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if fi.ModTime().After(newestTime) {
			newestTime = fi.ModTime()
			newest = filepath.Join(dir, e.Name())
		}
	}
	if newest == "" {
		return "", fmt.Errorf("截图失败：截图目录里没有文件")
	}
	return newest, nil
}

// SetTimer sets the stop timer: mode "off", "episode" (stop
// after this episode) or "seconds" (pause after N seconds).
// The countdown itself runs in the ticker (see tickTimer): the
// OSC script only displays it, via user-data/zydrive/timer.
func (s *Service) SetTimer(mode string, seconds int) error {
	ipc, err := s.requireIPC()
	if err != nil {
		return err
	}
	var val string
	switch mode {
	case "off":
		val = "off"
	case "episode":
		val = "episode"
	case "seconds":
		if seconds <= 0 {
			return fmt.Errorf("定时秒数要大于 0")
		}
		val = strconv.Itoa(seconds)
	default:
		return fmt.Errorf("未知的定时模式 %q（应为 off/episode/seconds）", mode)
	}
	if err := ipc.SetProperty("user-data/zydrive/timer", val); err != nil {
		return fmt.Errorf("设置定时失败：%v", err)
	}
	s.mu.Lock()
	s.timerLastSeen = val
	if mode == "seconds" {
		s.st.Timer = "seconds"
		s.st.TimerLeft = seconds
	} else {
		s.st.Timer = mode
		s.st.TimerLeft = 0
	}
	s.mu.Unlock()
	if mode == "off" {
		_ = ipc.SetProperty("user-data/zydrive/timer-left", 0)
	}
	return nil
}

// VideoInfo reports the current file's video information.
func (s *Service) VideoInfo() (*VideoInfo, error) {
	ipc, err := s.requireIPC()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	name, size, dur := s.st.Name, s.curSize, s.st.Duration
	s.mu.Unlock()
	get := func(prop string) any {
		v, err := ipc.GetProperty(prop)
		if err != nil {
			return nil
		}
		return v
	}
	getStr := func(prop string) string {
		if v := get(prop); v != nil {
			if str, ok := v.(string); ok {
				return str
			}
		}
		return ""
	}
	getFloat := func(prop string) float64 {
		if v := get(prop); v != nil {
			if f, ok := asFloat(v); ok {
				return f
			}
		}
		return 0
	}
	res := ""
	if w, h := getFloat("width"), getFloat("height"); w > 0 && h > 0 {
		res = fmt.Sprintf("%dx%d", int(w), int(h))
	}
	fps := getFloat("container-fps")
	if fps == 0 {
		fps = getFloat("estimated-vf-fps")
	}
	bitrate := ""
	if v := get("video-bitrate"); v != nil {
		if f, ok := asFloat(v); ok && f > 0 {
			bitrate = fmt.Sprintf("%.0f kbps", f/1000)
		}
	}
	if d := getFloat("duration"); d > 0 {
		dur = d
	}
	return &VideoInfo{
		Name: name, Resolution: res,
		VideoCodec: getStr("video-codec"), FPS: fps,
		VideoBitrate: bitrate, AudioCodec: getStr("audio-codec"),
		Container: getStr("file-format"), Size: size, Duration: dur,
	}, nil
}

// BringToFront brings the mpv window to the front. macOS only:
// osascript activates the mpv process by PID. Other platforms
// report honestly instead of pretending.
func (s *Service) BringToFront() error {
	s.mu.Lock()
	cmd := s.cmd
	active := s.active
	s.mu.Unlock()
	if !active || cmd == nil || cmd.Process == nil {
		return fmt.Errorf("播放器未运行，没有可带到前台的窗口")
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("当前平台不支持把播放器窗口带到前台")
	}
	script := fmt.Sprintf("tell application \"System Events\" to set frontmost of first process whose unix id is %d to true", cmd.Process.Pid)
	if err := exec.Command("osascript", "-e", script).Run(); err != nil {
		return fmt.Errorf("把播放器窗口带到前台失败：%v", err)
	}
	return nil
}

// --- state ---

// PlayerState returns a snapshot of the in-memory state. It never
// talks IPC and never blocks on mpv.
func (s *Service) State() PlayerState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	// Active is derived from the session flag, not stored in
	// st: the two must never disagree.
	st.Active = s.active
	st.MpvInstalled = s.mpvInstalled
	if st.Playlist != nil {
		st.Playlist = append([]PlaylistItem(nil), st.Playlist...)
	}
	if st.Subtitles != nil {
		st.Subtitles = append([]PlayerTrack(nil), st.Subtitles...)
	}
	if st.Audios != nil {
		st.Audios = append([]PlayerTrack(nil), st.Audios...)
	}
	if st.AudioDevices != nil {
		st.AudioDevices = append([]AudioDevice(nil), st.AudioDevices...)
	}
	if st.Chapters != nil {
		st.Chapters = append([]Chapter(nil), st.Chapters...)
	}
	if st.ABLoop != nil {
		cp := *st.ABLoop
		st.ABLoop = &cp
	}
	if st.Metadata != nil {
		cp := *st.Metadata
		st.Metadata = &cp
	}
	return st
}

// --- visualizer (M2) ---

// replayGainSetting reads the configured ReplayGain mode for
// the next audio spawn ("track" | "album" | "off"; "" reads
// as "track" in normalizeReplayGain).
func (s *Service) replayGainSetting() string {
	if s.deps.ReplayGain == nil {
		return "track"
	}
	return s.deps.ReplayGain()
}

// visualizer returns the lazy sidecar pair (created on first
// use; creating it spawns nothing).
func (s *Service) visualizer() *Visualizer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viz == nil {
		s.viz = newVisualizer(s.deps.MpvPath, s.logf)
	}
	return s.viz
}

// vizOrNil returns the sidecar pair when it was ever created,
// nil otherwise — the pause/seek/track-change hooks must not
// create it (and its ffmpeg probe) on every video pause.
func (s *Service) vizOrNil() *Visualizer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viz
}

// VisualizerStart starts the ffmpeg sidecars on the current
// audio track at the current position. Only an audio session
// has a picture to draw: video sessions and idle players get
// an honest error, never a silent no-op. A running pair
// restarts at the new position.
func (s *Service) VisualizerStart() error {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if !s.sessionAlive() {
		return fmt.Errorf("没有正在播放的音乐")
	}
	s.mu.Lock()
	if s.st.Kind != "audio" {
		s.mu.Unlock()
		return fmt.Errorf("可视化只在音乐播放时可用")
	}
	pos := s.st.PlaylistPos
	var url string
	if pos >= 0 && pos < len(s.itemURLs) {
		url = s.itemURLs[pos]
	}
	cur := s.st.Position
	paused := !s.st.Playing
	s.mu.Unlock()
	if url == "" {
		return fmt.Errorf("可视化启动失败：没有可分析的播放链接")
	}
	return s.visualizer().Start(url, cur, paused)
}

// VisualizerStop kills both sidecars at once. Safe to call
// when nothing is running.
func (s *Service) VisualizerStop() {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if viz := s.vizOrNil(); viz != nil {
		viz.Stop()
	}
}

// VisualizerState returns the latest levels + spectrum for
// the frontend's 100ms poll. It never blocks on ffmpeg and
// never invents data.
func (s *Service) VisualizerState() VisualizerState {
	return s.visualizer().State()
}

// restartVisualizer restarts the sidecar pair on the current
// track at the current position. No-op when it is not
// running (the visualizer is closed, or never opened). Used
// by Seek and by the file-loaded path (track change).
func (s *Service) restartVisualizer() {
	viz := s.vizOrNil()
	if viz == nil || !viz.Running() {
		return
	}
	s.mu.Lock()
	if !s.active || s.st.Kind != "audio" {
		s.mu.Unlock()
		viz.Stop()
		return
	}
	pos := s.st.PlaylistPos
	var url string
	if pos >= 0 && pos < len(s.itemURLs) {
		url = s.itemURLs[pos]
	}
	cur := s.st.Position
	paused := !s.st.Playing
	s.mu.Unlock()
	if url == "" {
		viz.Stop()
		return
	}
	if err := viz.Start(url, cur, paused); err != nil {
		s.logf("visualizer: restart failed: %v", err)
	}
}

// --- resume / continue watching ---

// resumeKind is the resume-threshold kind for a file name:
// "audio" for audio files, "video" for everything else
// (design §8 — the 10s vs 30s margins).
func resumeKind(name string) string {
	if isAudioFile(name) {
		return "audio"
	}
	return "video"
}

// PlayerResumeInfo returns the resumable breakpoint for one file, or
// (nil, nil) when there is none. A row whose size or mtime no
// longer matches the live file is discarded as stale.
func (s *Service) ResumeInfo(ctx context.Context, mountID, ref string) (*PlayerResumeInfo, error) {
	if s.deps.DB == nil {
		return nil, nil
	}
	row, err := loadPlaybackProgress(s.deps.DB, mountID, ref)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	if s.deps.Stat == nil {
		return nil, nil
	}
	size, mtime, name, err := s.deps.Stat(ctx, mountID, ref)
	if err != nil {
		return nil, fmt.Errorf("断点续播：找不到这个文件了：%v", err)
	}
	if size != row.Size || !mtime.Equal(row.Mtime) {
		_ = deletePlaybackProgress(s.deps.DB, mountID, ref)
		return nil, nil
	}
	// The resume bar depends on the kind (design §8): audio
	// files use the 10-second margins, video the 30-second
	// ones. The kind is read off the file extension — audio
	// and video never share one.
	if !row.resumableKind(resumeKind(name)) {
		return nil, nil
	}
	return &PlayerResumeInfo{
		MountID: mountID, Ref: ref, Name: name,
		Position: float64(row.PositionMs) / 1000,
		Duration: float64(row.DurationMs) / 1000,
		DirRef:   row.DirRef,
	}, nil
}

// WatchList returns the resumable files, newest first, for the
// "继续观看" list. Rows whose file changed or vanished are
// dropped silently.
func (s *Service) WatchList() ([]PlayerWatchItem, error) {
	if s.deps.DB == nil || s.deps.Stat == nil {
		return nil, nil
	}
	rows, err := listPlaybackProgress(s.deps.DB)
	if err != nil {
		return nil, err
	}
	var out []PlayerWatchItem
	for _, row := range rows {
		size, mtime, name, err := s.deps.Stat(context.Background(), row.MountID, row.Ref)
		if err != nil {
			continue
		}
		if size != row.Size || !mtime.Equal(row.Mtime) {
			_ = deletePlaybackProgress(s.deps.DB, row.MountID, row.Ref)
			continue
		}
		if !row.resumableKind(resumeKind(name)) {
			continue
		}
		out = append(out, PlayerWatchItem{
			MountID: row.MountID, Ref: row.Ref, Name: name,
			Position: float64(row.PositionMs) / 1000,
			Duration: float64(row.DurationMs) / 1000,
			DirRef:   row.DirRef,
		})
		if len(out) >= 50 {
			break
		}
	}
	return out, nil
}

// saveProgress writes the current position to playback_progress
// (or deletes the row when watched through, >=95%). Called by
// the ticker (every 10s), Pause, Seek and Stop — always from
// the in-memory state, never by asking mpv.
func (s *Service) saveProgress() {
	if s.deps.DB == nil {
		return
	}
	s.mu.Lock()
	if !s.active {
		s.mu.Unlock()
		return
	}
	mountID, ref := s.st.MountID, s.st.Ref
	pos, dur := s.st.Position, s.st.Duration
	size, mtime, dirRef := s.curSize, s.curMtime, s.curDirRef
	s.mu.Unlock()
	if pos <= 0 || ref == "" {
		return
	}
	if dur > 0 && pos >= dur*0.95 {
		_ = deletePlaybackProgress(s.deps.DB, mountID, ref)
		return
	}
	_ = savePlaybackProgress(s.deps.DB, mountID, ref,
		int64(pos*1000), int64(dur*1000), size, mtime, dirRef)
}

// --- events ---

// onEvent is the IPC event callback: file-loaded, end-file and
// property-change.
func (s *Service) onEvent(ev map[string]any) {
	name, _ := ev["event"].(string)
	switch name {
	case "file-loaded":
		s.handleFileLoaded()
	case "end-file":
		reason, _ := ev["reason"].(string)
		s.handleEndFile(reason)
	case "property-change":
		prop, _ := ev["name"].(string)
		s.handlePropertyChange(prop, ev["data"])
	}
}

// handleFileLoaded runs when mpv loaded a file: sync the
// current item, apply a pending resume seek, pause for the
// episode timer, and load sidecar subtitles.
func (s *Service) handleFileLoaded() {
	s.mu.Lock()
	if !s.active {
		s.mu.Unlock()
		return
	}
	gen := s.gen
	pending := s.pendingResume
	s.st.Playing = true
	s.mu.Unlock()
	go s.afterFileLoaded(gen, pending)
}

func (s *Service) afterFileLoaded(gen uint64, pending float64) {
	ipc, err := s.requireIPC()
	if err != nil {
		return
	}
	if !s.sameGen(gen) {
		return
	}
	// mpv knows the index; trust it over the mirror.
	if v, err := ipc.GetProperty("playlist-pos"); err == nil {
		if f, ok := asFloat(v); ok {
			pos := int(f)
			s.mu.Lock()
			if pos >= 0 && pos < len(s.st.Playlist) {
				s.st.PlaylistPos = pos
				s.st.Ref = s.st.Playlist[pos].Ref
				s.st.Name = s.st.Playlist[pos].Name
				s.st.Position, s.st.Duration, s.st.Buffered = 0, 0, 0
				s.recoveryTried = false
			}
			s.mu.Unlock()
		}
	}
	if !s.sameGen(gen) {
		return
	}
	s.mu.Lock()
	mountID, ref, dirRef := s.st.MountID, s.st.Ref, s.curDirRef
	name := s.st.Name
	s.mu.Unlock()
	// Duration may not have arrived via property-change yet;
	// ask once so a fast Stop still saves a usable row.
	if v, err := ipc.GetProperty("duration"); err == nil {
		if f, ok := asFloat(v); ok && f > 0 {
			s.mu.Lock()
			s.st.Duration = f
			s.mu.Unlock()
		}
	}
	// Stat the new file so progress rows carry its size/mtime.
	if s.deps.Stat != nil {
		if size, mtime, _, err := s.deps.Stat(context.Background(), mountID, ref); err == nil {
			s.mu.Lock()
			s.curSize, s.curMtime = size, mtime
			s.mu.Unlock()
		}
	}
	// Tags for the new file (music player M1): the metadata
	// observe event may arrive before or after file-loaded,
	// so fetch once here too — the previous file's tags are
	// cleared first, and the fetch restores the new file's
	// (a miss leaves Metadata nil, never stale tags). The
	// accent follows the album once the tags are in.
	s.mu.Lock()
	s.st.Metadata = nil
	s.mu.Unlock()
	if v, err := ipc.GetProperty("metadata"); err == nil {
		if md := parseAudioMetadata(v); md != nil {
			s.mu.Lock()
			s.st.Metadata = md
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	s.refreshAccentLocked()
	s.mu.Unlock()
	if pending >= 0 {
		if _, err := ipc.Command([]any{"seek", pending, "absolute"}); err == nil {
			s.mu.Lock()
			if s.pendingResume == pending {
				s.pendingResume = -1
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	pauseNext := s.pauseOnNext
	s.pauseOnNext = false
	s.mu.Unlock()
	if pauseNext {
		_, _ = ipc.Command([]any{"set_property", "pause", true})
	}
	// Load sidecar subtitles once per (gen, ref).
	s.mu.Lock()
	skipSubs := s.subsLoadedGen == gen && s.subsLoadedRef == ref
	if !skipSubs {
		s.subsLoadedGen, s.subsLoadedRef = gen, ref
	}
	s.mu.Unlock()
	if !skipSubs {
		s.loadSubtitles(context.Background(), mountID, dirRef, name, gen)
	}
	s.refreshTracks()
	// The track changed under a running visualizer (next /
	// prev / auto-advance / same-kind reuse): restart the
	// sidecars on the new file at its start. No-op when the
	// visualizer is closed.
	s.restartVisualizer()
}

// handleEndFile reacts to a file ending. mpv auto-advances the
// playlist on eof, so Go only handles the last item (loop),
// the episode timer, and the error case (410 recovery).
func (s *Service) handleEndFile(reason string) {
	s.mu.Lock()
	if !s.active {
		s.mu.Unlock()
		return
	}
	pos := s.st.PlaylistPos
	last := pos >= len(s.st.Playlist)-1
	loop := s.st.Loop
	episode := s.st.Timer == "episode"
	s.mu.Unlock()

	switch reason {
	case "eof":
		// The file played through: count it as watched.
		s.mu.Lock()
		if s.st.Duration > 0 {
			s.st.Position = s.st.Duration
		}
		if pos >= 0 && pos < len(s.st.Playlist) {
			s.st.Playlist[pos].Done = true
		}
		s.mu.Unlock()
		s.saveProgress()
		if episode {
			s.mu.Lock()
			s.pauseOnNext = true
			s.st.Timer = "off"
			s.st.TimerLeft = 0
			s.timerLastSeen = "off"
			s.mu.Unlock()
			if ipc, err := s.requireIPC(); err == nil {
				_ = ipc.SetProperty("user-data/zydrive/timer", "off")
			}
		}
		if !last {
			return // mpv advances to the next item itself
		}
		switch loop {
		case "all":
			go func() {
				if ipc, err := s.requireIPC(); err == nil {
					_, _ = ipc.Command([]any{"playlist-play-index", 0})
				}
			}()
		case "one":
			go func() {
				if ipc, err := s.requireIPC(); err == nil {
					_, _ = ipc.Command([]any{"seek", 0, "absolute"})
					_ = ipc.SetProperty("pause", false)
				}
				// The sidecar read the file once: after the
				// loop-back to 0 it hits EOF and dies, so
				// restart it at the top (no-op when closed).
				s.restartVisualizer()
			}()
		default:
			s.mu.Lock()
			s.st.Playing = false
			s.mu.Unlock()
		}
	case "error":
		// A 410 (or another load failure) mid-playback: one
		// recovery attempt with a fresh token (design §4).
		go s.recoverOnce(context.Background())
	}
}

// recoverOnce re-mints the current file's playback URL and
// reloads it at the last known position. Only once per file:
// a second failure is reported in PlayerState.Error and stops
// playback instead of looping.
func (s *Service) recoverOnce(ctx context.Context) {
	s.mu.Lock()
	if s.recoveryTried {
		s.mu.Unlock()
		return
	}
	s.recoveryTried = true
	mountID := s.st.MountID
	pos := s.st.PlaylistPos
	var ref string
	if pos >= 0 && pos < len(s.st.Playlist) {
		ref = s.st.Playlist[pos].Ref
	}
	target := 0.0
	if s.lastPosRef == ref {
		target = s.lastPos
	}
	s.mu.Unlock()
	if ref == "" || s.deps.PlaybackURL == nil {
		s.failPlayback(fmt.Errorf("播放失败，无法恢复"))
		return
	}
	url, tok, err := s.deps.PlaybackURL(ctx, mountID, ref)
	if err != nil {
		s.failPlayback(fmt.Errorf("播放失败，重新取链接失败：%v", err))
		return
	}
	s.mu.Lock()
	if pos >= 0 && pos < len(s.itemTokens) {
		old := s.itemTokens[pos]
		s.itemTokens[pos] = tok
		s.itemURLs[pos] = url
		s.pendingResume = target
		s.mu.Unlock()
		if old != "" && s.deps.RevokeToken != nil {
			s.deps.RevokeToken(old)
		}
	} else {
		s.mu.Unlock()
	}
	ipc, err := s.requireIPC()
	if err != nil {
		s.failPlayback(err)
		return
	}
	if _, err := ipc.Command([]any{"loadfile", url, "replace"}); err != nil {
		s.failPlayback(fmt.Errorf("播放失败：%v", err))
		return
	}
}

// failPlayback records the error in PlayerState and stops.
func (s *Service) failPlayback(err error) {
	s.mu.Lock()
	s.st.Error = err.Error()
	s.mu.Unlock()
	_ = s.Stop()
}

// handlePropertyChange folds one observed property into the
// in-memory state.
func (s *Service) handlePropertyChange(name string, data any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case "time-pos":
		if f, ok := asFloat(data); ok {
			s.st.Position = f
			s.lastPos = f
			s.lastPosRef = s.st.Ref
		}
	case "pause":
		if b, ok := data.(bool); ok {
			s.st.Playing = !b
		}
	case "duration":
		if f, ok := asFloat(data); ok {
			s.st.Duration = f
		}
	case "playlist-pos":
		if f, ok := asFloat(data); ok {
			pos := int(f)
			if pos >= 0 && pos < len(s.st.Playlist) {
				s.st.PlaylistPos = pos
				s.st.Ref = s.st.Playlist[pos].Ref
				s.st.Name = s.st.Playlist[pos].Name
				// The name changed: the accent follows the
				// new file until its tags arrive (the
				// metadata event, or the afterFileLoaded
				// fetch, recomputes it from the album).
				s.refreshAccentLocked()
			}
		}
	case "metadata":
		// Audio tags for the current file (music player M1):
		// a nil/empty map clears the previous file's tags.
		s.st.Metadata = parseAudioMetadata(data)
		s.refreshAccentLocked()
	case "track-list":
		subs, audios, subID, audioID := parseTrackList(data)
		s.st.Subtitles = subs
		s.st.Audios = audios
		s.st.SubtitleID = subID
		s.st.AudioID = audioID
	case "chapter-list":
		s.st.Chapters = parseChapters(data)
	case "sid":
		s.st.SubtitleID = normalizeTrackID(data)
	case "aid":
		s.st.AudioID = normalizeTrackID(data)
	case "secondary-sid":
		s.st.SecondarySubtitleID = normalizeTrackID(data)
	case "volume":
		if f, ok := asFloat(data); ok {
			s.st.Volume = f
		}
	case "mute":
		if b, ok := data.(bool); ok {
			s.st.Muted = b
		}
	case "speed":
		if f, ok := asFloat(data); ok {
			s.st.Speed = f
		}
	case "fullscreen":
		if b, ok := data.(bool); ok {
			s.st.Fullscreen = b
		}
	case "ontop":
		if b, ok := data.(bool); ok {
			s.st.OnTop = b
		}
	}
}

// parseTrackList splits mpv's track-list into subtitle/audio
// tracks, with the selected ids.
func parseTrackList(data any) (subs, audios []PlayerTrack, subID, audioID string) {
	arr, ok := data.([]any)
	if !ok {
		return nil, nil, "", ""
	}
	subN, audioN := 0, 0
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		if typ != "sub" && typ != "audio" {
			continue
		}
		lang, _ := m["lang"].(string)
		title, _ := m["title"].(string)
		selected, _ := m["selected"].(bool)
		external, _ := m["external"].(bool)
		src := "embedded"
		if external {
			src = "external"
		}
		id := trackIDString(m["id"])
		if title == "" {
			title = lang
		}
		if typ == "sub" {
			subN++
			if title == "" {
				title = fmt.Sprintf("字幕 %d", subN)
			}
			subs = append(subs, PlayerTrack{ID: id, Title: title, Lang: lang, Source: src})
			if selected {
				subID = id
			}
		} else {
			audioN++
			if title == "" {
				title = fmt.Sprintf("音轨 %d", audioN)
			}
			audios = append(audios, PlayerTrack{ID: id, Title: title, Lang: lang, Source: src})
			if selected {
				audioID = id
			}
		}
	}
	return subs, audios, subID, audioID
}

// parseChapters parses mpv's chapter-list.
func parseChapters(data any) []Chapter {
	arr, ok := data.([]any)
	if !ok {
		return nil
	}
	var out []Chapter
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		t, _ := asFloat(m["time"])
		title, _ := m["title"].(string)
		out = append(out, Chapter{Time: t, Title: title})
	}
	return out
}

// trackIDString renders an mpv track id (JSON number) as a string.
func trackIDString(v any) string {
	if f, ok := asFloat(v); ok {
		return strconv.Itoa(int(f))
	}
	if str, ok := v.(string); ok {
		return str
	}
	return ""
}

// normalizeTrackID renders sid/aid/secondary-sid values: a number
// becomes its digits, "no" becomes "" (nothing selected).
func normalizeTrackID(v any) string {
	if str, ok := v.(string); ok {
		if str == "no" {
			return ""
		}
		return str
	}
	return trackIDString(v)
}

// asFloat reads a JSON number (float64, int, json.Number).
func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// refreshTracks re-reads track-list, audio devices and delay /
// subtitle style properties once (after file-loaded, and after
// an audio-device switch), in case the property-change events
// were missed.
func (s *Service) refreshTracks() {
	ipc, err := s.requireIPC()
	if err != nil {
		return
	}
	if v, err := ipc.GetProperty("track-list"); err == nil {
		subs, audios, subID, audioID := parseTrackList(v)
		s.mu.Lock()
		s.st.Subtitles, s.st.Audios = subs, audios
		s.st.SubtitleID, s.st.AudioID = subID, audioID
		s.mu.Unlock()
	}
	if v, err := ipc.GetProperty("audio-device-list"); err == nil {
		if arr, ok := v.([]any); ok {
			var devs []AudioDevice
			for _, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name, _ := m["name"].(string)
				desc, _ := m["description"].(string)
				if name == "" {
					continue
				}
				label := desc
				if label == "" {
					label = name
				}
				devs = append(devs, AudioDevice{ID: name, Label: label})
			}
			s.mu.Lock()
			s.st.AudioDevices = devs
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("audio-device"); err == nil {
		if str, ok := v.(string); ok {
			s.mu.Lock()
			s.st.AudioDeviceID = str
			s.mu.Unlock()
		}
	}
	for prop, set := range map[string]func(float64){
		"sub-delay":     func(f float64) { s.mu.Lock(); s.st.SubtitleDelay = f; s.mu.Unlock() },
		"audio-delay":   func(f float64) { s.mu.Lock(); s.st.AudioDelay = f; s.mu.Unlock() },
		"sub-font-size": func(f float64) { s.mu.Lock(); s.st.SubtitleSize = int(f); s.mu.Unlock() },
		"sub-pos":       func(f float64) { s.mu.Lock(); s.st.SubtitlePos = int(f); s.mu.Unlock() },
	} {
		if v, err := ipc.GetProperty(prop); err == nil {
			if f, ok := asFloat(v); ok {
				set(f)
			}
		}
	}
}

// refreshPlaylistMirror rebuilds the Go playlist order from
// mpv's playlist property (filenames are the minted URLs, so
// they map back to refs through itemURLs). Used after shuffle,
// where mpv reorders behind Go's back.
func (s *Service) refreshPlaylistMirror() {
	ipc, err := s.requireIPC()
	if err != nil {
		return
	}
	v, err := ipc.GetProperty("playlist")
	if err != nil {
		return
	}
	arr, ok := v.([]any)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	byURL := map[string]int{}
	for i, u := range s.itemURLs {
		byURL[u] = i
	}
	var items []PlaylistItem
	newPos := 0
	for i, entry := range arr {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := m["filename"].(string)
		j, ok := byURL[fn]
		if !ok {
			continue
		}
		items = append(items, s.st.Playlist[j])
		if cur, _ := m["current"].(bool); cur {
			newPos = len(items) - 1
		}
		_ = i
	}
	if len(items) == len(s.st.Playlist) {
		s.st.Playlist = items
		s.st.PlaylistPos = newPos
		if newPos >= 0 && newPos < len(items) {
			s.st.Ref = items[newPos].Ref
			s.st.Name = items[newPos].Name
		}
	}
}

// --- ticker ---

// startTicker starts the 1-second refresh loop (once per session).
func (s *Service) startTicker() {
	s.mu.Lock()
	if s.tickerStop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.tickerStop = stop
	s.mu.Unlock()
	go s.tickerLoop(stop)
}

func (s *Service) tickerLoop(stop chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.tick()
		}
	}
}

// tick refreshes the polled properties (time-pos, duration,
// buffered, A-B loop, loop mode, timer) and writes progress
// every 10 seconds.
func (s *Service) tick() {
	ipc, err := s.requireIPC()
	if err != nil {
		return
	}
	if v, err := ipc.GetProperty("time-pos"); err == nil {
		if f, ok := asFloat(v); ok {
			s.mu.Lock()
			s.st.Position = f
			s.lastPos = f
			s.lastPosRef = s.st.Ref
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("duration"); err == nil {
		if f, ok := asFloat(v); ok {
			s.mu.Lock()
			s.st.Duration = f
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("demuxer-cache-state"); err == nil {
		if m, ok := v.(map[string]any); ok {
			if cd, ok := asFloat(m["cache-duration"]); ok {
				s.mu.Lock()
				s.st.Buffered = s.st.Position + cd
				s.mu.Unlock()
			}
		}
	}
	// A-B loop + loop mode: polled (not only observed) so a
	// change made from the OSC script still shows in PlayerState.
	if v, err := ipc.GetProperty("ab-loop-a"); err == nil {
		s.syncABLoop("a", v)
	}
	if v, err := ipc.GetProperty("ab-loop-b"); err == nil {
		s.syncABLoop("b", v)
	}
	if v, err := ipc.GetProperty("loop-file"); err == nil {
		if str, ok := v.(string); ok && str == "inf" {
			s.mu.Lock()
			s.st.Loop = "one"
			s.mu.Unlock()
		} else if v2, err := ipc.GetProperty("loop-playlist"); err == nil {
			if str2, ok := v2.(string); ok {
				s.mu.Lock()
				if str2 == "inf" {
					s.st.Loop = "all"
				} else if s.st.Loop == "all" {
					s.st.Loop = "off"
				}
				s.mu.Unlock()
			}
		}
	}
	s.tickTimer(ipc)
	s.mu.Lock()
	last := s.progressLastWrite
	s.mu.Unlock()
	if time.Since(last) >= 10*time.Second {
		s.saveProgress()
		s.mu.Lock()
		s.progressLastWrite = time.Now()
		s.mu.Unlock()
	}
}

// syncABLoop folds one ab-loop-a/b property value into state
// ("no" or a number).
func (s *Service) syncABLoop(which string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p **float64
	if which == "a" {
		p = &s.abA
	} else {
		p = &s.abB
	}
	if str, ok := v.(string); ok && str == "no" {
		*p = nil
	} else if f, ok := asFloat(v); ok {
		cp := f
		*p = &cp
	}
	if s.abA != nil && s.abB != nil {
		s.st.ABLoop = &ABLoop{A: *s.abA, B: *s.abB}
	} else {
		s.st.ABLoop = nil
	}
}

// tickTimer implements the stop timer (Go-side only, design
// §9): it reads user-data/zydrive/timer — written by the OSC
// script or SetTimer — counts a seconds timer down once a
// second, writes the remainder back to
// user-data/zydrive/timer-left for the script to display, and
// pauses at zero.
func (s *Service) tickTimer(ipc *ipcClient) {
	v, err := ipc.GetProperty("user-data/zydrive/timer")
	if err != nil {
		return // never set: nothing to do
	}
	str, _ := v.(string)
	s.mu.Lock()
	if str != s.timerLastSeen {
		s.timerLastSeen = str
		switch str {
		case "off", "":
			s.st.Timer = "off"
			s.st.TimerLeft = 0
		case "episode":
			s.st.Timer = "episode"
			s.st.TimerLeft = 0
		default:
			if n, err := strconv.Atoi(str); err == nil && n > 0 {
				s.st.Timer = "seconds"
				s.st.TimerLeft = n
			}
		}
		s.mu.Unlock()
		return
	}
	mode, left := s.st.Timer, s.st.TimerLeft
	s.mu.Unlock()
	if mode != "seconds" || left <= 0 {
		return
	}
	left--
	s.mu.Lock()
	s.st.TimerLeft = left
	s.mu.Unlock()
	_ = ipc.SetProperty("user-data/zydrive/timer-left", left)
	if left <= 0 {
		_ = ipc.SetProperty("pause", true)
		_ = ipc.SetProperty("user-data/zydrive/timer", "off")
		s.mu.Lock()
		s.st.Timer = "off"
		s.st.TimerLeft = 0
		s.timerLastSeen = "off"
		s.mu.Unlock()
	}
}

// refreshState pulls the observed properties once right after
// connect, so State() is populated before the first tick.
func (s *Service) refreshState(ipc *ipcClient) {
	if v, err := ipc.GetProperty("pause"); err == nil {
		if b, ok := v.(bool); ok {
			s.mu.Lock()
			s.st.Playing = !b
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("duration"); err == nil {
		if f, ok := asFloat(v); ok {
			s.mu.Lock()
			s.st.Duration = f
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("volume"); err == nil {
		if f, ok := asFloat(v); ok {
			s.mu.Lock()
			s.st.Volume = f
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("speed"); err == nil {
		if f, ok := asFloat(v); ok {
			s.mu.Lock()
			s.st.Speed = f
			s.mu.Unlock()
		}
	}
	if v, err := ipc.GetProperty("metadata"); err == nil {
		if md := parseAudioMetadata(v); md != nil {
			s.mu.Lock()
			s.st.Metadata = md
			s.refreshAccentLocked()
			s.mu.Unlock()
		}
	}
	s.refreshTracks()
}
