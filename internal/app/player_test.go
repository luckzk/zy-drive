// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// player_test.go — the App-side player wiring (v0.60.0):
// PlaybackURL always goes through the proxy, the loopback
// HTTP server serves the same tokens to the external mpv
// process, revoke works, and the PlayerMpvStatus bind shape
// is the { installed, path?, version? } struct the frontend
// reads.

// TestPlaybackURLAlwaysProxy mints a playback URL for a file
// whose provider HAS a direct URL (memProvider has none, so
// use the proxy assertion on the URL shape + the served
// bytes): the URL is a preview-scheme token URL, and the same
// token streams over the loopback HTTP server.
func TestPlaybackURLAlwaysProxy(t *testing.T) {
	a := newTestApp(t)
	prov := newMemProvider()
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	a.mounts["m1"] = MountHandle{
		Mount:    &domain.Mount{ID: "m1", Provider: domain.ProviderLocal},
		Provider: prov,
	}
	ctx := context.Background()
	url, tok, err := a.PlaybackURL(ctx, "m1", "movie.mp4")
	if err != nil {
		t.Fatalf("PlaybackURL: %v", err)
	}
	if !strings.HasPrefix(url, previewSchemeBase) {
		t.Fatalf("PlaybackURL = %q, want the %q prefix (always proxy, never direct)", url, previewSchemeBase)
	}
	if tok == "" || !strings.HasSuffix(url, tok) {
		t.Fatalf("PlaybackURL = %q token %q, want the token at the end of the URL", url, tok)
	}
	// The loopback HTTP form serves the same token.
	httpURL, err := a.playbackHTTPURL(url)
	if err != nil {
		t.Fatalf("playbackHTTPURL: %v", err)
	}
	if !strings.HasPrefix(httpURL, "http://127.0.0.1:") {
		t.Fatalf("playbackHTTPURL = %q, want a loopback http URL", httpURL)
	}
	resp, err := http.Get(httpURL)
	if err != nil {
		t.Fatalf("GET loopback: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET loopback: status = %d, want 200", resp.StatusCode)
	}
	if string(body) != "0123456789" {
		t.Fatalf("GET loopback body = %q, want the file bytes", body)
	}
	// Revoke: the next request is 410.
	a.RevokePlaybackToken(tok)
	resp2, err := http.Get(httpURL)
	if err != nil {
		t.Fatalf("GET after revoke: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusGone {
		t.Fatalf("GET after revoke: status = %d, want 410", resp2.StatusCode)
	}
	// The loopback base is stable across calls (one server).
	base2, err := a.playbackLoopbackBase()
	if err != nil {
		t.Fatalf("playbackLoopbackBase: %v", err)
	}
	if !strings.HasPrefix(httpURL, base2) {
		t.Fatalf("second playbackLoopbackBase = %q, want the same server as %q", base2, httpURL)
	}
}

// TestShutdownPlayerClosesLoopback: the loopback HTTP server
// mpv fetches preview URLs from must be gone after
// ShutdownPlayer — no listener left behind when ZyDrive quits.
// A second ShutdownPlayer is safe (the desktop calls it once,
// but it must never panic on a repeat).
func TestShutdownPlayerClosesLoopback(t *testing.T) {
	a := newTestApp(t)
	base, err := a.playbackLoopbackBase()
	if err != nil {
		t.Fatalf("playbackLoopbackBase: %v", err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	// Any answer proves the server is up (unknown token: the
	// proxy refuses it, but it answers).
	resp, err := client.Get(base + "/preview/no-such-token")
	if err != nil {
		t.Fatalf("GET loopback before shutdown: %v", err)
	}
	_ = resp.Body.Close()
	a.ShutdownPlayer()
	a.ShutdownPlayer()
	if _, err := client.Get(base + "/preview/no-such-token"); err == nil {
		t.Fatalf("loopback server still answering after ShutdownPlayer")
	}
}

// TestPlayerSettingsRoundTrip covers the two new settings keys.
func TestPlayerSettingsRoundTrip(t *testing.T) {
	a := newTestApp(t)
	s, err := a.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if s.MpvPath != "" || s.PlayerBuiltinOSC {
		t.Fatalf("defaults = %+v, want empty path + builtin OSC off", s)
	}
	s.MpvPath = "/usr/bin/mpv"
	s.PlayerBuiltinOSC = true
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	s2, err := a.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings after save: %v", err)
	}
	if s2.MpvPath != "/usr/bin/mpv" || !s2.PlayerBuiltinOSC {
		t.Fatalf("after save = %+v, want path /usr/bin/mpv + builtin OSC on", s2)
	}
}

// TestPlayerAudioBinds covers the three music-player (M1)
// bindings: PlayerPlayAudio, PlayerLyrics, MoveInPlaylist.
// The substantive behaviour is covered in internal/player;
// here the bind shape is proved: no session means empty
// lyrics (never an error, never invented lines), a move with
// nothing playing is an honest error, and PlayAudio for a
// missing file fails before mpv is involved.
func TestPlayerAudioBinds(t *testing.T) {
	a := newTestApp(t)
	svc := a.BindService()
	ctx := context.Background()

	if got := svc.PlayerState().Kind; got != "" {
		t.Fatalf("PlayerState().Kind = %q with no session, want empty", got)
	}
	lines, err := svc.PlayerLyrics(ctx, "m1", "song01.mp3")
	if err != nil {
		t.Fatalf("PlayerLyrics with no session: %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("PlayerLyrics with no session = %d lines, want 0", len(lines))
	}
	if err := svc.PlayerMoveInPlaylist(0, 1); err == nil {
		t.Fatalf("PlayerMoveInPlaylist with no session should fail")
	}
	// The ten follow-up wrappers (M1联调 + 待播清空): every one
	// must exist on DesktopService and fail honestly with no
	// session — never panic, never pretend.
	for name, call := range map[string]func() error{
		"PlayerNext":               svc.PlayerNext,
		"PlayerPrev":               svc.PlayerPrev,
		"PlayerPlayIndex":          func() error { return svc.PlayerPlayIndex(0) },
		"PlayerShuffle":            func() error { return svc.PlayerShuffle(true) },
		"PlayerRemoveFromPlaylist": func() error { return svc.PlayerRemoveFromPlaylist(0) },
		"PlayerClearPlaylist":      svc.PlayerClearPlaylist,
		"PlayerSetLoop":            func() error { return svc.PlayerSetLoop("all") },
		"PlayerSetVolume":          func() error { return svc.PlayerSetVolume(50) },
		"PlayerSetMuted":           func() error { return svc.PlayerSetMuted(true) },
		"PlayerSetAudioDevice":     func() error { return svc.PlayerSetAudioDevice("auto") },
	} {
		if err := call(); err == nil {
			t.Fatalf("%s with no session should fail", name)
		}
	}
	if err := svc.PlayerPlayAudio(ctx, "m1", "no-such-song.mp3", "dir1", false); err == nil {
		t.Fatalf("PlayerPlayAudio(missing file) should fail")
	} else if !strings.Contains(err.Error(), "找不到") && !strings.Contains(err.Error(), "未安装 mpv") {
		// On a machine without mpv the missing-player error
		// legitimately fires before the file lookup; either
		// honest failure proves the bind shape.
		t.Fatalf("PlayerPlayAudio(missing file) error = %q, want it to say the file is missing (or mpv is not installed)", err)
	}
}

// TestPlayerMpvStatusBindShape proves the bind method returns
// the struct the frontend reads ({ installed, path?,
// version? }) — not a multi-value return, which the RPC layer
// cannot encode.
func TestPlayerMpvStatusBindShape(t *testing.T) {
	a := newTestApp(t)
	svc := a.BindService()
	st := svc.PlayerMpvStatus()
	if st.Installed {
		if st.Path == "" || st.Version == "" {
			t.Fatalf("PlayerMpvStatus = %+v: installed but path/version empty", st)
		}
	}
	// PlayerState works with no session: inactive, and it
	// reports the same mpv-installed bit.
	state := svc.PlayerState()
	if state.Active {
		t.Fatalf("PlayerState with no session: Active = true")
	}
	if state.MpvInstalled != st.Installed {
		t.Fatalf("PlayerState.MpvInstalled = %v, PlayerMpvStatus.Installed = %v", state.MpvInstalled, st.Installed)
	}
	// ShutdownPlayer is safe when the player was never used.
	a.ShutdownPlayer()
}
