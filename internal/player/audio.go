// SPDX-License-Identifier: MPL-2.0
package player

import (
	"hash/fnv"
	"path"
	"strconv"
	"strings"
)

// audio.go — the music player (M1, design docs/music-player-design.md):
// audio file detection, embedded-tag parsing and the per-song
// theme colour. The audio session itself is the same Service as
// video, with a kind flag (service.go); this file only holds the
// audio-specific helpers.

// audioExts are the extensions that make the music queue
// (design §5; same set as frontend previewShared.ts AUDIO_EXT
// plus the extensions below). Verified 2026-12-03 against the
// decoders/demuxers this VM's ffmpeg 8.1.2 (and mpv 0.37,
// which demuxes through it) actually ships — ffprobe
// -decoders / -demuxers:
//   - mp3/aac: mp3, aac decoders; mp3, adts/aac demuxers
//   - m4a: container mp4/mov, aac/alac decoders
//   - wav: wav demuxer, pcm_* decoders
//   - ogg/opus: ogg/opus demuxers, vorbis/opus decoders
//   - flac: flac demuxer + decoder
//   - ape: ape demuxer + decoder
//   - alac: alac decoder (inside an m4a/mp4 container)
//   - wma: asf demuxer, wmav1/wmav2 decoders
//   - dsf: dsf demuxer, dsd_* decoders
//   - dff: NOT included — ffmpeg 8.1.2 ships no DFF demuxer,
//     so mpv cannot open a .dff file on this build; listing it
//     would only queue files that fail to load. Revisit if a
//     future ffmpeg/mpv gains one.
//
// Keep previewShared.ts AUDIO_EXT in step when this set
// changes (one place changes, the other follows).
var audioExts = map[string]bool{
	".mp3": true, ".m4a": true, ".wav": true, ".ogg": true,
	".flac": true, ".aac": true, ".opus": true, ".ape": true,
	".alac": true, ".wma": true, ".dsf": true,
}

// isAudioFile reports whether a file name is a playable audio
// file (music queue membership, design §5).
func isAudioFile(name string) bool {
	return audioExts[strings.ToLower(path.Ext(name))]
}

// parseAudioMetadata turns mpv's metadata property (a tag map)
// into AudioMetadata. Tag keys are matched case-insensitively
// ("artist" vs "ARTIST" vs "Artist" all occur in the wild);
// values are strings in practice, but a numeric tag is
// rendered rather than dropped. nil means "no usable tags":
// the caller leaves PlayerState.Metadata nil instead of
// showing an empty object.
func parseAudioMetadata(data any) *AudioMetadata {
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	lower := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := metadataValueString(v)
		if !ok {
			continue
		}
		lower[strings.ToLower(strings.TrimSpace(k))] = s
	}
	md := &AudioMetadata{
		Title:  lower["title"],
		Artist: lower["artist"],
		Album:  lower["album"],
		Track:  lower["track"],
		Date:   lower["date"],
		Genre:  lower["genre"],
	}
	if *md == (AudioMetadata{}) {
		return nil
	}
	return md
}

// metadataValueString renders one metadata value: a string
// as-is, a JSON number in its shortest form ("3", not "3.0").
func metadataValueString(v any) (string, bool) {
	switch n := v.(type) {
	case string:
		return n, true
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64), true
	case int:
		return strconv.Itoa(n), true
	case int64:
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}

// accentPalette is the fixed theme-colour palette (design §6):
// ten colours, hand-picked to stay bright on a dark page, so
// the accent works as a progress bar, play button and glow
// without a separate light/dark set.
var accentPalette = []string{
	"#FF6B6B", // coral red
	"#FFA94D", // orange
	"#FFD43B", // yellow
	"#69DB7C", // green
	"#38D9A9", // teal
	"#4DABF7", // blue
	"#9775FA", // purple
	"#F783AC", // pink
	"#E599F7", // violet
	"#3BC9DB", // cyan
}

// accentFor hashes a key (album name, or file name when there
// is no album) into accentPalette. FNV-1a is deterministic:
// the same song always gets the same colour, on every run.
func accentFor(key string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return accentPalette[h.Sum64()%uint64(len(accentPalette))]
}
