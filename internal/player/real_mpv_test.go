// SPDX-License-Identifier: MPL-2.0
package player

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

// real_mpv_test.go — integration against the real mpv binary
// (design §13). Skipped unless ZYDRIVE_REAL_MPV_TEST=1, and
// it needs the test media dir (ZYDRIVE_PLAYER_TESTDATA,
// default /tmp/player-test) with test-ep01.mp4 (30s, audio),
// test-ep02.mp4 and test-ep01.srt. Headless: --vo=null
// --ao=null, so it runs on a VM without a display. The media
// is served over a local HTTP server (Range-capable, like the
// App's loopback proxy); the service itself is what is under
// test, not the proxy.

func realMpvTestdata(t *testing.T) string {
	t.Helper()
	if os.Getenv("ZYDRIVE_REAL_MPV_TEST") != "1" {
		t.Skip("real mpv test: set ZYDRIVE_REAL_MPV_TEST=1 to run")
	}
	dir := os.Getenv("ZYDRIVE_PLAYER_TESTDATA")
	if dir == "" {
		dir = "/tmp/player-test"
	}
	for _, f := range []string{"test-ep01.mp4", "test-ep02.mp4", "test-ep01.srt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Skipf("test media %s missing in %s: %v", f, dir, err)
		}
	}
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skipf("mpv not installed: %v", err)
	}
	return dir
}

// realDeps serves one directory over HTTP (Range-capable via
// ServeContent) and backs the player Deps with local files.
func realDeps(t *testing.T, dir string, db *cache.DB) (Deps, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		p := filepath.Join(dir, name)
		f, err := os.Open(p)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
	}))
	t.Cleanup(srv.Close)
	deps := Deps{
		DB: db.SQL,
		PlaybackURL: func(ctx context.Context, mountID, ref string) (string, string, error) {
			if _, err := os.Stat(filepath.Join(dir, ref)); err != nil {
				return "", "", err
			}
			return srv.URL + "/" + ref, "real-tok-" + ref, nil
		},
		RevokeToken: func(token string) {},
		Browse: func(ctx context.Context, mountID, ref string) ([]DirEntry, error) {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return nil, err
			}
			var out []DirEntry
			for _, e := range entries {
				fi, err := e.Info()
				if err != nil {
					continue
				}
				out = append(out, DirEntry{
					Name: e.Name(), Ref: e.Name(), IsDir: e.IsDir(),
					Size: fi.Size(), ModTime: fi.ModTime(),
				})
			}
			return out, nil
		},
		Stat: func(ctx context.Context, mountID, ref string) (int64, time.Time, string, error) {
			fi, err := os.Stat(filepath.Join(dir, ref))
			if err != nil {
				return 0, time.Time{}, "", err
			}
			return fi.Size(), fi.ModTime(), fi.Name(), nil
		},
		OpenRead: func(ctx context.Context, mountID, ref string) (io.ReadCloser, error) {
			return os.Open(filepath.Join(dir, ref))
		},
		DownloadSubtitle: func(ctx context.Context, mountID, ref string) (string, error) {
			// The preview cache is App-side; here the file
			// already sits on local disk, so hand mpv the
			// path itself.
			return filepath.Join(dir, ref), nil
		},
		MpvPath:       func() string { return "" }, // auto-discover
		UseBuiltinOSC: func() bool { return false },
		Logf:          func(format string, args ...any) { t.Logf(format, args...) },
	}
	return deps, srv
}

func TestRealMpvPlaySeekPauseNext(t *testing.T) {
	dir := realMpvTestdata(t)
	db := openPlayerDB(t)
	deps, _ := realDeps(t, dir, db)
	s := NewWithOptions(deps, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()

	mpvSt := s.MpvStatus()
	if !mpvSt.Installed {
		t.Fatalf("MpvStatus = %+v, want installed (mpv 0.37.0 on this VM)", mpvSt)
	}
	t.Logf("mpv: %s %s", mpvSt.Path, mpvSt.Version)

	ctx := context.Background()
	if err := s.Play(ctx, "m1", "test-ep01.mp4", dir, false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	// Real playback: the position must actually advance.
	waitState(t, s, 15*time.Second, "position advancing past 1s", func(st PlayerState) bool {
		return st.Active && st.Playing && st.Position > 1
	})
	st := s.State()
	if st.Duration < 29 || st.Duration > 31 {
		t.Fatalf("Duration = %v, want ~30s", st.Duration)
	}
	if len(st.Playlist) != 2 {
		t.Fatalf("playlist = %d items, want 2 (ep01+ep02)", len(st.Playlist))
	}
	if st.Buffered < st.Position {
		t.Fatalf("Buffered = %v < Position = %v", st.Buffered, st.Position)
	}
	// The real zy-osc.lua must load without Lua errors.
	if data, err := os.ReadFile("/tmp/zydrive-mpv.log"); err == nil {
		log := string(data)
		for _, bad := range []string{"Error loading script", "Lua error", "[lua]"} {
			if strings.Contains(log, bad) {
				t.Fatalf("mpv log mentions %q:\n%s", bad, log)
			}
		}
		t.Logf("mpv log (%d bytes) has no Lua errors", len(log))
	}
	// Seek to 10s and confirm.
	if err := s.Seek(10); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	waitState(t, s, 10*time.Second, "position ~10s", func(st PlayerState) bool {
		return st.Position >= 9.5 && st.Position <= 13
	})
	// Pause / resume.
	if err := s.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	waitState(t, s, 5*time.Second, "paused", func(st PlayerState) bool { return !st.Playing })
	if err := s.Resume(); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	waitState(t, s, 5*time.Second, "playing again", func(st PlayerState) bool { return st.Playing })
	// Subtitle sidecar: test-ep01.srt must have been sub-add'ed.
	waitState(t, s, 10*time.Second, "external subtitle listed", func(st PlayerState) bool {
		for _, tr := range st.Subtitles {
			if tr.Source == "external" {
				return true
			}
		}
		return false
	})
	// Next episode.
	if err := s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	waitState(t, s, 10*time.Second, "ep02 playing", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Name == "test-ep02.mp4" && st.Playing
	})
	// Progress: seek to 10s of the 20s file and stop; the row
	// must be written with a real duration (10s is under the
	// 30s resume bar, so PlayerResumeInfo stays nil — the bar
	// itself is covered by the fake-mpv test with a 120s
	// duration).
	// Wait until ep02 is actually playing (time-pos advancing)
	// before seeking: a seek issued the instant the playlist
	// flips can land before mpv is ready for it.
	waitState(t, s, 10*time.Second, "ep02 position advancing", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Position > 0.5
	})
	if err := s.Seek(10); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
	row, err := loadPlaybackProgress(db.SQL, nil, "m1", "test-ep02.mp4")
	if err != nil {
		t.Fatalf("loadPlaybackProgress: %v", err)
	}
	if row == nil {
		t.Fatalf("no progress row for ep02 after Stop")
	}
	t.Logf("progress row: position=%dms duration=%dms", row.PositionMs, row.DurationMs)
	if row.PositionMs < 8000 || row.PositionMs > 12000 {
		t.Fatalf("progress position = %dms, want ~10000", row.PositionMs)
	}
	if row.DurationMs < 19000 || row.DurationMs > 21000 {
		t.Fatalf("progress duration = %dms, want ~20000", row.DurationMs)
	}
	// No orphan mpv after Stop: match only this run's mpv
	// (its socket carries this test process's pid), so a
	// stale mpv from another run cannot fail this check.
	time.Sleep(500 * time.Millisecond)
	if out, _ := exec.Command("pgrep", "-f", fmt.Sprintf("zydrive-mpv-%d.sock", os.Getpid())).Output(); len(out) > 0 {
		t.Fatalf("mpv still running after Stop: %s", out)
	}
}

func TestRealMpvShutdownKillsProcess(t *testing.T) {
	dir := realMpvTestdata(t)
	db := openPlayerDB(t)
	deps, _ := realDeps(t, dir, db)
	s := NewWithOptions(deps, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	if err := s.Play(context.Background(), "m1", "test-ep01.mp4", dir, false); err != nil {
		t.Fatalf("Play: %v", err)
	}
	waitState(t, s, 15*time.Second, "active playback", func(st PlayerState) bool { return st.Active && st.Playing })
	// ZyDrive quits without Stop: Shutdown must kill mpv.
	s.Shutdown()
	time.Sleep(500 * time.Millisecond)
	if out, _ := exec.Command("pgrep", "-f", fmt.Sprintf("zydrive-mpv-%d.sock", os.Getpid())).Output(); len(out) > 0 {
		t.Fatalf("mpv still running after Shutdown: %s", out)
	}
	if st := s.State(); st.Active {
		t.Fatalf("PlayerState after Shutdown: Active = true")
	}
}

// TestRealMpvAudio is the music player (M1) against real mpv
// 0.37: PlayAudio on a 70s tagged mp3, real metadata, lyrics
// from the same-stem .lrc, Next/Prev, Seek, playlist-move and
// the audio resume thresholds — then Stop with no orphan mpv.
func TestRealMpvAudio(t *testing.T) {
	dir := realMpvTestdata(t)
	for _, f := range []string{"test-song01.mp3", "test-song02.mp3", "test-song03.flac", "test-song01.lrc"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Skipf("test audio %s missing in %s: %v", f, dir, err)
		}
	}
	db := openPlayerDB(t)
	deps, _ := realDeps(t, dir, db)
	s := NewWithOptions(deps, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()

	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "test-song01.mp3", dir, false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	// Real playback: position advances, and the real tags
	// arrive (not the fake's fixed map).
	st := waitState(t, s, 15*time.Second, "audio playing with real metadata", func(st PlayerState) bool {
		return st.Active && st.Playing && st.Kind == "audio" &&
			st.Metadata != nil && st.Metadata.Title == "测试歌曲一" &&
			st.Position > 1 && st.Duration > 69 && st.Duration < 71
	})
	if st.Metadata.Artist != "测试歌手" || st.Metadata.Album != "测试专辑" ||
		st.Metadata.Track != "1/3" || st.Metadata.Date != "2024" || st.Metadata.Genre != "Test" {
		t.Fatalf("Metadata = %+v, want the file's real tags", st.Metadata)
	}
	if st.Accent != accentFor("测试专辑") {
		t.Fatalf("Accent = %q, want accentFor(测试专辑) = %q", st.Accent, accentFor("测试专辑"))
	}
	if len(st.Playlist) != 3 {
		t.Fatalf("playlist = %d items, want 3 audio files (mp4/srt/lrc excluded)", len(st.Playlist))
	}
	// Lyrics from the same-stem .lrc, read through the real
	// OpenRead path (local files here).
	lines, err := s.Lyrics(ctx, "m1", "test-song01.mp3")
	if err != nil {
		t.Fatalf("Lyrics: %v", err)
	}
	if len(lines) != 10 {
		t.Fatalf("Lyrics = %d lines, want 10", len(lines))
	}
	if lines[0].TimeSec != 0 || lines[len(lines)-1].TimeSec != 65 {
		t.Fatalf("Lyrics range = %v..%v, want 0..65", lines[0].TimeSec, lines[len(lines)-1].TimeSec)
	}
	// Seek to 30s and confirm.
	if err := s.Seek(30); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	waitState(t, s, 10*time.Second, "position ~30s", func(st PlayerState) bool {
		return st.Position >= 29.5 && st.Position <= 33
	})
	// Next song: the tags follow the file, not the session.
	if err := s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	waitState(t, s, 10*time.Second, "song02 playing with its tags", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Name == "test-song02.mp3" &&
			st.Metadata != nil && st.Metadata.Title == "测试歌曲二"
	})
	if err := s.Prev(); err != nil {
		t.Fatalf("Prev: %v", err)
	}
	waitState(t, s, 10*time.Second, "song01 playing again", func(st PlayerState) bool {
		return st.PlaylistPos == 0 && st.Name == "test-song01.mp3"
	})
	// playlist-move over real IPC: move the last song to the
	// front; the playing song follows to pos 1.
	if err := s.MoveInPlaylist(2, 0); err != nil {
		t.Fatalf("MoveInPlaylist(2,0): %v", err)
	}
	st = s.State()
	if got := playlistNames(st); got != "test-song03.flac,test-song01.mp3,test-song02.mp3" {
		t.Fatalf("playlist after move = %q, want s3,s1,s2", got)
	}
	if st.PlaylistPos != 1 || st.Ref != "test-song01.mp3" {
		t.Fatalf("after move: pos=%d ref=%q, want pos 1 ref test-song01.mp3", st.PlaylistPos, st.Ref)
	}
	assertURLsFollowPlaylist(t, s)
	// Audio resume: 30s of 70s is past the 10s bar, so Stop
	// must leave a resumable breakpoint.
	if err := s.Seek(30); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
	info, err := s.ResumeInfo(ctx, "m1", "test-song01.mp3")
	if err != nil {
		t.Fatalf("ResumeInfo: %v", err)
	}
	if info == nil {
		t.Fatalf("ResumeInfo = nil, want a breakpoint at ~30s (audio 10s bar)")
	}
	if info.Position < 29 || info.Position > 33 {
		t.Fatalf("ResumeInfo.Position = %v, want ~30", info.Position)
	}
	row, err := loadPlaybackProgress(db.SQL, nil, "m1", "test-song01.mp3")
	if err != nil {
		t.Fatalf("loadPlaybackProgress: %v", err)
	}
	if row == nil {
		t.Fatalf("no progress row for song01 after Stop")
	}
	t.Logf("progress row: position=%dms duration=%dms", row.PositionMs, row.DurationMs)
	if row.DurationMs < 69000 || row.DurationMs > 71000 {
		t.Fatalf("progress duration = %dms, want ~70000", row.DurationMs)
	}
	time.Sleep(500 * time.Millisecond)
	if out, _ := exec.Command("pgrep", "-f", fmt.Sprintf("zydrive-mpv-%d.sock", os.Getpid())).Output(); len(out) > 0 {
		t.Fatalf("mpv still running after Stop: %s", out)
	}
}

// TestRealMpvDoneUserDataAndBackfill is the user-data/done
// contract (item 22-Go) plus the per-row backfill (item 10)
// against real mpv 0.37: Play pushes [] for a fresh queue
// (read back over a second IPC connection to the same
// socket), a played-through song pushes [0], and each played
// row carries its own tags — song02's tags differ from
// song01's, so a mis-attribution would show.
func TestRealMpvDoneUserDataAndBackfill(t *testing.T) {
	dir := realMpvTestdata(t)
	for _, f := range []string{"test-song01.mp3", "test-song02.mp3"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Skipf("test audio %s missing in %s: %v", f, dir, err)
		}
	}
	db := openPlayerDB(t)
	deps, _ := realDeps(t, dir, db)
	s := NewWithOptions(deps, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()

	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "test-song01.mp3", dir, false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	// Fresh queue: done is [] on mpv.
	if got, err := getDoneProp(s); err != nil {
		t.Fatalf("getDoneProp after Play: %v", err)
	} else if len(got) != 0 {
		t.Fatalf("user-data/zydrive/done after Play = %v, want []", got)
	}
	// Song01's row backfills with its own tags.
	waitState(t, s, 15*time.Second, "song01 row backfilled", func(st PlayerState) bool {
		return st.Active && st.Metadata != nil && len(st.Playlist) > 0 &&
			st.Playlist[0].Artist == "测试歌手" && st.Playlist[0].Album == "测试专辑"
	})
	// Seek to 2s before the end: eof comes fast, then [0].
	if err := s.Seek(68); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	waitState(t, s, 15*time.Second, "song01 done", func(st PlayerState) bool {
		return len(st.Playlist) > 0 && st.Playlist[0].Done
	})
	if got := waitDoneProp(t, s, 10*time.Second, []int{0}); !equalInts(got, []int{0}) {
		t.Fatalf("user-data/zydrive/done after eof = %v, want [0]", got)
	}
	// Song02 auto-plays with its own tags on its own row.
	waitState(t, s, 15*time.Second, "song02 row backfilled", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Metadata != nil && st.Metadata.Title == "测试歌曲二" &&
			len(st.Playlist) > 1 && st.Playlist[1].Artist == "测试歌手二" && st.Playlist[1].Album == "测试专辑二"
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// getDoneProp reads user-data/zydrive/done back from the
// running mpv over a second IPC connection to the same socket
// (the service's own client never reads it — only Lua does).
func getDoneProp(s *Service) ([]int, error) {
	s.mu.Lock()
	sock := s.sockPath
	s.mu.Unlock()
	c, err := dialIPC(sock, nil)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	v, err := c.GetProperty("user-data/zydrive/done")
	if err != nil {
		return nil, err
	}
	arr, _ := v.([]any)
	out := []int{}
	for _, e := range arr {
		if f, ok := asFloat(e); ok {
			out = append(out, int(f))
		}
	}
	return out, nil
}

// waitDoneProp polls the done property until it equals want
// (the eof push is async — it leaves the event loop on a
// goroutine — so the read-back races the waitState poll that
// observes Done).
func waitDoneProp(t *testing.T, s *Service, timeout time.Duration, want []int) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last []int
	for time.Now().Before(deadline) {
		got, err := getDoneProp(s)
		if err == nil {
			last = got
			if equalInts(got, want) {
				return got
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestRealMpvVisualizer is the music visualizer (M2) against
// real mpv 0.37 + real ffmpeg 8.1.2: the sidecars read the
// same HTTP URL mpv plays from, levels/spectrum flow, Pause /
// Seek / Next restart or freeze them through the Service
// hooks, killing ffmpeg stops only the picture (mpv keeps
// playing), and Stop leaves no ffmpeg behind.
func TestRealMpvVisualizer(t *testing.T) {
	dir := realMpvTestdata(t)
	for _, f := range []string{"test-song01.mp3", "test-song02.mp3", "test-song03.flac"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Skipf("test audio %s missing in %s: %v", f, dir, err)
		}
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skipf("ffmpeg not installed: %v", err)
	}
	db := openPlayerDB(t)
	deps, _ := realDeps(t, dir, db)
	s := NewWithOptions(deps, Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()

	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "test-song01.mp3", dir, false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	waitState(t, s, 15*time.Second, "audio playing", func(st PlayerState) bool {
		return st.Active && st.Playing && st.Kind == "audio" && st.Position > 1
	})
	// Start the sidecars on the same URL mpv plays from.
	if err := s.VisualizerStart(); err != nil {
		t.Fatalf("VisualizerStart: %v", err)
	}
	viz := s.vizOrNil()
	if viz == nil {
		t.Fatalf("VisualizerStart succeeded but no visualizer exists")
	}
	st := waitViz(t, viz, 10*time.Second, "levels flowing", func(vs VisualizerState) bool {
		return vs.Running && vs.UpdatedAt > 0 &&
			vs.Levels.LeftRMS < 0 && vs.Levels.LeftRMS > -60 &&
			vs.ReferenceDB <= 0 && vs.ReferenceDB > -60
	})
	t.Logf("levels: L=%.1f R=%.1f peak=%.1f ref=%.1f",
		st.Levels.LeftRMS, st.Levels.RightRMS, st.Levels.Peak, st.ReferenceDB)
	waitViz(t, viz, 10*time.Second, "spectrum flowing", func(vs VisualizerState) bool {
		for _, b := range vs.Spectrum {
			if b > 0 {
				return true
			}
		}
		return false
	})
	// Pause through the Service: the picture freezes, the
	// pair stays up (SIGSTOP, not a kill). waitVizStable
	// waits for the pipe to actually drain — a fixed sleep
	// flakes under load.
	if err := s.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	frozen := waitVizStable(t, viz, 5*time.Second)
	time.Sleep(700 * time.Millisecond)
	if got := viz.State().UpdatedAt; got != frozen {
		t.Fatalf("paused: UpdatedAt moved %d -> %d, want frozen", frozen, got)
	}
	if !viz.Running() {
		t.Fatalf("paused: Running = false, want true")
	}
	if err := s.Resume(); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	waitViz(t, viz, 10*time.Second, "levels flowing after resume", func(vs VisualizerState) bool {
		return vs.Running && vs.UpdatedAt > frozen
	})
	// Seek through the Service: the sidecar restarts at the
	// new position and data flows again.
	if err := s.Seek(30); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	waitViz(t, viz, 10*time.Second, "levels flowing after seek", func(vs VisualizerState) bool {
		return vs.Running && vs.UpdatedAt > 0
	})
	// Next song: the track-change hook restarts the pair on
	// song02 (file-loaded → afterFileLoaded).
	if err := s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	waitState(t, s, 10*time.Second, "song02 playing", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Name == "test-song02.mp3" && st.Playing
	})
	waitViz(t, viz, 10*time.Second, "levels flowing on song02", func(vs VisualizerState) bool {
		return vs.Running && vs.UpdatedAt > 0
	})
	// Kill ffmpeg out from under it: the picture must die
	// and say so, while mpv keeps playing.
	if err := exec.Command("pkill", "-f", "showspectrum=s=64x16").Run(); err != nil {
		t.Fatalf("pkill spectrum sidecar: %v", err)
	}
	waitViz(t, viz, 10*time.Second, "sidecar reported dead", func(vs VisualizerState) bool {
		return !vs.Running && vs.Error != ""
	})
	t.Logf("sidecar death reported: %s", viz.State().Error)
	posBefore := s.State().Position
	time.Sleep(1500 * time.Millisecond)
	stNow := s.State()
	if !stNow.Active || !stNow.Playing {
		t.Fatalf("after ffmpeg kill: player state = %+v, want still playing", stNow)
	}
	if stNow.Position <= posBefore {
		t.Fatalf("after ffmpeg kill: position stuck at %v (was %v)", stNow.Position, posBefore)
	}
	t.Logf("music continued after ffmpeg kill: %.1fs -> %.1fs", posBefore, stNow.Position)
	// Stop: no ffmpeg from the pair may survive, and no mpv.
	// Poll briefly — under load the reaping can lag the
	// Stop return by a little.
	s.VisualizerStop()
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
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
	if out, _ := exec.Command("pgrep", "-f", fmt.Sprintf("zydrive-mpv-%d.sock", os.Getpid())).Output(); len(out) > 0 {
		t.Fatalf("mpv still running after Stop: %s", out)
	}
}
