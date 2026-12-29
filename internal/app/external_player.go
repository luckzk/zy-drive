// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/player"
	"github.com/luckzk/zy-drive/internal/storage"
)

// external_player.go — play a cloud video in an external player
// (Movist Pro / Infuse / IINA / VLC / QuickTime Player) by
// handing it a loopback Range URL on the preview proxy, the same
// streaming link the built-in mpv player uses. The player pulls
// bytes on demand (seek = a new Range request), so nothing is
// downloaded whole first — unlike the Finder mount (File
// Provider materialises the whole file) and "用其他应用打开"
// (downloads to the preview cache).
//
// Per-player handoff:
//   - Infuse: its official URL scheme
//     infuse://x-callback-url/play?url=…&filename=…&sub=…&position=…
//     (Firecore API docs; Mac supported). The sidecar subtitle
//     and the saved breakpoint ride along.
//   - Movist Pro / IINA / VLC / QuickTime: `open -a <App> <url>`
//     on macOS. Movist Pro (the direct-sale edition) opens
//     network URLs; the App Store edition (plain "Movist") has
//     no network playback and is deliberately NOT detected.
//   - Non-macOS: a vlc binary on PATH, launched with the URL.
//
// The link is an "external" proxy token: hours-long sliding
// renewal, loopback-only, dead when the App exits (the token
// table is in memory). The URL path carries the original file
// name so the player shows a real title and sniffs the format;
// the Content-Type is forced from the extension, never taken
// from whatever the drive reported (octet-stream makes
// QuickTime refuse).
//
// Vault files are refused: streaming decrypted bytes to an
// external process is the same plaintext exposure the preview
// cache ban exists to prevent. The built-in player stays the
// vault path.

// ExternalPlayer is one detected external player, as the
// frontend menu / Settings picker reads it.
type ExternalPlayer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// knownExternalPlayers is the detection table, in menu order.
// app is the macOS bundle base name ("Movist Pro.app").
var knownExternalPlayers = []struct {
	id, name, app string
}{
	{"movist-pro", "Movist Pro", "Movist Pro"},
	{"infuse", "Infuse", "Infuse"},
	{"iina", "IINA", "IINA"},
	{"vlc", "VLC", "VLC"},
	{"quicktime", "QuickTime Player", "QuickTime Player"},
}

// externalPlayerName returns the display name for an ID, or ""
// for an unknown ID.
func externalPlayerName(id string) string {
	for _, k := range knownExternalPlayers {
		if k.id == id {
			return k.name
		}
	}
	return ""
}

// validDefaultPlayer reports whether a Settings default-player
// value is acceptable: "" (built-in mpv) or a known player ID.
// Whether that player is currently installed is a runtime
// question (the frontend falls back with a Toast), not a
// settings validity question.
func validDefaultPlayer(id string) bool {
	return id == "" || externalPlayerName(id) != ""
}

// quickTimeExts are the extensions QuickTime Player can open.
// Anything else never gets a QuickTime menu entry, and a
// QuickTime default falls back to the built-in player.
var quickTimeExts = map[string]bool{".mp4": true, ".mov": true, ".m4v": true}

func quickTimeCanPlay(name string) bool {
	return quickTimeExts[strings.ToLower(path.Ext(name))]
}

// ListExternalPlayers returns the external players detected on
// this machine, in menu order. Empty means none — the frontend
// then shows no external entry at all.
func (a *App) ListExternalPlayers() []ExternalPlayer {
	if a.extPlayersDetect != nil {
		return a.extPlayersDetect()
	}
	return detectExternalPlayers()
}

// detectExternalPlayers is the real detection: macOS app-bundle
// lookup, elsewhere a vlc binary on PATH.
func detectExternalPlayers() []ExternalPlayer {
	home, _ := os.UserHomeDir()
	dirs := []string{"/Applications", "/System/Applications"}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	return detectExternalPlayersIn(runtime.GOOS, dirs,
		func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.IsDir()
		},
		exec.LookPath)
}

// detectExternalPlayersIn is the injectable core of detection
// (unit tests pass a fake filesystem / PATH).
func detectExternalPlayersIn(goos string, appDirs []string, isDir func(string) bool, lookPath func(string) (string, error)) []ExternalPlayer {
	out := []ExternalPlayer{}
	if goos == "darwin" {
		for _, k := range knownExternalPlayers {
			for _, d := range appDirs {
				if isDir(filepath.Join(d, k.app+".app")) {
					out = append(out, ExternalPlayer{ID: k.id, Name: k.name})
					break
				}
			}
		}
		return out
	}
	// Windows / Linux fallback: VLC on PATH is the one player
	// with a stable CLI that takes a URL.
	if _, err := lookPath("vlc"); err == nil {
		out = append(out, ExternalPlayer{ID: "vlc", Name: "VLC"})
	}
	return out
}

// launchCommand builds the OS command that hands target (a
// loopback http URL, or the infuse:// scheme URL) to a player.
// wait=true means the launcher itself returns promptly (macOS
// `open`) and its exit code is meaningful; wait=false means the
// player process itself is started and must not be waited on.
func launchCommand(goos, playerID, target string) (name string, args []string, wait bool) {
	if goos == "darwin" {
		if playerID == "infuse" {
			// The scheme URL is the handoff; `open -a Infuse
			// infuse://…` would treat it as a file argument.
			return "open", []string{target}, true
		}
		app := ""
		for _, k := range knownExternalPlayers {
			if k.id == playerID {
				app = k.app
			}
		}
		return "open", []string{"-a", app, target}, true
	}
	// Non-macOS: only VLC is detected (see detection).
	return "vlc", []string{target}, false
}

// launchExternalPlayer is the real launcher.
func launchExternalPlayer(playerID, target string) error {
	name, args, wait := launchCommand(runtime.GOOS, playerID, target)
	if wait {
		ctx, cancel := context.WithTimeout(context.Background(), openLaunchTimeout)
		defer cancel()
		return exec.CommandContext(ctx, name, args...).Run()
	}
	return exec.Command(name, args...).Start()
}

// OpenInExternalPlayer streams one cloud video in the named
// external player and returns the player's display name (for
// the frontend Toast). dirRef is the containing directory's
// ref (for the Infuse sidecar-subtitle lookup; "" is the mount
// root, like everywhere else).
// Every failure is a plain-language sentence naming the drive
// or the player — never an internal ID, never the token URL.
func (a *App) OpenInExternalPlayer(ctx context.Context, mountID, ref, dirRef, playerID string) (string, error) {
	playerName := externalPlayerName(playerID)
	if playerName == "" {
		return "", fmt.Errorf("app: 不认识这个播放器，请重新选一次")
	}
	if isVaultMountID(mountID) {
		return "", fmt.Errorf("app: 保险库文件不能用外部播放器打开，请用内置播放器播放")
	}
	installed := false
	for _, p := range a.ListExternalPlayers() {
		if p.ID == playerID {
			installed = true
			break
		}
	}
	if !installed {
		return "", fmt.Errorf("app: 没有找到 %s，它可能没装或已被移走，请换一个播放器", playerName)
	}
	h, ok := a.Mount(mountID)
	if !ok {
		return "", errUnknownMount
	}
	driveName := mountDisplayName(h.Mount)
	st, err := h.Provider.Stat(ctx, ref)
	if err != nil {
		log.Printf("external-player: stat mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return "", fmt.Errorf("app: %s", humanCloudError("打开"+driveName+"里的文件", providerKindOf(a, mountID), err))
	}
	if st.IsDir {
		return "", fmt.Errorf("app: 文件夹不能播放，请先打开它")
	}
	if st.Size <= 0 {
		return "", fmt.Errorf("app: 文件大小未知，无法播放")
	}
	if playerID == "quicktime" && !quickTimeCanPlay(st.Name) {
		return "", fmt.Errorf("app: QuickTime Player 打不开这种格式，请换一个播放器")
	}
	mintStarted := time.Now()
	streamURL, streamTok, err := a.mintExternalURL(h, ref, st.Name, st.Size)
	if err != nil {
		return "", err
	}
	// [ext-play] open line: everything needed to read the
	// request lines that follow. Never the URL/token. The sync
	// speed limit is logged for diagnosis even though playback
	// no longer shares it (v0.73.25).
	syncLimitKBps := -1
	if s, serr := a.GetSettings(); serr == nil {
		syncLimitKBps = s.SyncSpeedLimitKBps
	}
	log.Printf("[ext-play] open player=%s drive=%q name=%q size=%d ext=%s syncLimitKBps=%d mint=%s",
		playerID, driveName, st.Name, st.Size,
		strings.TrimPrefix(strings.ToLower(path.Ext(st.Name)), "."),
		syncLimitKBps, time.Since(mintStarted).Round(time.Millisecond))
	// Warm the provider's download path (OneDrive Graph item +
	// CDN) while the player is still launching, so its first
	// Range probe does not pay the whole cold-open cost.
	go prewarmExternal(h, ref, st.Size)
	target := streamURL
	subTok := ""
	if playerID == "infuse" {
		target, subTok = a.infusePlayURL(ctx, mountID, ref, dirRef, st.Name, streamURL)
	}
	launch := a.extPlayerLaunch
	if launch == nil {
		launch = launchExternalPlayer
	}
	if err := launch(playerID, target); err != nil {
		// The player never got the link: revoke it (and the
		// Infuse subtitle link beside it) instead of leaving
		// live stream tokens (and a phantom "external
		// playback" in the exit summary) behind.
		a.previewProxy().revoke(streamTok)
		if subTok != "" {
			a.previewProxy().revoke(subTok)
		}
		// Never log target: it carries the stream token.
		log.Printf("external-player: launch %s for mount=%s ref=%s: %v", playerID, mountID, logRef(mountID, ref), err)
		return "", fmt.Errorf("app: 用 %s 打开失败，请确认它能正常打开后再试", playerName)
	}
	return playerName, nil
}

// mintExternalURL mints one external token and returns the
// loopback URL /preview/<token>/<filename> plus the token
// itself, so a failed launch can revoke it.
func (a *App) mintExternalURL(h MountHandle, ref, name string, size int64) (string, string, error) {
	// External playback is not sync traffic: nil limiter, see PreviewURL.
	tok, err := a.previewProxy().mintExternal(h.Provider, nil, ref, size, previewMime(name))
	if err != nil {
		log.Printf("external-player: mint failed: %v", err)
		return "", "", fmt.Errorf("app: 播放链接生成失败，请重试")
	}
	base, err := a.playbackLoopbackBase()
	if err != nil {
		a.previewProxy().revoke(tok)
		return "", "", fmt.Errorf("app: 播放服务本机端口启动失败，请重试")
	}
	return base + "/preview/" + tok + "/" + url.PathEscape(name), tok, nil
}

// infusePlayURL builds the infuse:// handoff: stream URL,
// filename, the same-stem sidecar subtitle (if any) as its own
// external link, and the saved breakpoint position (if any).
// Subtitle / position failures never block playback — they just
// don't ride along. The subtitle token rides back so a failed
// launch can revoke it with the stream token.
func (a *App) infusePlayURL(ctx context.Context, mountID, ref, dirRef, name, streamURL string) (string, string) {
	var b strings.Builder
	b.WriteString("infuse://x-callback-url/play?url=")
	b.WriteString(url.QueryEscape(streamURL))
	b.WriteString("&filename=")
	b.WriteString(url.QueryEscape(name))
	// Subtitle lookup (a directory listing) and the resume
	// position are independent: fetch both at once instead
	// of serially delaying the launch.
	type subResult struct{ url, tok string }
	subCh := make(chan subResult, 1)
	go func() {
		u, tok := a.infuseSubtitleURL(ctx, mountID, dirRef, name)
		subCh <- subResult{u, tok}
	}()
	info, infoErr := a.player().ResumeInfo(ctx, mountID, ref)
	sub := <-subCh
	subURL, subTok := sub.url, sub.tok
	if subURL != "" {
		b.WriteString("&sub=")
		b.WriteString(url.QueryEscape(subURL))
	}
	// Infuse documents position as integer seconds; a float
	// may be ignored (plays from the start).
	if infoErr == nil && info != nil && info.Position >= 1 {
		b.WriteString("&position=")
		b.WriteString(strconv.FormatInt(int64(info.Position), 10))
	}
	return b.String(), subTok
}

// infuseSubtitleURL finds the same-stem sidecar subtitle in the
// containing directory (the built-in player's candidate rule,
// player.SubtitleCandidates) and mints an external link for it.
// "" means no subtitle rides along. The token is returned so
// the caller can revoke it if the launch fails.
func (a *App) infuseSubtitleURL(ctx context.Context, mountID, dirRef, videoName string) (string, string) {
	nodes, err := a.Browse(ctx, mountID, dirRef)
	if err != nil {
		log.Printf("external-player: subtitle listing mount=%s: %v", mountID, err)
		return "", ""
	}
	entries := make([]player.DirEntry, 0, len(nodes))
	for _, n := range nodes {
		entries = append(entries, player.DirEntry{Name: n.Name, Ref: n.Ref, IsDir: n.IsDir, Size: n.Size})
	}
	cands := player.SubtitleCandidates(videoName, entries)
	if len(cands) == 0 {
		return "", ""
	}
	// Prefer text subtitles Infuse renders best; listing order
	// breaks ties within a rank.
	rank := func(name string) int {
		switch strings.ToLower(path.Ext(name)) {
		case ".srt":
			return 0
		case ".ass", ".ssa":
			return 1
		case ".vtt":
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return rank(cands[i].Name) < rank(cands[j].Name) })
	sub := cands[0]
	h, ok := a.Mount(mountID)
	if !ok || sub.Size <= 0 {
		return "", ""
	}
	u, tok, err := a.mintExternalURL(h, sub.Ref, sub.Name, sub.Size)
	if err != nil {
		return "", ""
	}
	return u, tok
}

// prewarmExternal opens (and immediately closes) a 1-byte head
// and tail ranged read. Head warms metadata/download-URL caches;
// tail covers moov-at-end files players probe first. Failures
// only log — playback itself will surface any real error.
func prewarmExternal(h MountHandle, ref string, size int64) {
	rr, ok := h.Provider.(storage.RangedReader)
	if !ok || size <= 0 {
		return
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(storage.WithExternalPlayback(context.Background()), 60*time.Second)
	defer cancel()
	// Head and tail probes are independent ranged reads:
	// run both at once (serially they doubled the wait
	// before the player even started).
	offsets := []int64{0, size - 1}
	errs := make([]error, len(offsets))
	panicErrs := parallelDo(ctx, len(offsets), len(offsets), func(i int) {
		rc, err := rr.OpenReadRange(ctx, ref, offsets[i], 1)
		if err != nil {
			errs[i] = err
			return
		}
		_ = rc.Close()
	})
	for i, err := range panicErrs {
		if err != nil && errs[i] == nil {
			errs[i] = err
		}
	}
	for i, err := range errs {
		if err != nil {
			log.Printf("[ext-play] prewarm offset=%d failed after %s: %v", offsets[i], time.Since(started).Round(time.Millisecond), err)
			return
		}
	}
	log.Printf("[ext-play] prewarm done in %s", time.Since(started).Round(time.Millisecond))
}
