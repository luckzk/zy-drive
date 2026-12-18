// SPDX-License-Identifier: MPL-2.0
package player

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

// service_test.go — the player service against a fake mpv.
//
// The fake mpv is the test binary itself, re-executed: TestMain
// checks ZYDRIVE_FAKE_MPV and runs fakeMPVMain instead of the
// tests. The fake speaks real mpv JSON IPC over the socket
// --input-ipc-server points at, advances time-pos on a ticker,
// and auto-advances its playlist on end-of-file, like real mpv.
// Duration is ZYDRIVE_FAKE_MPV_DURATION seconds (default 120);
// ZYDRIVE_FAKE_MPV_EMIT_ERROR_AFTER=N makes it emit one
// end-file reason=error N seconds after the first loadfile
// (the 410-recovery path).

func TestMain(m *testing.M) {
	if os.Getenv("ZYDRIVE_FAKE_MPV") == "1" {
		fakeMPVMain()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// --- fake mpv process ---

type fakeMPVState struct {
	mu           sync.Mutex
	sendMu       sync.Mutex
	conn         net.Conn
	playing      bool
	paused       bool
	pos          float64
	duration     float64
	playlist     []string
	posIdx       int
	volume       float64
	speed        float64
	muted        bool
	fullscreen   bool
	ontop        bool
	sid          any
	aid          any
	secondarySid any
	subDelay     float64
	audioDelay   float64
	subFontSize  float64
	subPos       float64
	loopPlaylist string
	loopFile     string
	abLoopA      any
	abLoopB      any
	audioDevice  string
	timer        string
	timerLeft    int
	done         any
	addedSubs    []string
	quit         chan struct{}
}

func fakeMPVMain() {
	args := os.Args[1:]
	for _, a := range args {
		if a == "--version" {
			fmt.Println("mpv 0.40.0 Copyright © 2000-2023 mpv/MPlayer/mplayer2 projects")
			return
		}
	}
	var sockPath string
	var mediaURL string
	for _, a := range args {
		if strings.HasPrefix(a, "--input-ipc-server=") {
			sockPath = strings.TrimPrefix(a, "--input-ipc-server=")
		} else if !strings.HasPrefix(a, "--") {
			mediaURL = a
		}
	}
	if sockPath == "" {
		fmt.Fprintln(os.Stderr, "fake mpv: no --input-ipc-server")
		os.Exit(2)
	}
	dur := 120.0
	if v := os.Getenv("ZYDRIVE_FAKE_MPV_DURATION"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			dur = f
		}
	}
	st := &fakeMPVState{
		playing: false, paused: false, duration: dur,
		volume: 100, speed: 1, sid: float64(3), aid: float64(2),
		secondarySid: "no", subFontSize: 55, subPos: 100,
		loopPlaylist: "no", loopFile: "no",
		abLoopA: "no", abLoopB: "no", audioDevice: "auto",
		quit: make(chan struct{}),
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake mpv listen:", err)
		os.Exit(2)
	}
	defer ln.Close()
	conn, err := ln.Accept()
	if err != nil {
		os.Exit(2)
	}
	st.conn = conn
	defer conn.Close()
	// Real mpv starts playing its URL argument immediately,
	// often before the client connects: mirror that, so the
	// service's playback-active reconcile is exercised too.
	if mediaURL != "" && os.Getenv("ZYDRIVE_FAKE_MPV_LOG_URL") == "1" {
		// Real mpv echoes the URL it opens into its log.
		fmt.Fprintf(os.Stderr, "[ffmpeg] Opening '%s' for reading\n", mediaURL)
	}
	if mediaURL != "" {
		st.mu.Lock()
		st.playlist = []string{mediaURL}
		st.posIdx = 0
		st.pos = 0
		st.playing = true
		st.mu.Unlock()
		go func() {
			time.Sleep(20 * time.Millisecond)
			st.send(map[string]any{"event": "file-loaded"})
			st.send(map[string]any{"event": "playback-restart"})
		}()
	}
	go st.clock()
	if v := os.Getenv("ZYDRIVE_FAKE_MPV_EMIT_ERROR_AFTER"); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil {
			go func() {
				time.Sleep(time.Duration(secs * float64(time.Second)))
				st.send(map[string]any{"event": "end-file", "reason": "error"})
			}()
		}
	}
	// ZYDRIVE_FAKE_MPV_EXIT_AFTER=N makes the fake exit on its
	// own N seconds after startup (like a user closing the mpv
	// window, or a crash when ZYDRIVE_FAKE_MPV_EXIT_CODE is
	// nonzero): the service's monitor path, not Stop.
	if v := os.Getenv("ZYDRIVE_FAKE_MPV_EXIT_AFTER"); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil {
			code := 0
			if c := os.Getenv("ZYDRIVE_FAKE_MPV_EXIT_CODE"); c != "" {
				if n, err := strconv.Atoi(c); err == nil {
					code = n
				}
			}
			go func() {
				time.Sleep(time.Duration(secs * float64(time.Second)))
				os.Exit(code)
			}()
		}
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		cmdArr, _ := msg["command"].([]any)
		if len(cmdArr) == 0 {
			continue
		}
		cmd, _ := cmdArr[0].(string)
		reqID := msg["request_id"]
		data, errStr, exit := st.handle(cmd, cmdArr[1:])
		resp := map[string]any{"request_id": reqID, "error": errStr}
		if data != nil {
			resp["data"] = data
		}
		b, _ := json.Marshal(resp)
		st.sendRaw(b)
		if exit {
			time.Sleep(50 * time.Millisecond)
			return
		}
	}
}

func (st *fakeMPVState) send(ev map[string]any) {
	b, _ := json.Marshal(ev)
	st.sendRaw(b)
}

func (st *fakeMPVState) sendRaw(b []byte) {
	st.sendMu.Lock()
	defer st.sendMu.Unlock()
	_, _ = st.conn.Write(append(b, '\n'))
}

// clock advances the fake position and auto-advances the
// playlist at end-of-file, like real mpv.
func (st *fakeMPVState) clock() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-st.quit:
			return
		case <-t.C:
		}
		st.mu.Lock()
		if !st.playing || st.paused || len(st.playlist) == 0 {
			st.mu.Unlock()
			continue
		}
		st.pos += 0.1 * st.speed
		if st.pos < st.duration {
			st.mu.Unlock()
			continue
		}
		st.pos = st.duration
		if st.posIdx < len(st.playlist)-1 {
			st.posIdx++
			st.pos = 0
			st.mu.Unlock()
			st.send(map[string]any{"event": "end-file", "reason": "eof"})
			st.send(map[string]any{"event": "property-change", "id": float64(4), "name": "playlist-pos", "data": float64(st.posIdx)})
			st.send(map[string]any{"event": "file-loaded"})
			st.send(map[string]any{"event": "playback-restart"})
			continue
		}
		st.playing = false
		st.mu.Unlock()
		st.send(map[string]any{"event": "end-file", "reason": "eof"})
	}
}

func (st *fakeMPVState) trackList() []any {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := []any{
		map[string]any{"id": float64(1), "type": "video", "selected": true},
		map[string]any{"id": float64(2), "type": "audio", "lang": "eng", "title": "English", "selected": true},
		map[string]any{"id": float64(3), "type": "sub", "lang": "chi", "title": "中文", "selected": true},
	}
	for i, name := range st.addedSubs {
		out = append(out, map[string]any{
			"id": float64(100 + i), "type": "sub", "lang": "", "title": name,
			"external": true, "selected": false,
		})
	}
	return out
}

func (st *fakeMPVState) playlistProp() []any {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []any
	for i, fn := range st.playlist {
		out = append(out, map[string]any{
			"filename": fn, "current": i == st.posIdx, "playing": i == st.posIdx,
		})
	}
	return out
}

// handle answers one command. exit=true asks the main loop to quit.
func (st *fakeMPVState) handle(cmd string, args []any) (data any, errStr string, exit bool) {
	errStr = "success"
	getArg := func(i int) any {
		if i < len(args) {
			return args[i]
		}
		return nil
	}
	strArg := func(i int) string {
		if s, ok := getArg(i).(string); ok {
			return s
		}
		return ""
	}
	numArg := func(i int) float64 {
		if f, ok := asFloat(getArg(i)); ok {
			return f
		}
		return 0
	}
	switch cmd {
	case "quit":
		return nil, errStr, true
	case "get_property":
		switch strArg(0) {
		case "time-pos":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.pos, errStr, false
		case "playback-active":
			st.mu.Lock()
			defer st.mu.Unlock()
			return len(st.playlist) > 0, errStr, false
		case "duration":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.duration, errStr, false
		case "pause":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.paused, errStr, false
		case "playlist-pos":
			st.mu.Lock()
			defer st.mu.Unlock()
			return float64(st.posIdx), errStr, false
		case "playlist":
			return st.playlistProp(), errStr, false
		case "track-list":
			return st.trackList(), errStr, false
		case "chapter-list":
			return []any{
				map[string]any{"time": float64(0), "title": "Chapter 1"},
				map[string]any{"time": float64(60), "title": "Chapter 2"},
			}, errStr, false
		case "volume":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.volume, errStr, false
		case "mute":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.muted, errStr, false
		case "speed":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.speed, errStr, false
		case "fullscreen":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.fullscreen, errStr, false
		case "ontop":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.ontop, errStr, false
		case "sid":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.sid, errStr, false
		case "aid":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.aid, errStr, false
		case "secondary-sid":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.secondarySid, errStr, false
		case "sub-delay":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.subDelay, errStr, false
		case "audio-delay":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.audioDelay, errStr, false
		case "sub-font-size":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.subFontSize, errStr, false
		case "sub-pos":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.subPos, errStr, false
		case "loop-playlist":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.loopPlaylist, errStr, false
		case "loop-file":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.loopFile, errStr, false
		case "ab-loop-a":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.abLoopA, errStr, false
		case "ab-loop-b":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.abLoopB, errStr, false
		case "audio-device-list":
			return []any{
				map[string]any{"name": "auto", "description": "Auto"},
				map[string]any{"name": "null", "description": "Null output"},
			}, errStr, false
		case "audio-device":
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.audioDevice, errStr, false
		case "metadata":
			// Music player M1: embedded tags, as real mpv
			// reports them (lowercase keys, track "1/3").
			return map[string]any{
				"title": "测试歌曲一", "artist": "测试歌手",
				"album": "测试专辑", "track": "1/3",
				"date": "2024", "genre": "Test",
			}, errStr, false
		case "demuxer-cache-state":
			return map[string]any{"cache-duration": float64(5)}, errStr, false
		case "user-data/zydrive/timer":
			st.mu.Lock()
			defer st.mu.Unlock()
			if st.timer == "" {
				return nil, "property unavailable", false
			}
			return st.timer, errStr, false
		case "user-data/zydrive/timer-left":
			st.mu.Lock()
			defer st.mu.Unlock()
			return float64(st.timerLeft), errStr, false
		case "user-data/zydrive/done":
			st.mu.Lock()
			defer st.mu.Unlock()
			if st.done == nil {
				return nil, "property unavailable", false
			}
			return st.done, errStr, false
		case "width":
			return float64(1280), errStr, false
		case "height":
			return float64(720), errStr, false
		case "video-format", "video-codec":
			return "h264", errStr, false
		case "audio-codec":
			return "aac", errStr, false
		case "file-format":
			return "mp4", errStr, false
		case "container-fps":
			return float64(25), errStr, false
		case "video-bitrate":
			return float64(1000000), errStr, false
		default:
			return nil, "property unavailable", false
		}
	case "set_property":
		name := strArg(0)
		val := getArg(1)
		st.mu.Lock()
		switch name {
		case "pause":
			if b, ok := val.(bool); ok {
				st.paused = b
			}
		case "volume":
			if f, ok := asFloat(val); ok {
				st.volume = f
			}
		case "mute":
			if b, ok := val.(bool); ok {
				st.muted = b
			}
		case "speed":
			if f, ok := asFloat(val); ok {
				st.speed = f
			}
		case "fullscreen":
			if b, ok := val.(bool); ok {
				st.fullscreen = b
			}
		case "ontop":
			if b, ok := val.(bool); ok {
				st.ontop = b
			}
		case "sid":
			st.sid = val
		case "aid":
			st.aid = val
		case "secondary-sid":
			st.secondarySid = val
		case "sub-delay":
			if f, ok := asFloat(val); ok {
				st.subDelay = f
			}
		case "audio-delay":
			if f, ok := asFloat(val); ok {
				st.audioDelay = f
			}
		case "sub-font-size":
			if f, ok := asFloat(val); ok {
				st.subFontSize = f
			}
		case "sub-pos":
			if f, ok := asFloat(val); ok {
				st.subPos = f
			}
		case "loop-playlist":
			if s, ok := val.(string); ok {
				st.loopPlaylist = s
			}
		case "loop-file":
			if s, ok := val.(string); ok {
				st.loopFile = s
			}
		case "ab-loop-a":
			st.abLoopA = val
		case "ab-loop-b":
			st.abLoopB = val
		case "audio-device":
			if s, ok := val.(string); ok {
				st.audioDevice = s
			}
		case "user-data/zydrive/timer":
			if s, ok := val.(string); ok {
				st.timer = s
			}
		case "user-data/zydrive/timer-left":
			if f, ok := asFloat(val); ok {
				st.timerLeft = int(f)
			}
		case "user-data/zydrive/done":
			st.done = val
			// Tests read the push back through a file (the
			// fake runs in a child process): record every
			// set, so the test can assert the exact JSON
			// array mpv received.
			if path := os.Getenv("ZYDRIVE_FAKE_MPV_DONE_FILE"); path != "" {
				if b, err := json.Marshal(val); err == nil {
					_ = os.WriteFile(path, b, 0o644)
				}
			}
		}
		st.mu.Unlock()
		if name == "pause" {
			if b, ok := val.(bool); ok {
				st.send(map[string]any{"event": "property-change", "id": float64(2), "name": "pause", "data": b})
			}
		}
		return nil, errStr, false
	case "observe_property":
		return nil, errStr, false
	case "loadfile":
		url := strArg(0)
		mode := strArg(1)
		st.mu.Lock()
		switch mode {
		case "replace":
			st.playlist = []string{url}
			st.posIdx = 0
			st.pos = 0
			st.playing = true
			st.paused = false
		case "append-play", "append":
			st.playlist = append(st.playlist, url)
		case "insert-at":
			at := int(numArg(2))
			if at < 0 {
				at = 0
			}
			if at > len(st.playlist) {
				at = len(st.playlist)
			}
			st.playlist = append(st.playlist, "")
			copy(st.playlist[at+1:], st.playlist[at:])
			st.playlist[at] = url
			if at <= st.posIdx {
				st.posIdx++
			}
		default:
			st.playlist = []string{url}
			st.posIdx = 0
			st.pos = 0
			st.playing = true
		}
		st.mu.Unlock()
		if mode == "replace" || mode == "" {
			st.send(map[string]any{"event": "file-loaded"})
			st.send(map[string]any{"event": "playback-restart"})
		}
		return nil, errStr, false
	case "playlist-next":
		st.mu.Lock()
		if st.posIdx < len(st.playlist)-1 {
			st.posIdx++
			st.pos = 0
			st.playing = true
		}
		st.mu.Unlock()
		st.send(map[string]any{"event": "file-loaded"})
		return nil, errStr, false
	case "playlist-prev":
		st.mu.Lock()
		if st.posIdx > 0 {
			st.posIdx--
			st.pos = 0
			st.playing = true
		}
		st.mu.Unlock()
		st.send(map[string]any{"event": "file-loaded"})
		return nil, errStr, false
	case "playlist-play-index":
		n := int(numArg(0))
		st.mu.Lock()
		if n >= 0 && n < len(st.playlist) {
			st.posIdx = n
			st.pos = 0
			st.playing = true
		}
		st.mu.Unlock()
		st.send(map[string]any{"event": "file-loaded"})
		return nil, errStr, false
	case "playlist-remove":
		n := int(numArg(0))
		st.mu.Lock()
		if n >= 0 && n < len(st.playlist) {
			st.playlist = append(st.playlist[:n], st.playlist[n+1:]...)
			if st.posIdx >= len(st.playlist) {
				st.posIdx = len(st.playlist) - 1
			}
			if st.posIdx < 0 {
				st.posIdx = 0
			}
		}
		st.mu.Unlock()
		return nil, errStr, false
	case "playlist-clear":
		st.mu.Lock()
		st.playlist = nil
		st.posIdx = 0
		st.playing = false
		st.mu.Unlock()
		return nil, errStr, false
	case "playlist-shuffle":
		st.mu.Lock()
		cur := ""
		if st.posIdx >= 0 && st.posIdx < len(st.playlist) {
			cur = st.playlist[st.posIdx]
		}
		for i, j := 0, len(st.playlist)-1; i < j; i, j = i+1, j-1 {
			st.playlist[i], st.playlist[j] = st.playlist[j], st.playlist[i]
		}
		for i, u := range st.playlist {
			if u == cur {
				st.posIdx = i
			}
		}
		st.mu.Unlock()
		return nil, errStr, false
	case "playlist-move":
		// Same semantics as real mpv 0.37 (verified over
		// IPC): remove at from, then insert at to — except
		// when from < to the item lands at to-1. The playing
		// item is tracked by URL, so posIdx follows it.
		from, to := int(numArg(0)), int(numArg(1))
		st.mu.Lock()
		if from < 0 || from >= len(st.playlist) || to < 0 || to >= len(st.playlist) {
			st.mu.Unlock()
			return nil, "error running command", false
		}
		cur := ""
		if st.posIdx >= 0 && st.posIdx < len(st.playlist) {
			cur = st.playlist[st.posIdx]
		}
		it := st.playlist[from]
		st.playlist = append(st.playlist[:from], st.playlist[from+1:]...)
		ins := to
		if from < to {
			ins = to - 1
		}
		st.playlist = append(st.playlist, "")
		copy(st.playlist[ins+1:], st.playlist[ins:])
		st.playlist[ins] = it
		for i, u := range st.playlist {
			if u == cur {
				st.posIdx = i
			}
		}
		st.mu.Unlock()
		return nil, errStr, false
	case "seek":
		sec := numArg(0)
		how := strArg(1)
		st.mu.Lock()
		if how == "relative" {
			st.pos += sec
		} else {
			st.pos = sec
		}
		if st.pos < 0 {
			st.pos = 0
		}
		if st.pos > st.duration {
			st.pos = st.duration
		}
		st.mu.Unlock()
		return nil, errStr, false
	case "frame-step":
		st.mu.Lock()
		st.pos += 1.0 / 25.0
		st.mu.Unlock()
		return nil, errStr, false
	case "sub-seek", "sub-add":
		if cmd == "sub-add" {
			st.mu.Lock()
			st.addedSubs = append(st.addedSubs, filepath.Base(strArg(0)))
			st.mu.Unlock()
		}
		return nil, errStr, false
	case "screenshot-to-file":
		path := strArg(0)
		_ = os.WriteFile(path, []byte{}, 0o644)
		return nil, errStr, false
	case "screenshot":
		return nil, errStr, false
	default:
		return nil, errStr, false
	}
}

// --- test deps ---

type memFile struct {
	name  string
	size  int64
	mtime time.Time
}

type memDeps struct {
	mu          sync.Mutex
	files       map[string]*memFile // ref -> file
	dirs        map[string][]DirEntry
	contents    map[string]string // ref -> file bytes (OpenRead)
	minted      []string          // refs PlaybackURL was called for, in order
	sizedMinted []string          // refs PlaybackURLSized was called for, in order
	revoked     []string
	subDir      string
}

func (m *memDeps) deps(t *testing.T, db *cache.DB) Deps {
	t.Helper()
	subDir := t.TempDir()
	m.subDir = subDir
	return Deps{
		DB: db.SQL,
		PlaybackURL: func(ctx context.Context, mountID, ref string) (string, string, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if _, ok := m.files[ref]; !ok {
				return "", "", fmt.Errorf("mem: no such file %q", ref)
			}
			tok := "tok-" + ref
			m.minted = append(m.minted, ref)
			return "http://127.0.0.1:9/preview/" + tok, tok, nil
		},
		PlaybackURLSized: func(ctx context.Context, mountID, ref, name string, size int64) (string, string, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if _, ok := m.files[ref]; !ok {
				return "", "", fmt.Errorf("mem: no such file %q", ref)
			}
			if size <= 0 {
				return "", "", fmt.Errorf("mem: sized mint with size %d", size)
			}
			tok := "tok-" + ref
			m.sizedMinted = append(m.sizedMinted, ref)
			return "http://127.0.0.1:9/preview/" + tok, tok, nil
		},
		RevokeToken: func(tok string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.revoked = append(m.revoked, tok)
		},
		Browse: func(ctx context.Context, mountID, ref string) ([]DirEntry, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			entries, ok := m.dirs[ref]
			if !ok {
				return nil, fmt.Errorf("mem: no such dir %q", ref)
			}
			return append([]DirEntry(nil), entries...), nil
		},
		Stat: func(ctx context.Context, mountID, ref string) (int64, time.Time, string, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			f, ok := m.files[ref]
			if !ok {
				return 0, time.Time{}, "", fmt.Errorf("mem: no such file %q", ref)
			}
			return f.size, f.mtime, f.name, nil
		},
		OpenRead: func(ctx context.Context, mountID, ref string) (io.ReadCloser, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if c, ok := m.contents[ref]; ok {
				return io.NopCloser(strings.NewReader(c)), nil
			}
			return nil, fmt.Errorf("mem: OpenRead unused for %q", ref)
		},
		DownloadSubtitle: func(ctx context.Context, mountID, ref string) (string, error) {
			p := filepath.Join(subDir, filepath.Base(ref))
			if err := os.WriteFile(p, []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o644); err != nil {
				return "", err
			}
			return p, nil
		},
		MpvPath: func() string {
			return os.Args[0]
		},
		UseBuiltinOSC: func() bool { return false },
		Logf:          func(format string, args ...any) {},
	}
}

// fakeMpvEnv enables the fake-mpv gate in the child process for
// the duration of the test.
func fakeMpvEnv(t *testing.T, duration string) {
	t.Helper()
	t.Setenv("ZYDRIVE_FAKE_MPV", "1")
	if duration != "" {
		t.Setenv("ZYDRIVE_FAKE_MPV_DURATION", duration)
	}
}

// openPlayerDB opens a migrated cache DB for progress tests.
func openPlayerDB(t *testing.T) *cache.DB {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// waitState polls PlayerState until cond holds or the deadline hits.
func waitState(t *testing.T, s *Service, timeout time.Duration, what string, cond func(PlayerState) bool) PlayerState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := s.State()
		if cond(st) {
			return st
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; last state: %+v", what, s.State())
	return s.State()
}

func TestServiceMpvStatusFake(t *testing.T) {
	fakeMpvEnv(t, "")
	s := NewWithOptions(Deps{
		MpvPath: func() string { return os.Args[0] },
		Logf:    func(format string, args ...any) {},
	}, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	st := s.MpvStatus()
	if !st.Installed {
		t.Fatalf("MpvStatus = %+v, want installed", st)
	}
	if st.Version != "0.40.0" {
		t.Fatalf("Version = %q, want 0.40.0", st.Version)
	}
	if st.Path == "" {
		t.Fatalf("Path empty, want the fake mpv path")
	}
}

func TestServiceNoMpv(t *testing.T) {
	s := New(Deps{
		MpvPath: func() string { return "/nonexistent/mpv-binary" },
		Logf:    func(format string, args ...any) {},
	})
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "", false); err == nil {
		t.Fatalf("Play without mpv should fail")
	} else if !strings.Contains(err.Error(), "mpv") {
		t.Fatalf("Play error = %q, want it to mention mpv", err)
	}
	if err := s.Pause(); err == nil {
		t.Fatalf("Pause without a session should fail")
	} else if !strings.Contains(err.Error(), "未运行") {
		t.Fatalf("Pause error = %q, want it to say the player is not running", err)
	}
}

func TestServicePlayPauseSeek(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
			"ep02.mp4": {name: "test-ep02.mp4", size: 2000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {
				{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now},
				{Name: "test-ep02.mp4", Ref: "ep02.mp4", Size: 2000, ModTime: now},
			},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.Play(ctx, "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	st := waitState(t, s, 5*time.Second, "active playback", func(st PlayerState) bool {
		return st.Active && st.Playing && st.Name == "test-ep01.mp4"
	})
	if len(st.Playlist) != 2 {
		t.Fatalf("playlist = %d items, want 2", len(st.Playlist))
	}
	if st.PlaylistPos != 0 {
		t.Fatalf("playlistPos = %d, want 0", st.PlaylistPos)
	}
	if err := s.Seek(5); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	waitState(t, s, 5*time.Second, "position ~5s", func(st PlayerState) bool {
		return st.Position >= 4.5 && st.Position <= 7
	})
	if err := s.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	waitState(t, s, 5*time.Second, "paused", func(st PlayerState) bool { return !st.Playing })
	if err := s.Resume(); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	waitState(t, s, 5*time.Second, "playing again", func(st PlayerState) bool { return st.Playing })
	if err := s.SetVolume(42); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	if got := s.State().Volume; got != 42 {
		t.Fatalf("Volume = %v, want 42", got)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
	// Tokens are revoked on Stop.
	md.mu.Lock()
	revoked := append([]string(nil), md.revoked...)
	md.mu.Unlock()
	if len(revoked) == 0 {
		t.Fatalf("no tokens revoked on Stop")
	}
}

// playFakeWithExit starts playback with the fake mpv and makes
// the fake exit on its own after exitAfter seconds (exit code
// exitCode; "" = 0). TMPDIR is isolated per test, so the OSC
// temp file and the IPC socket can be asserted on afterwards.
func playFakeWithExit(t *testing.T, exitAfter, exitCode string) (*Service, *memDeps, string) {
	t.Helper()
	fakeMpvEnv(t, "")
	t.Setenv("ZYDRIVE_FAKE_MPV_EXIT_AFTER", exitAfter)
	if exitCode != "" {
		t.Setenv("ZYDRIVE_FAKE_MPV_EXIT_CODE", exitCode)
	}
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now}},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	t.Cleanup(func() { s.Shutdown() })
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitState(t, s, 5*time.Second, "active playback", func(st PlayerState) bool {
		return st.Active && st.Playing
	})
	return s, md, tmpdir
}

// TestServiceUnexpectedExitReason covers the monitor path: the
// fake mpv exits on its own (exit 0, like a user closing the
// window) — the state must go inactive with a displayable
// reason, the tokens must be revoked, and no temp files
// (OSC script, IPC socket) may be left behind.
func TestServiceUnexpectedExitReason(t *testing.T) {
	s, md, tmpdir := playFakeWithExit(t, "1", "")
	st := waitState(t, s, 5*time.Second, "inactive after mpv exit", func(st PlayerState) bool {
		return !st.Active
	})
	if st.ExitReason == "" {
		t.Fatalf("ExitReason empty after unexpected exit, want a reason")
	}
	if !strings.Contains(st.ExitReason, "已关闭") {
		t.Fatalf("ExitReason = %q, want it to say the window closed", st.ExitReason)
	}
	if st.Playing || st.Name != "" {
		t.Fatalf("state after exit = %+v, want inactive with no playing file", st)
	}
	md.mu.Lock()
	revoked := append([]string(nil), md.revoked...)
	md.mu.Unlock()
	if len(revoked) == 0 {
		t.Fatalf("no tokens revoked on unexpected exit")
	}
	// No temp files left: the OSC script and the IPC socket
	// both live in TMPDIR for this test.
	leftover, err := filepath.Glob(filepath.Join(tmpdir, "zydrive-*"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(leftover) != 0 {
		t.Fatalf("temp files left after exit: %v", leftover)
	}
}

// TestServiceCrashExitReason is the same path with a nonzero
// exit code: the reason must say the exit was unexpected and
// name the code, so the frontend can show it as an error.
func TestServiceCrashExitReason(t *testing.T) {
	s, _, _ := playFakeWithExit(t, "1", "3")
	st := waitState(t, s, 5*time.Second, "inactive after mpv crash", func(st PlayerState) bool {
		return !st.Active
	})
	if !strings.Contains(st.ExitReason, "意外退出") || !strings.Contains(st.ExitReason, "退出码 3") {
		t.Fatalf("ExitReason = %q, want a crash reason naming exit code 3", st.ExitReason)
	}
}

// TestServiceStopClearsExitReason: a Stop the user asked for
// leaves no exit reason — the frontend must not report the
// playback as having ended on its own.
func TestServiceStopClearsExitReason(t *testing.T) {
	s, _, tmpdir := playFakeWithExit(t, "60", "")
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := waitState(t, s, 5*time.Second, "inactive after Stop", func(st PlayerState) bool {
		return !st.Active
	})
	if st.ExitReason != "" {
		t.Fatalf("ExitReason = %q after Stop, want empty", st.ExitReason)
	}
	leftover, err := filepath.Glob(filepath.Join(tmpdir, "zydrive-*"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(leftover) != 0 {
		t.Fatalf("temp files left after Stop: %v", leftover)
	}
}

// TestWriteOSCFileCleansStale covers the sweep in writeOSCFile:
// files from dead ZyDrive runs are removed, a file owned by a
// live pid (pid 1) is kept, and unrelated files are untouched.
func TestWriteOSCFileCleansStale(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	stale := filepath.Join(tmpdir, "zydrive-osc-999999.lua")
	if err := os.WriteFile(stale, []byte("-- stale"), 0o644); err != nil {
		t.Fatalf("write stale: %v", err)
	}
	live := filepath.Join(tmpdir, "zydrive-osc-1.lua")
	if err := os.WriteFile(live, []byte("-- live"), 0o644); err != nil {
		t.Fatalf("write live: %v", err)
	}
	other := filepath.Join(tmpdir, "something-else.txt")
	if err := os.WriteFile(other, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write other: %v", err)
	}
	got, err := writeOSCFile()
	if err != nil {
		t.Fatalf("writeOSCFile: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(got) })
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale OSC file %s was not removed", stale)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live-pid OSC file %s was removed: %v", live, err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("unrelated file %s was removed: %v", other, err)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("fresh OSC file %s missing: %v", got, err)
	}
}

func TestServiceAutoAdvance(t *testing.T) {
	fakeMpvEnv(t, "2") // 2-second episodes: eof comes fast
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
			"ep02.mp4": {name: "test-ep02.mp4", size: 2000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {
				{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now},
				{Name: "test-ep02.mp4", Ref: "ep02.mp4", Size: 2000, ModTime: now},
			},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	// loadfile -> file-loaded -> seek -> pause -> end-file eof
	// -> next item: the full chain, against the fake.
	st := waitState(t, s, 10*time.Second, "auto-advance to ep02", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Name == "test-ep02.mp4"
	})
	if !st.Playing {
		t.Fatalf("after advance, Playing = false, want true")
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestServiceProgressResumeAndWatchList(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now}},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.Play(ctx, "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitState(t, s, 5*time.Second, "active playback", func(st PlayerState) bool { return st.Active })
	// Wait for the duration too: Seek/Pause save progress, and
	// a row saved with DurationMs=0 is not resumable (there
	// is no end to measure from) — without this the test
	// flakes when the fake mpv's duration event is slow.
	waitState(t, s, 5*time.Second, "duration known", func(st PlayerState) bool { return st.Duration > 0 })
	// Seek to 40s (of 120s) and pause: both write progress.
	if err := s.Seek(40); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	// The fake mpv sends file-loaded twice (it auto-plays its
	// argv URL, then the service's loadfile replace sends
	// another); each spawns an afterFileLoaded goroutine that
	// resets Position to 0. A late one can land after Seek and
	// wipe the saved row — wait until the state has settled
	// (Position >= 39: the 1s tick restores Position from the
	// fake, whose clock is at 40 after the seek), then seek
	// once more to re-anchor at exactly 40 and pause at once.
	// (A two-sided 39–41 window does not work: the fake clock
	// advances 0.1s per 100ms, so by the first tick Position
	// is already 41.00000000000007.) Without this the test
	// flakes under load.
	waitState(t, s, 5*time.Second, "position settled after seek", func(st PlayerState) bool {
		return st.Position >= 39
	})
	if err := s.Seek(40); err != nil {
		t.Fatalf("Seek again: %v", err)
	}
	if err := s.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	info, err := s.ResumeInfo(ctx, "m1", "ep01.mp4")
	if err != nil {
		t.Fatalf("PlayerResumeInfo: %v", err)
	}
	if info == nil {
		t.Fatalf("PlayerResumeInfo = nil, want a breakpoint at ~40s")
	}
	if info.Position < 39 || info.Position > 41 {
		t.Fatalf("PlayerResumeInfo.Position = %v, want ~40", info.Position)
	}
	if info.DirRef != "dir1" {
		t.Fatalf("PlayerResumeInfo.DirRef = %q, want dir1", info.DirRef)
	}
	wl, err := s.WatchList()
	if err != nil {
		t.Fatalf("WatchList: %v", err)
	}
	if len(wl) != 1 || wl[0].Ref != "ep01.mp4" {
		t.Fatalf("WatchList = %+v, want one ep01 row", wl)
	}
	// Replacing the file (size changes) invalidates the row.
	md.mu.Lock()
	md.files["ep01.mp4"].size = 1001
	md.mu.Unlock()
	info, err = s.ResumeInfo(ctx, "m1", "ep01.mp4")
	if err != nil {
		t.Fatalf("PlayerResumeInfo after replace: %v", err)
	}
	if info != nil {
		t.Fatalf("PlayerResumeInfo after file replace = %+v, want nil (stale row dropped)", info)
	}
	// mtime changes invalidate too.
	md.mu.Lock()
	md.files["ep01.mp4"].size = 1000
	md.files["ep01.mp4"].mtime = now.Add(time.Hour)
	md.mu.Unlock()
	// Re-save a row at 40s, then check the mtime mismatch drops it.
	if err := savePlaybackProgress(db.SQL, nil, "m1", "ep01.mp4", 40000, 120000, 1000, now, "dir1"); err != nil {
		t.Fatalf("savePlaybackProgress: %v", err)
	}
	info, err = s.ResumeInfo(ctx, "m1", "ep01.mp4")
	if err != nil {
		t.Fatalf("PlayerResumeInfo after mtime change: %v", err)
	}
	if info != nil {
		t.Fatalf("PlayerResumeInfo after mtime change = %+v, want nil", info)
	}
	// Watched-through (>=95%) is not resumable.
	md.mu.Lock()
	md.files["ep01.mp4"].mtime = now
	md.mu.Unlock()
	if err := savePlaybackProgress(db.SQL, nil, "m1", "ep01.mp4", 115000, 120000, 1000, now, "dir1"); err != nil {
		t.Fatalf("savePlaybackProgress: %v", err)
	}
	info, err = s.ResumeInfo(ctx, "m1", "ep01.mp4")
	if err != nil {
		t.Fatalf("PlayerResumeInfo watched: %v", err)
	}
	if info != nil {
		t.Fatalf("PlayerResumeInfo watched-through = %+v, want nil", info)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProgressTableRoundTrip(t *testing.T) {
	db := openPlayerDB(t)
	v, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if v < 58 {
		t.Fatalf("SchemaVersion = %d, want >= 58 (v58 playback_progress)", v)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := ensurePlaybackProgressTable(db.SQL); err != nil {
		t.Fatalf("ensurePlaybackProgressTable: %v", err)
	}
	if err := savePlaybackProgress(db.SQL, nil, "m1", "a.mp4", 45000, 120000, 777, now, "d1"); err != nil {
		t.Fatalf("save: %v", err)
	}
	row, err := loadPlaybackProgress(db.SQL, nil, "m1", "a.mp4")
	if err != nil || row == nil {
		t.Fatalf("load: row=%+v err=%v", row, err)
	}
	if row.PositionMs != 45000 || row.Size != 777 || row.DirRef != "d1" {
		t.Fatalf("row = %+v, want position 45000 size 777 dir d1", row)
	}
	if !row.resumable() {
		t.Fatalf("row should be resumable (45s of 120s)")
	}
	if row.watchedThrough() {
		t.Fatalf("row should not be watched-through")
	}
	// Upsert overwrites.
	if err := savePlaybackProgress(db.SQL, nil, "m1", "a.mp4", 114000, 120000, 777, now, "d1"); err != nil {
		t.Fatalf("save2: %v", err)
	}
	row, _ = loadPlaybackProgress(db.SQL, nil, "m1", "a.mp4")
	if !row.watchedThrough() {
		t.Fatalf("114s of 120s should be watched-through")
	}
	if err := deletePlaybackProgress(db.SQL, nil, "m1", "a.mp4"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	row, _ = loadPlaybackProgress(db.SQL, nil, "m1", "a.mp4")
	if row != nil {
		t.Fatalf("load after delete = %+v, want nil", row)
	}
	// Resumable boundaries: <=30s no, >=duration-30s no.
	for _, tc := range []struct {
		pos, dur int64
		want     bool
	}{
		{30000, 120000, false},
		{31000, 120000, true},
		{89000, 120000, true},
		{90000, 120000, false},
		{5000, 0, false},
	} {
		r := &playbackRow{PositionMs: tc.pos, DurationMs: tc.dur}
		if got := r.resumable(); got != tc.want {
			t.Fatalf("resumable(%d/%d) = %v, want %v", tc.pos, tc.dur, got, tc.want)
		}
	}
}

func TestServiceSubtitles(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
			"ep01.srt": {name: "test-ep01.srt", size: 97, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {
				{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now},
				{Name: "test-ep01.srt", Ref: "ep01.srt", Size: 97, ModTime: now},
			},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	// The sidecar subtitle is downloaded and sub-add'ed after
	// file-loaded; it then shows in track-list as external.
	waitState(t, s, 8*time.Second, "external subtitle in track list", func(st PlayerState) bool {
		for _, tr := range st.Subtitles {
			if tr.Source == "external" {
				return true
			}
		}
		return false
	})
	if err := s.SetLoop("all"); err != nil {
		t.Fatalf("SetLoop: %v", err)
	}
	if got := s.State().Loop; got != "all" {
		t.Fatalf("Loop = %q, want all", got)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestServiceTimerCountdown covers the stop-timer execution
// path (tickTimer): the timer is set the way the OSC script
// sets it — by writing user-data/zydrive/timer directly — and
// the ticker must count it down and pause at zero.
func TestServiceTimerCountdown(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now}},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitState(t, s, 5*time.Second, "active playback", func(st PlayerState) bool { return st.Active })
	// 2-second timer: the ticker counts down and pauses.
	s.mu.Lock()
	ipc := s.ipc
	s.mu.Unlock()
	if ipc == nil {
		t.Fatal("no IPC client while playing")
	}
	if err := ipc.SetProperty("user-data/zydrive/timer", "2"); err != nil {
		t.Fatalf("set timer property: %v", err)
	}
	waitState(t, s, 8*time.Second, "timer fired and paused", func(st PlayerState) bool {
		return st.Timer == "off" && !st.Playing
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestServiceErrorRecovery(t *testing.T) {
	fakeMpvEnv(t, "")
	t.Setenv("ZYDRIVE_FAKE_MPV_EMIT_ERROR_AFTER", "1")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now}},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitState(t, s, 5*time.Second, "active playback", func(st PlayerState) bool { return st.Active })
	// The fake emits end-file reason=error after 1s. The
	// service must re-mint once and keep playing, not stop.
	// The first mint is sized (v0.72.5), the recovery re-mint
	// is the plain single-file path: count both.
	waitState(t, s, 8*time.Second, "recovery re-mint", func(st PlayerState) bool {
		md.mu.Lock()
		defer md.mu.Unlock()
		return len(md.minted)+len(md.sizedMinted) >= 2
	})
	st := s.State()
	if !st.Active {
		t.Fatalf("after recovery, Active = false, want true (state: %+v)", st)
	}
	if st.Error != "" {
		t.Fatalf("after recovery, Error = %q, want empty", st.Error)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestPlayVideoBigFolderVirtualQueue is the v0.72.5 regression:
// a 500-episode folder queues in full, but every episode mints
// through the sized path — local token minting, zero per-episode
// Stat/cloud requests (on cloud189 one Stat re-lists the whole
// parent folder). Queue order and start index are unchanged.
func TestPlayVideoBigFolderVirtualQueue(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{},
		dirs:  map[string][]DirEntry{},
	}
	for i := 0; i < 500; i++ {
		ref := "ep" + pad3(i) + ".mkv"
		md.files[ref] = &memFile{name: ref, size: 1000000 + int64(i), mtime: now}
		md.dirs["season"] = append(md.dirs["season"], DirEntry{Name: ref, Ref: ref, Size: 1000000 + int64(i), ModTime: now})
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.Play(context.Background(), "m1", "ep250.mkv", "season", false); err != nil {
		t.Fatalf("Play(big folder): %v", err)
	}
	st := s.State()
	if len(st.Playlist) != 500 {
		t.Fatalf("playlist = %d items, want the full 500-episode queue", len(st.Playlist))
	}
	// Mirror order is the listing order; mpv's own position
	// follows the historical video append order (start item
	// first), which this change deliberately does not touch.
	if st.Playlist[0].Ref != "ep000.mkv" || st.Playlist[250].Ref != "ep250.mkv" || st.Playlist[499].Ref != "ep499.mkv" {
		t.Fatalf("playlist order = %q...%q...%q, want ep000/ep250/ep499",
			st.Playlist[0].Ref, st.Playlist[250].Ref, st.Playlist[499].Ref)
	}
	md.mu.Lock()
	sized, plain := len(md.sizedMinted), len(md.minted)
	md.mu.Unlock()
	if sized != 500 || plain != 0 {
		t.Fatalf("minted sized=%d plain=%d, want 500/0 (no per-episode Stat path)", sized, plain)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestWatchListGroupedValidation is the v0.72.5 regression:
// continue-watching rows validate with one ListDir per
// (mount, folder) and zero per-row Stat, however many rows
// share the folder or have vanished. Vanished rows drop,
// size/mtime-mismatched rows drop and are deleted, valid
// rows keep newest-first order.
func TestWatchListGroupedValidation(t *testing.T) {
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	// Rows newest first: a1 valid, a2 vanished, a3 replaced
	// (size differs), b1 valid — all resumable positions.
	rows := []struct {
		ref, dir string
		size     int64
		updated  string
	}{
		{"seasonA/ep01.mkv", "seasonA", 1000, "2026-12-08T04:00:00Z"},
		{"seasonA/ep02.mkv", "seasonA", 1000, "2026-12-08T03:00:00Z"},
		{"seasonA/ep03.mkv", "seasonA", 1000, "2026-12-08T02:00:00Z"},
		{"seasonB/ep01.mkv", "seasonB", 2000, "2026-12-08T01:00:00Z"},
	}
	for _, r := range rows {
		if _, err := db.SQL.Exec(`INSERT INTO playback_progress
			(mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at)
			VALUES ('m1', ?, 60000, 3600000, ?, ?, ?, ?)`,
			r.ref, r.size, now.Format(time.RFC3339Nano), r.dir, r.updated); err != nil {
			t.Fatalf("insert progress %s: %v", r.ref, err)
		}
	}
	listCalls := map[string]int{}
	statCalls := 0
	s := NewWithOptions(Deps{
		DB: db.SQL,
		ListDir: func(ctx context.Context, mountID, ref string) ([]DirEntry, error) {
			listCalls[ref]++
			switch ref {
			case "seasonA":
				// ep02 vanished; ep03 replaced (size 9999).
				return []DirEntry{
					{Name: "ep01.mkv", Ref: "seasonA/ep01.mkv", Size: 1000, ModTime: now},
					{Name: "ep03.mkv", Ref: "seasonA/ep03.mkv", Size: 9999, ModTime: now},
				}, nil
			case "seasonB":
				return []DirEntry{
					{Name: "ep01.mkv", Ref: "seasonB/ep01.mkv", Size: 2000, ModTime: now},
				}, nil
			}
			return nil, fmt.Errorf("no such dir %q", ref)
		},
		Stat: func(ctx context.Context, mountID, ref string) (int64, time.Time, string, error) {
			statCalls++
			return 0, time.Time{}, "", fmt.Errorf("Stat must not be called")
		},
	}, Options{})
	defer s.Shutdown()
	wl, err := s.WatchList()
	if err != nil {
		t.Fatalf("WatchList: %v", err)
	}
	if len(wl) != 2 || wl[0].Ref != "seasonA/ep01.mkv" || wl[1].Ref != "seasonB/ep01.mkv" {
		t.Fatalf("WatchList = %+v, want [seasonA/ep01 seasonB/ep01]", wl)
	}
	if statCalls != 0 {
		t.Fatalf("Stat calls = %d, want 0 (grouped validation)", statCalls)
	}
	if listCalls["seasonA"] != 1 || listCalls["seasonB"] != 1 || len(listCalls) != 2 {
		t.Fatalf("ListDir calls = %v, want one per folder", listCalls)
	}
	// The replaced row is deleted; the vanished row is not
	// (same as the old Stat-error path).
	var n int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM playback_progress WHERE ref = 'seasonA/ep03.mkv'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("replaced row count = %d err=%v, want deleted", n, err)
	}
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM playback_progress WHERE ref = 'seasonA/ep02.mkv'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("vanished row count = %d err=%v, want kept", n, err)
	}
}

// TestMpvLogRedactsMediaURL: mpv's stdout/stderr land in
// /tmp/zydrive-mpv.log through the redacting writer — the
// loopback playback token mpv echoes must not survive into
// the file that outlives the session.
func TestMpvLogRedactsMediaURL(t *testing.T) {
	fakeMpvEnv(t, "")
	t.Setenv("ZYDRIVE_FAKE_MPV_LOG_URL", "1")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4": {name: "test-ep01.mp4", size: 1000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now}},
		},
	}
	deps := md.deps(t, db)
	const tok = "0123456789abcdef0123456789abcdef"
	deps.PlaybackURL = func(ctx context.Context, mountID, ref string) (string, string, error) {
		return "http://127.0.0.1:54321/preview/" + tok, tok, nil
	}
	deps.PlaybackURLSized = func(ctx context.Context, mountID, ref, name string, size int64) (string, string, error) {
		return "http://127.0.0.1:54321/preview/" + tok, tok, nil
	}
	s := NewWithOptions(deps, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.Play(context.Background(), "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitState(t, s, 5*time.Second, "active playback", func(st PlayerState) bool {
		return st.Active && st.Playing
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
	data, err := os.ReadFile("/tmp/zydrive-mpv.log")
	if err != nil {
		t.Fatalf("read mpv log: %v", err)
	}
	if strings.Contains(string(data), tok) {
		t.Errorf("mpv log leaked playback token:\n%s", data)
	}
	if !strings.Contains(string(data), "/preview/***") {
		t.Errorf("mpv log missing redacted preview URL:\n%s", data)
	}
}
