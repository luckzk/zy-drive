// SPDX-License-Identifier: MPL-2.0
package player

import (
	"context"
	"path"
	"strings"
)

// subtitles.go — external (sidecar) subtitles (design §6).
//
// mpv cannot see the remote directory, so ZyDrive lists it: a
// file whose name stem matches the video's (extension stripped)
// and whose extension is a subtitle extension is downloaded
// through the preview cache and handed to mpv with sub-add, so
// it shows up in track-list next to the embedded tracks.

// subtitleExts are the sidecar extensions looked for.
var subtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true,
	".sub": true, ".sup": true, ".smi": true, ".mks": true,
}

// subtitleMaxSize is the per-file cap: PGS .sup files can be
// huge; anything over 50 MB is skipped (design §6).
const subtitleMaxSize = 50 * 1024 * 1024

// videoExts are the extensions that make the playlist (design
// §9; same set as frontend previewShared.ts VIDEO_EXT +
// VIDEO_UNPLAYABLE_EXT).
var videoExts = map[string]bool{
	".mp4": true, ".webm": true, ".mov": true, ".m4v": true,
	".mkv": true, ".avi": true, ".wmv": true, ".flv": true,
	".rmvb": true, ".rm": true,
}

// isVideoFile reports whether a file name is a playable video.
func isVideoFile(name string) bool {
	return videoExts[strings.ToLower(path.Ext(name))]
}

// SubtitleCandidates returns the sidecar subtitle entries for
// one video, from a directory listing: same stem as the video,
// subtitle extension, under the size cap. Directories never
// match. Exported so the external-player handoff (Infuse sub=)
// uses the exact same rule as the built-in player.
func SubtitleCandidates(videoName string, entries []DirEntry) []DirEntry {
	stem := strings.TrimSuffix(videoName, path.Ext(videoName))
	var out []DirEntry
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		ext := strings.ToLower(path.Ext(e.Name))
		if !subtitleExts[ext] {
			continue
		}
		if strings.TrimSuffix(e.Name, path.Ext(e.Name)) != stem {
			continue
		}
		if e.Size > subtitleMaxSize {
			continue
		}
		out = append(out, e)
	}
	return out
}

// loadSubtitles downloads the sidecar subtitles for the current
// file and sub-adds them to mpv. It runs in its own goroutine
// after file-loaded; gen guards against a file change mid-load
// (a sub-add for a stale file would pollute the new file's
// track list). Errors are logged, never fatal: a missing
// subtitle must not break playback.
func (s *Service) loadSubtitles(ctx context.Context, mountID, dirRef, videoName string, gen uint64) {
	if s.deps.DownloadSubtitle == nil || s.deps.Browse == nil {
		return
	}
	entries, err := s.deps.Browse(ctx, mountID, dirRef)
	if err != nil {
		s.logf("player: 字幕列表失败 %s: %v", dirRef, err)
		return
	}
	for _, sub := range SubtitleCandidates(videoName, entries) {
		if !s.sameGen(gen) {
			return
		}
		localPath, err := s.deps.DownloadSubtitle(ctx, mountID, sub.Ref)
		if err != nil {
			s.logf("player: 字幕下载失败 %s: %v", sub.Name, err)
			continue
		}
		if !s.sameGen(gen) {
			return
		}
		ipc, err := s.requireIPC()
		if err != nil {
			return
		}
		// sub-add <path>: the file then appears in track-list
		// as an external track. A failure (e.g. mpv cannot
		// parse it) only loses that one subtitle.
		if _, err := ipc.Command([]any{"sub-add", localPath}); err != nil {
			s.logf("player: sub-add 失败 %s: %v", sub.Name, err)
		}
	}
}
