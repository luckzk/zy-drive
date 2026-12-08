// SPDX-License-Identifier: MPL-2.0
package player

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// mpv.go — mpv discovery, version check and spawn arguments
// (design §3.1/§3.2).

// minMpvVersion is the lowest supported mpv (2023-01; every IPC
// capability used here predates it).
const minMpvMajor, minMpvMinor = 0, 36

// mpvSearchPaths are the Homebrew locations checked after PATH.
var mpvSearchPaths = []string{
	"/opt/homebrew/bin/mpv",
	"/usr/local/bin/mpv",
}

// findMpv locates the mpv binary: an explicit configured path
// first, then PATH, then the Homebrew locations.
func findMpv(customPath string) (string, error) {
	if strings.TrimSpace(customPath) != "" {
		p := strings.TrimSpace(customPath)
		if fi, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("mpv 路径 %q 不存在：%v", p, err)
		} else if fi.IsDir() {
			return "", fmt.Errorf("mpv 路径 %q 是一个文件夹，不是 mpv 程序", p)
		}
		return p, nil
	}
	if p, err := exec.LookPath("mpv"); err == nil {
		return p, nil
	}
	for _, p := range mpvSearchPaths {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("找不到 mpv")
}

// mpvVersionRe parses the first line of `mpv --version`,
// e.g. "mpv 0.40.0 Copyright ..." or, since 0.42, "mpv v0.42.0 Copyright ..."
// (the v prefix made detection report a working mpv as not installed).
var mpvVersionRe = regexp.MustCompile(`(?m)^mpv v?(\d+)\.(\d+)(?:\.(\d+))?`)

func parseMpvVersion(out string) (major, minor int, full string, err error) {
	m := mpvVersionRe.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, "", fmt.Errorf("解析不出 mpv 版本号：%q", firstLine(out))
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	full = fmt.Sprintf("%d.%d", major, minor)
	if m[3] != "" {
		full += "." + m[3]
	}
	return major, minor, full, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// mpvVersion runs `mpv --version` and returns the parsed version
// ("0.40.0"). An error means mpv cannot be run at all.
func mpvVersion(path string) (string, error) {
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("运行 %s --version 失败：%v", path, err)
	}
	_, _, full, err := parseMpvVersion(string(out))
	if err != nil {
		return "", err
	}
	return full, nil
}

// mpvVersionOK reports whether a parsed "major.minor[.patch]"
// version meets the minimum.
func mpvVersionOK(full string) bool {
	parts := strings.SplitN(full, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return major > minMpvMajor || (major == minMpvMajor && minor >= minMpvMinor)
}

// screenshotDir is where mpv screenshots land.
func screenshotDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("找不到用户主目录：%v", err)
	}
	dir := filepath.Join(home, "Pictures", "ZyDrive")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建截图目录失败：%v", err)
	}
	return dir, nil
}

// spawnArgs builds the mpv command line (design §3.2): IPC
// socket, idle mode, no bundled OSC (the ZyDrive Lua script
// draws the bar instead, unless UseBuiltinOSC), no subtitle
// auto-load (ZyDrive sub-adds sidecars explicitly), hardware
// decoding, bounded demuxer cache, volume up to 130%, the
// screenshot directory and the resume position for the script.
// extraArgs (test hooks such as --vo=null --ao=null) go after
// the built-in flags; the media URL is last.
//
// audio=true builds the music-player line (design §3.2, M1):
// no video output, no OSC script, no video-only flags. Option
// names and defaults below were verified 2026-12-03 against
// mpv 0.37.0 on this VM with `mpv --list-options` (note:
// `--show-options` does not exist in 0.37 — `--list-options`
// is the way to check):
//   - gapless-audio: choices no/yes/weak, default weak —
//     yes is passed so albums play without gaps.
//   - replaygain: choices no/track/album, default no —
//     the setting (Settings → 播放器 → 音量归一，M2:
//     "track" | "album" | "off") is read at spawn time
//     and mapped here (off → no); it applies to the next
//     playback, not the running session — the flag is baked
//     into the per-session command line, mpv has no live
//     replaygain switch.
//   - input-media-keys: flag, default yes — passed
//     explicitly so media keys reach mpv even when a user
//     config turns them off. (M2 verified: the flag is in
//     the audio branch's args, not just documented — see
//     TestSpawnArgsAudio. Whether macOS actually delivers
//     the keys to mpv can only be checked on a real Mac;
//     that check is on the Mac verification list.)
//   - audio-display: choices no/embedded-first/
//     external-first, default embedded-first — no is passed:
//     embedded cover art must not become a video track.
//   - force-window: choices no/yes/immediate, default no —
//     no is passed explicitly: audio has no window at all.
//   - vo: default is auto — null is passed: no video output.
func spawnArgs(sockPath, oscPath, title string, resumeSec float64, useBuiltinOSC bool, audio bool, replayGain string, extraArgs []string, mediaURL string) ([]string, error) {
	args := []string{
		"--input-ipc-server=" + sockPath,
		"--idle=yes",
		"--title=" + title,
		"--cache=yes",
		"--demuxer-max-bytes=200M",
		"--demuxer-readahead-secs=60",
		"--volume-max=130",
	}
	if audio {
		args = append(args,
			"--vo=null",
			"--audio-display=no",
			"--force-window=no",
			"--osc=no",
			"--gapless-audio=yes",
			"--replaygain="+normalizeReplayGain(replayGain),
			"--input-media-keys=yes",
		)
		// No --script (zy-osc is video-only), no --hwdec /
		// --sub-auto / --screenshot-directory (video-only),
		// and no --script-opts resume (the script reads it;
		// the resume seek still happens via pendingResume
		// in playAt).
	} else {
		shotDir, err := screenshotDir()
		if err != nil {
			return nil, err
		}
		args = append(args,
			"--sub-auto=no",
			"--hwdec=auto",
			"--screenshot-directory="+shotDir,
		)
		if useBuiltinOSC {
			args = append(args, "--osc=yes")
		} else {
			args = append(args, "--osc=no", "--script="+oscPath)
		}
		if resumeSec > 0 {
			args = append(args, fmt.Sprintf("--script-opts=zydrive-resume=%g", resumeSec))
		}
	}
	args = append(args, extraArgs...)
	args = append(args, mediaURL)
	return args, nil
}

// normalizeReplayGain maps the settings value to mpv's
// --replaygain choice: "track" | "album" | "off" →
// "track" | "album" | "no". Anything else (including "") is
// the default "track".
func normalizeReplayGain(v string) string {
	switch strings.TrimSpace(v) {
	case "album":
		return "album"
	case "off":
		return "no"
	default:
		return "track"
	}
}
