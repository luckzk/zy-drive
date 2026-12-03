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
	// Video info from real mpv properties.
	vi, err := s.VideoInfo()
	if err != nil {
		t.Fatalf("VideoInfo: %v", err)
	}
	t.Logf("video info: %+v", vi)
	if vi.Resolution != "1280x720" {
		t.Fatalf("VideoInfo.Resolution = %q, want 1280x720", vi.Resolution)
	}
	if vi.VideoCodec == "" || vi.FPS <= 0 {
		t.Fatalf("VideoInfo = %+v, want a codec and fps", vi)
	}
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
	// Screenshot: best effort under --vo=null (headless VO may
	// refuse); record the outcome, do not fail on it.
	if shot, err := s.Screenshot(); err != nil {
		t.Logf("screenshot under --vo=null failed (headless VO?): %v", err)
	} else {
		t.Logf("screenshot: %s", shot)
		_ = os.Remove(shot)
	}
	// Progress: seek to 10s of the 20s file and stop; the row
	// must be written with a real duration (10s is under the
	// 30s resume bar, so PlayerResumeInfo stays nil — the bar
	// itself is covered by the fake-mpv test with a 120s
	// duration).
	if err := s.Seek(10); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
	row, err := loadPlaybackProgress(db.SQL, "m1", "test-ep02.mp4")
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
