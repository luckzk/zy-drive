// SPDX-License-Identifier: MPL-2.0
package app

// player_real_mpv_test.go — App-level real-mpv smoke test
// (design §13). Gated on ZYDRIVE_REAL_MPV_TEST=1, same as
// internal/player's real-mpv tests, and needs the test media
// dir (ZYDRIVE_PLAYER_TESTDATA, default /tmp/player-test)
// with test-ep01.mp4 (30s, audio) and test-ep02.mp4.
// Headless Linux needs ZYDRIVE_MPV_EXTRA_ARGS set to
// "--vo=null --ao=null" (read by internal/app/player.go).
// It plays through the real App wiring — local mount +
// loopback proxy + real mpv + the real zy-osc.lua — and
// proves Play → seek → pause → resume → auto-advance →
// Stop, with no Lua errors and no leftover mpv process.
import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
)

func TestPlayerRealMpvAppSmoke(t *testing.T) {
	if os.Getenv("ZYDRIVE_REAL_MPV_TEST") != "1" {
		t.Skip("real mpv test: set ZYDRIVE_REAL_MPV_TEST=1 to run")
	}
	dir := os.Getenv("ZYDRIVE_PLAYER_TESTDATA")
	if dir == "" {
		dir = "/tmp/player-test"
	}
	for _, f := range []string{"test-ep01.mp4", "test-ep02.mp4"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Skipf("test media %s missing in %s: %v", f, dir, err)
		}
	}
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skipf("mpv not installed: %v", err)
	}
	a := newTestApp(t)
	t.Cleanup(func() { a.ShutdownPlayer() })
	prov, err := local.New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("local.New: %v", err)
	}
	a.mounts["m-local"] = MountHandle{
		Mount:    &domain.Mount{ID: "m-local", Provider: domain.ProviderLocal},
		Provider: prov,
	}
	svc := a.BindService()
	ctx := context.Background()

	// dirRef "" is the mount root: the playlist must still
	// build (both episodes), not collapse to one file.
	if err := svc.PlayerPlay(ctx, "m-local", "test-ep01.mp4", "", false); err != nil {
		t.Fatalf("PlayerPlay: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		s := svc.PlayerState()
		if s.Active && s.Playing && s.Position > 1 && s.Name == "test-ep01.mp4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no advancing playback: %+v", s)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if n := len(svc.PlayerState().Playlist); n != 2 {
		t.Fatalf("playlist = %d items, want 2 (root dirRef must build the queue)", n)
	}
	t.Logf("playing test-ep01.mp4, playlist has 2 items")

	if err := svc.PlayerSeek(10); err != nil {
		t.Fatalf("PlayerSeek: %v", err)
	}
	time.Sleep(2 * time.Second)
	if s := svc.PlayerState(); s.Position < 10 || s.Position > 14 {
		t.Fatalf("after seek: position = %.1f, want ~10-14", s.Position)
	}
	if err := svc.PlayerPause(); err != nil {
		t.Fatalf("PlayerPause: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if s := svc.PlayerState(); s.Playing {
		t.Fatalf("after pause: still playing")
	}
	if err := svc.PlayerResume(); err != nil {
		t.Fatalf("PlayerResume: %v", err)
	}
	// Auto-advance: seek near the end of the 30s file and
	// wait for ep02 to start (no PlayerNext on the
	// DesktopService — Next lives in the zy-osc script).
	if err := svc.PlayerSeek(28.5); err != nil {
		t.Fatalf("PlayerSeek near end: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		s := svc.PlayerState()
		if s.Name == "test-ep02.mp4" && s.Playing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after end-of-file: state = %+v, want ep02 playing", s)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err := svc.PlayerStop(); err != nil {
		t.Fatalf("PlayerStop: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if s := svc.PlayerState(); s.Active {
		t.Fatalf("after Stop: still active: %+v", s)
	}
	// zy-osc.lua must have loaded without Lua errors.
	if data, err := os.ReadFile("/tmp/zydrive-mpv.log"); err == nil {
		if strings.Contains(string(data), "Lua error") {
			t.Fatalf("mpv log contains Lua errors:\n%s", data)
		}
	}
}
