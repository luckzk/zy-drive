// SPDX-License-Identifier: MPL-2.0
package player

import (
	"context"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// lyrics.go — synced lyrics for the music player (M1, design
// §7.3). Discovery mirrors external subtitles (subtitles.go):
// the List directory is searched for a file with the same stem
// as the audio file plus a .lrc extension. The file is read
// through Deps.OpenRead — the same read path App.PreviewText
// uses (Provider.OpenRead, wired in internal/app/player.go) —
// not a second download path. A file that is not LRC, or any
// read failure, is "no lyrics" (empty, no error), never a
// playback failure.

// lyricMaxSize caps a .lrc read at 1 MiB: lyrics are text, and
// anything larger is not a lyric file.
const lyricMaxSize = 1 << 20

// lrcTimeRe matches one LRC timestamp: [mm:ss.xx], [mm:ss] or
// [mm:ss:xx]. One line may carry several; each expands to its
// own LyricLine with the same text.
var lrcTimeRe = regexp.MustCompile(`\[(\d{1,2}):(\d{2})(?:[.:](\d{1,3}))?\]`)

// parseLyrics parses LRC text into time-ordered lines. Meta
// tags ([ti:], [ar:], [al:], [by:], [offset:], …) carry no
// numeric timestamp, so they are ignored; lines without a
// valid timestamp are skipped. Input that is not LRC at all
// yields an empty slice, never an error.
func parseLyrics(content string) []LyricLine {
	var out []LyricLine
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimRight(strings.TrimSpace(raw), "\r")
		if line == "" {
			continue
		}
		matches := lrcTimeRe.FindAllStringSubmatchIndex(line, -1)
		if len(matches) == 0 {
			continue
		}
		// The text is what follows the last timestamp.
		last := matches[len(matches)-1]
		text := strings.TrimSpace(line[last[1]:])
		if text == "" {
			continue
		}
		for _, m := range matches {
			min, _ := strconv.Atoi(line[m[2]:m[3]])
			sec, _ := strconv.Atoi(line[m[4]:m[5]])
			frac := 0.0
			if m[6] >= 0 {
				digits := line[m[6]:m[7]]
				f, _ := strconv.Atoi(digits)
				div := 1.0
				for range digits {
					div *= 10
				}
				frac = float64(f) / div
			}
			out = append(out, LyricLine{
				TimeSec: float64(min*60+sec) + frac,
				Text:    text,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TimeSec < out[j].TimeSec })
	return out
}

// lyricCandidates returns the .lrc sidecar entries for one
// audio file, from a directory listing: same stem, .lrc
// extension, directories never match.
func lyricCandidates(audioName string, entries []DirEntry) []DirEntry {
	stem := strings.TrimSuffix(audioName, path.Ext(audioName))
	var out []DirEntry
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		if strings.ToLower(path.Ext(e.Name)) != ".lrc" {
			continue
		}
		if strings.TrimSuffix(e.Name, path.Ext(e.Name)) != stem {
			continue
		}
		out = append(out, e)
	}
	return out
}

// Lyrics returns the synced lyrics for ref — the song
// currently playing, whose directory is the session's
// curDirRef (design §7.3: "播一首歌时 List 所在目录找同名
// .lrc"). No session, no .lrc, an unreadable file, non-UTF-8
// content or unparsable content all mean "no lyrics": an
// empty slice and a nil error. Lyrics never fail playback.
func (s *Service) Lyrics(ctx context.Context, mountID, ref string) ([]LyricLine, error) {
	empty := []LyricLine{}
	s.mu.Lock()
	active := s.active
	dirRef := s.curDirRef
	s.mu.Unlock()
	if !active || s.deps.Browse == nil || s.deps.OpenRead == nil {
		return empty, nil
	}
	name := ref
	if s.deps.Stat != nil {
		if _, _, n, err := s.deps.Stat(ctx, mountID, ref); err == nil && n != "" {
			name = n
		}
	}
	entries, err := s.deps.Browse(ctx, mountID, dirRef)
	if err != nil {
		return empty, nil
	}
	cands := lyricCandidates(name, entries)
	if len(cands) == 0 {
		return empty, nil
	}
	rc, err := s.deps.OpenRead(ctx, mountID, cands[0].Ref)
	if err != nil {
		return empty, nil
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, lyricMaxSize+1))
	if err != nil || len(data) > lyricMaxSize {
		return empty, nil
	}
	// A .lrc is UTF-8 text; a BOM is stripped, anything else
	// non-UTF-8 is not a lyric file (same guard PreviewText
	// applies to text previews).
	data = []byte(strings.TrimPrefix(string(data), "\ufeff"))
	if !utf8.Valid(data) {
		return empty, nil
	}
	if lines := parseLyrics(string(data)); len(lines) > 0 {
		return lines, nil
	}
	return empty, nil
}
