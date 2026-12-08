// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/player"
)

// player.go — the built-in player wiring (v0.60.0, design
// docs/mpv-player-design.md): the App-side half. The player
// service itself lives in internal/player and never imports
// this package; this file is the only bridge.
//
// Why a loopback HTTP server: PlaybackURL mints
// zydrive-preview:// token URLs, a scheme registered inside
// the mygo webview (cmd/desktop/mygo.go) — mpv runs as an
// external process and cannot resolve it. So the App also
// serves the SAME preview proxy (same tokens, same sliding
// renewal, same Range handling) on a loopback TCP port, and
// the PlaybackURL callback handed to the player translates the
// scheme URL to http://127.0.0.1:<port>/preview/<token>.
// The listener is loopback-only, ephemeral-port, started
// lazily on first playback; it lives as long as the App.

// player returns the App's player service, creating it on
// first use. Every Deps callback is an existing App capability.
func (a *App) player() *player.Service {
	a.playerMu.Lock()
	defer a.playerMu.Unlock()
	if a.playerSvc != nil {
		return a.playerSvc
	}
	svc := player.NewWithOptions(player.Deps{
		DB: a.playerDB(),
		PlaybackURL: func(ctx context.Context, mountID, ref string) (string, string, error) {
			url, tok, err := a.PlaybackURL(ctx, mountID, ref)
			if err != nil {
				return "", "", err
			}
			httpURL, err := a.playbackHTTPURL(url)
			if err != nil {
				return "", "", err
			}
			return httpURL, tok, nil
		},
		PlaybackURLSized: func(ctx context.Context, mountID, ref, name string, size int64) (string, string, error) {
			url, tok, err := a.PlaybackURLWithSize(mountID, ref, name, size)
			if err != nil {
				return "", "", err
			}
			httpURL, err := a.playbackHTTPURL(url)
			if err != nil {
				return "", "", err
			}
			return httpURL, tok, nil
		},
		RevokeToken: a.RevokePlaybackToken,
		Browse: func(ctx context.Context, mountID, ref string) ([]player.DirEntry, error) {
			nodes, err := a.Browse(ctx, mountID, ref)
			if err != nil {
				return nil, err
			}
			out := make([]player.DirEntry, 0, len(nodes))
			for _, n := range nodes {
				out = append(out, player.DirEntry{
					Name: n.Name, Ref: n.Ref, IsDir: n.IsDir,
					Size: n.Size, ModTime: n.ModTime,
				})
			}
			return out, nil
		},
		// ListDir is the live provider listing (not the
		// browse cache): WatchList validates a whole folder
		// of continue-watching rows with one listing
		// (v0.72.5), and a stale cache must not resurrect a
		// deleted file or hide a replaced one.
		ListDir: func(ctx context.Context, mountID, ref string) ([]player.DirEntry, error) {
			p, err := a.ProviderFor(mountID)
			if err != nil {
				return nil, err
			}
			nodes, err := p.List(ctx, ref)
			if err != nil {
				return nil, err
			}
			out := make([]player.DirEntry, 0, len(nodes))
			for _, n := range nodes {
				out = append(out, player.DirEntry{
					Name: n.Name, Ref: n.Ref, IsDir: n.IsDir,
					Size: n.Size, ModTime: n.ModTime,
				})
			}
			return out, nil
		},
		Stat: func(ctx context.Context, mountID, ref string) (int64, time.Time, string, error) {
			p, err := a.ProviderFor(mountID)
			if err != nil {
				return 0, time.Time{}, "", err
			}
			st, err := p.Stat(ctx, ref)
			if err != nil {
				return 0, time.Time{}, "", err
			}
			return st.Size, st.ModTime, st.Name, nil
		},
		OpenRead: func(ctx context.Context, mountID, ref string) (io.ReadCloser, error) {
			p, err := a.ProviderFor(mountID)
			if err != nil {
				return nil, err
			}
			return p.OpenRead(ctx, ref)
		},
		// Subtitles go through the preview cache (2 GB LRU,
		// size+mtime reuse): a sidecar downloaded once is
		// reused across sessions until the remote changes.
		DownloadSubtitle: func(ctx context.Context, mountID, ref string) (string, error) {
			return a.previewCacheEnsure(ctx, mountID, ref)
		},
		MpvPath: func() string {
			s, err := a.GetSettings()
			if err != nil {
				return ""
			}
			return s.MpvPath
		},
		ReplayGain: func() string {
			s, err := a.GetSettings()
			if err != nil {
				return "track"
			}
			return s.PlayerReplayGain
		},
		UseBuiltinOSC: func() bool {
			s, err := a.GetSettings()
			if err != nil {
				return false
			}
			return s.PlayerBuiltinOSC
		},
		Logf:          log.Printf,
		LocalRefCodec: a.playerLocalRefCodec(),
	}, player.Options{ExtraArgs: mpvExtraArgsFromEnv()})
	// Prime the mpv cache once, so PlayerState().MpvInstalled
	// is right from the first poll without spawning
	// `mpv --version` on every State call.
	_ = svc.MpvStatus()
	a.playerSvc = svc
	return svc
}

// mpvExtraArgsFromEnv reads ZYDRIVE_MPV_EXTRA_ARGS (space
// separated, e.g. "--vo=null --ao=null"): a debug/test hook so
// a headless Linux VM can spawn a real mpv without a display.
// Unset in production, where it changes nothing.
func mpvExtraArgsFromEnv() []string {
	v := os.Getenv("ZYDRIVE_MPV_EXTRA_ARGS")
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return strings.Fields(v)
}

// playerDB returns the raw *sql.DB for the player service
// (playback_progress rows), or nil when the App has no DB.
func (a *App) playerDB() *sql.DB {
	if a.DB == nil {
		return nil
	}
	return a.DB.SQL
}

// ShutdownPlayer stops mpv if it is playing. Called from
// cmd/desktop after the window loop returns: no orphan mpv may
// keep playing after ZyDrive quits. Safe to call when the
// player was never used.
func (a *App) ShutdownPlayer() {
	a.playerMu.Lock()
	svc := a.playerSvc
	a.playerMu.Unlock()
	if svc != nil {
		svc.Shutdown()
	}
	// The loopback server lives as long as the App; close it
	// on the way out so the port is released promptly.
	a.ploopMu.Lock()
	srv := a.ploopServer
	a.ploopServer = nil
	a.ploopAddr = ""
	a.ploopMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// playbackLoopbackBase returns the base URL of the loopback
// HTTP server serving the preview proxy for mpv, starting it
// on first use (loopback-only, ephemeral port).
func (a *App) playbackLoopbackBase() (string, error) {
	a.ploopMu.Lock()
	defer a.ploopMu.Unlock()
	if a.ploopAddr != "" {
		return "http://" + a.ploopAddr, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("app: 播放服务本机端口启动失败：%v", err)
	}
	a.ploopAddr = ln.Addr().String()
	srv := &http.Server{Handler: a.previewProxy()}
	a.ploopServer = srv
	go func() {
		// Serve returns ErrServerClosed only on Close; the
		// server lives as long as the App, so any other error
		// is logged and the port is forgotten.
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("playback: loopback server ended: %v", err)
		}
	}()
	return "http://" + a.ploopAddr, nil
}

// playbackHTTPURL translates a preview-scheme token URL
// (zydrive-preview://localhost/preview/<token>) into the
// loopback HTTP URL mpv can fetch.
func (a *App) playbackHTTPURL(schemeURL string) (string, error) {
	tok := strings.TrimPrefix(schemeURL, previewSchemeBase)
	if tok == schemeURL || tok == "" {
		return "", fmt.Errorf("app: 不是播放链接：%s", schemeURL)
	}
	base, err := a.playbackLoopbackBase()
	if err != nil {
		return "", err
	}
	return base + "/preview/" + tok, nil
}
