// SPDX-License-Identifier: MPL-2.0
package player

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

// audio_test.go — the music player (M1) against the fake mpv
// (service_test.go) plus pure unit tests for the audio
// helpers. Real-mpv coverage lives in real_mpv_test.go.

const testLRC = `[ti:测试歌曲一]
[ar:测试歌手]
[al:测试专辑]
[00:00.00]第一行歌词
[00:05.00]第二行歌词
[00:10.00][00:12.50]第三行有两个时间戳
[00:20.00]第四行歌词
[00:30.00]第五行歌词
[00:40.00]第六行歌词
[00:50.00]第七行歌词
[00:60.00]第八行歌词
[00:65.00]第九行歌词
`

func TestSpawnArgsAudio(t *testing.T) {
	audio, err := spawnArgs("/tmp/x.sock", "", "song", 5, false, true, "track", nil, "http://u")
	if err != nil {
		t.Fatalf("spawnArgs audio: %v", err)
	}
	joined := strings.Join(audio, " ")
	for _, want := range []string{
		"--vo=null", "--audio-display=no", "--force-window=no",
		"--osc=no", "--gapless-audio=yes", "--replaygain=track",
		"--input-media-keys=yes",
		"--input-ipc-server=/tmp/x.sock", "--idle=yes",
		"http://u",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("audio args = %q, want it to contain %q", joined, want)
		}
	}
	for _, nope := range []string{
		"--script=", "--hwdec", "--sub-auto",
		"--screenshot-directory", "--script-opts",
	} {
		if strings.Contains(joined, nope) {
			t.Fatalf("audio args = %q, want no %q (video-only)", joined, nope)
		}
	}
	if audio[len(audio)-1] != "http://u" {
		t.Fatalf("audio args last = %q, want the media URL last", audio[len(audio)-1])
	}

	video, err := spawnArgs("/tmp/x.sock", "/tmp/osc.lua", "ep", 5, false, false, "track", nil, "http://u")
	if err != nil {
		t.Fatalf("spawnArgs video: %v", err)
	}
	vjoined := strings.Join(video, " ")
	for _, want := range []string{
		"--script=/tmp/osc.lua", "--hwdec=auto", "--sub-auto=no",
		"--screenshot-directory=", "--script-opts=zydrive-resume=5",
	} {
		if !strings.Contains(vjoined, want) {
			t.Fatalf("video args = %q, want it to contain %q", vjoined, want)
		}
	}
	for _, nope := range []string{"--vo=null", "--gapless-audio", "--replaygain"} {
		if strings.Contains(vjoined, nope) {
			t.Fatalf("video args = %q, want no %q (audio-only)", vjoined, nope)
		}
	}
}

func TestParseAudioMetadata(t *testing.T) {
	md := parseAudioMetadata(map[string]any{
		"TITLE": "Song", "Artist": "Singer", "ALBUM": "Album",
		"track": "3/12", "DATE": float64(2024), "genre": "Rock",
		"encoder": "Lavf",
	})
	if md == nil {
		t.Fatalf("parseAudioMetadata = nil, want tags")
	}
	if md.Title != "Song" || md.Artist != "Singer" || md.Album != "Album" ||
		md.Track != "3/12" || md.Date != "2024" || md.Genre != "Rock" {
		t.Fatalf("parseAudioMetadata = %+v, want the six tags (case-insensitive)", md)
	}
	if parseAudioMetadata(nil) != nil {
		t.Fatalf("parseAudioMetadata(nil) should be nil")
	}
	if parseAudioMetadata(map[string]any{"encoder": "Lavf"}) != nil {
		t.Fatalf("parseAudioMetadata(unknown keys only) should be nil")
	}
	if parseAudioMetadata(map[string]any{}) != nil {
		t.Fatalf("parseAudioMetadata(empty) should be nil")
	}
	if parseAudioMetadata("not a map") != nil {
		t.Fatalf("parseAudioMetadata(string) should be nil")
	}
}

func TestAccentFor(t *testing.T) {
	hexRe := regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
	if len(accentPalette) < 8 || len(accentPalette) > 10 {
		t.Fatalf("accentPalette has %d colours, want 8-10", len(accentPalette))
	}
	for _, c := range accentPalette {
		if !hexRe.MatchString(c) {
			t.Fatalf("palette colour %q is not #rrggbb", c)
		}
	}
	if got := accentFor("测试专辑"); got != accentFor("测试专辑") {
		t.Fatalf("accentFor not deterministic: %q twice differs", got)
	}
	seen := map[string]bool{}
	for _, album := range []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O", "P", "Q", "R", "S", "T"} {
		seen[accentFor(album)] = true
	}
	if len(seen) < 5 {
		t.Fatalf("20 albums map to only %d colours, want at least 5 distinct", len(seen))
	}
	if accentFor("") == "" {
		t.Fatalf("accentFor(\"\") should still be a palette colour")
	}
}

func TestIsAudioFile(t *testing.T) {
	for _, f := range []string{
		"a.mp3", "a.MP3", "a.m4a", "a.wav", "a.ogg", "a.flac",
		"a.aac", "a.opus", "a.ape", "a.alac", "a.wma", "a.dsf",
	} {
		if !isAudioFile(f) {
			t.Fatalf("isAudioFile(%q) = false, want true", f)
		}
	}
	for _, f := range []string{
		"a.mp4", "a.mkv", "a.txt", "a.dff", "a", "a.mp3.bak",
	} {
		if isAudioFile(f) {
			t.Fatalf("isAudioFile(%q) = true, want false", f)
		}
	}
	// .dff is deliberately excluded: ffmpeg 8.1.2 ships no
	// DFF demuxer, so mpv cannot open it (see audio.go).
}

func TestResumableKindAudio(t *testing.T) {
	for _, tc := range []struct {
		pos, dur int64
		kind     string
		want     bool
	}{
		{10000, 70000, "audio", false}, // at the 10s bar
		{11000, 70000, "audio", true},
		{59000, 70000, "audio", true},  // 59 < 70-10
		{60000, 70000, "audio", false}, // at duration-10
		{5000, 70000, "audio", false},
		{5000, 0, "audio", false},
		{11000, 70000, "video", false}, // video bar is 30s
		{31000, 120000, "video", true},
		{11000, 70000, "unknown", false}, // unknown kind = video margin
	} {
		r := &playbackRow{PositionMs: tc.pos, DurationMs: tc.dur}
		if got := r.resumableKind(tc.kind); got != tc.want {
			t.Fatalf("resumableKind(%d/%d, %q) = %v, want %v", tc.pos, tc.dur, tc.kind, got, tc.want)
		}
	}
}

func TestParseLyrics(t *testing.T) {
	lines := parseLyrics(testLRC)
	if len(lines) != 10 {
		t.Fatalf("parseLyrics = %d lines, want 10 (multi-timestamp expands)", len(lines))
	}
	if lines[0].TimeSec != 0 || lines[0].Text != "第一行歌词" {
		t.Fatalf("lines[0] = %+v, want 0s 第一行歌词", lines[0])
	}
	found := false
	for _, l := range lines {
		if l.TimeSec == 12.5 && l.Text == "第三行有两个时间戳" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no 12.5s line for the multi-timestamp row: %+v", lines)
	}
	if lines[len(lines)-1].TimeSec != 65 || lines[len(lines)-1].Text != "第九行歌词" {
		t.Fatalf("last line = %+v, want 65s 第九行歌词", lines[len(lines)-1])
	}
	// Meta tags ignored, no-fraction timestamps work, lines
	// without timestamps or without text are skipped, and
	// out-of-order lines come back sorted.
	mixed := parseLyrics("[ti:T]\n[ar:A]\n[00:30.00]late\n[00:01]early\n[00:02.00]\nplain text\n[xx:yy]bad\n")
	if len(mixed) != 2 || mixed[0].TimeSec != 1 || mixed[0].Text != "early" || mixed[1].TimeSec != 30 {
		t.Fatalf("parseLyrics(mixed) = %+v, want [1s early, 30s late]", mixed)
	}
	if len(parseLyrics("this is not lrc\nno timestamps here\n")) != 0 {
		t.Fatalf("parseLyrics(garbage) should be empty")
	}
	if len(parseLyrics("")) != 0 {
		t.Fatalf("parseLyrics(\"\") should be empty")
	}
}

// audioMemDeps builds a fake music directory: three songs, one
// .lrc sidecar, plus one video file (which must NOT enter the
// audio queue) and one text file.
func audioMemDeps(t *testing.T, db *cache.DB) (*Service, *memDeps) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"song01.mp3":  {name: "test-song01.mp3", size: 1000, mtime: now},
			"song02.mp3":  {name: "test-song02.mp3", size: 2000, mtime: now},
			"song03.flac": {name: "test-song03.flac", size: 3000, mtime: now},
			"song01.lrc":  {name: "test-song01.lrc", size: 100, mtime: now},
			"ep01.mp4":    {name: "test-ep01.mp4", size: 4000, mtime: now},
			"notes.txt":   {name: "notes.txt", size: 10, mtime: now},
			// Opaque ID-type ref (Google Drive style): no
			// extension, no path — the real name comes from
			// Stat, the directory from the session.
			"opaque-id-1": {name: "test-song01.mp3", size: 1000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {
				{Name: "test-song01.mp3", Ref: "song01.mp3", Size: 1000, ModTime: now},
				{Name: "test-song02.mp3", Ref: "song02.mp3", Size: 2000, ModTime: now},
				{Name: "test-song03.flac", Ref: "song03.flac", Size: 3000, ModTime: now},
				{Name: "test-song01.lrc", Ref: "song01.lrc", Size: 100, ModTime: now},
				{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 4000, ModTime: now},
				{Name: "notes.txt", Ref: "notes.txt", Size: 10, ModTime: now},
			},
		},
		contents: map[string]string{"song01.lrc": testLRC},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	return s, md
}

// TestServicePlayAtRoutesByExtension covers the resume entry
// point: PlayAt must land an audio file in an audio session
// and a video file in a video session — the frontend's
// ResumePrompt / 继续听 both come through here.
func TestServicePlayAtRoutesByExtension(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.PlayAt(ctx, "m1", "song01.mp3", "dir1", 25); err != nil {
		t.Fatalf("PlayAt audio: %v", err)
	}
	waitState(t, s, 5*time.Second, "audio session via PlayAt", func(st PlayerState) bool {
		return st.Active && st.Kind == "audio" && st.Name == "test-song01.mp3"
	})
	if err := s.PlayAt(ctx, "m1", "ep01.mp4", "dir1", 5); err != nil {
		t.Fatalf("PlayAt video: %v", err)
	}
	waitState(t, s, 5*time.Second, "video session via PlayAt", func(st PlayerState) bool {
		return st.Active && st.Kind == "video" && st.Name == "test-ep01.mp4"
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestServiceLyricsOpaqueRef proves the lyrics lookup works
// for ID-type mounts: the ref is an opaque ID with no
// extension and no path, so the song name comes from Stat and
// the directory from the session's saved dirRef — nothing is
// ever derived from the ref itself.
func TestServiceLyricsOpaqueRef(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "opaque-id-1", "dir1", false); err != nil {
		t.Fatalf("PlayAudio(opaque ref): %v", err)
	}
	waitState(t, s, 5*time.Second, "audio playing via opaque ref", func(st PlayerState) bool {
		return st.Active && st.Kind == "audio" && st.Name == "test-song01.mp3"
	})
	lines, err := s.Lyrics(ctx, "m1", "opaque-id-1")
	if err != nil {
		t.Fatalf("Lyrics(opaque ref): %v", err)
	}
	if len(lines) != 10 {
		t.Fatalf("Lyrics(opaque ref) = %d lines, want 10 from the session dir's .lrc", len(lines))
	}
	// PlayAt routes the opaque audio ref to an audio session
	// too (Stat name, not ref, decides).
	if err := s.PlayAt(ctx, "m1", "opaque-id-1", "dir1", 10); err != nil {
		t.Fatalf("PlayAt(opaque ref): %v", err)
	}
	waitState(t, s, 5*time.Second, "audio session via PlayAt(opaque ref)", func(st PlayerState) bool {
		return st.Active && st.Kind == "audio"
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestServicePlayAudioFake(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "song01.mp3", "dir1", false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	st := waitState(t, s, 5*time.Second, "audio playback with metadata", func(st PlayerState) bool {
		return st.Active && st.Playing && st.Kind == "audio" && st.Metadata != nil
	})
	if st.Name != "test-song01.mp3" {
		t.Fatalf("Name = %q, want test-song01.mp3", st.Name)
	}
	if len(st.Playlist) != 3 {
		t.Fatalf("playlist = %d items, want 3 audio files (video/txt excluded)", len(st.Playlist))
	}
	for _, it := range st.Playlist {
		if it.Name == "test-ep01.mp4" || it.Name == "notes.txt" {
			t.Fatalf("playlist contains non-audio %q", it.Name)
		}
	}
	if st.Metadata.Title != "测试歌曲一" || st.Metadata.Artist != "测试歌手" ||
		st.Metadata.Album != "测试专辑" || st.Metadata.Track != "1/3" {
		t.Fatalf("Metadata = %+v, want the fake mpv's tags", st.Metadata)
	}
	if st.Accent != accentFor("测试专辑") {
		t.Fatalf("Accent = %q, want accentFor(测试专辑) = %q", st.Accent, accentFor("测试专辑"))
	}
	// Lyrics: the same-stem .lrc in the directory.
	lines, err := s.Lyrics(ctx, "m1", "song01.mp3")
	if err != nil {
		t.Fatalf("Lyrics: %v", err)
	}
	if len(lines) != 10 {
		t.Fatalf("Lyrics = %d lines, want 10", len(lines))
	}
	if lines[0].TimeSec != 0 || lines[len(lines)-1].TimeSec != 65 {
		t.Fatalf("Lyrics range = %v..%v, want 0..65", lines[0].TimeSec, lines[len(lines)-1].TimeSec)
	}
	// No .lrc for song02: empty, no error.
	lines, err = s.Lyrics(ctx, "m1", "song02.mp3")
	if err != nil {
		t.Fatalf("Lyrics(song02): %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("Lyrics(song02) = %d lines, want 0 (no .lrc)", len(lines))
	}
	// Seek + Next work on the audio session.
	if err := s.Seek(30); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	waitState(t, s, 5*time.Second, "position ~30s", func(st PlayerState) bool {
		return st.Position >= 29 && st.Position <= 33
	})
	if err := s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	waitState(t, s, 5*time.Second, "song02 playing", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && st.Name == "test-song02.mp3"
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st = waitState(t, s, 5*time.Second, "inactive", func(st PlayerState) bool { return !st.Active })
	if st.Kind != "" || st.Metadata != nil || st.Accent != "" {
		t.Fatalf("state after Stop = %+v, want kind/metadata/accent cleared", st)
	}
	// Lyrics with no session: empty, no error.
	lines, err = s.Lyrics(ctx, "m1", "song01.mp3")
	if err != nil {
		t.Fatalf("Lyrics(no session): %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("Lyrics(no session) = %d lines, want 0", len(lines))
	}
}

// TestPlaylistItemMetadataBackfill covers the PlaylistItem
// artist/album contract (item 10): a played row carries its
// tags; unplayed rows stay empty — never invented data.
func TestPlaylistItemMetadataBackfill(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "song01.mp3", "dir1", false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	st := waitState(t, s, 5*time.Second, "song01 row backfilled", func(st PlayerState) bool {
		return st.Active && st.Metadata != nil && len(st.Playlist) > 0 &&
			st.Playlist[0].Artist == "测试歌手" && st.Playlist[0].Album == "测试专辑"
	})
	for i := 1; i < len(st.Playlist); i++ {
		if st.Playlist[i].Artist != "" || st.Playlist[i].Album != "" {
			t.Fatalf("Playlist[%d] = %+v, want empty artist/album (not played yet)", i, st.Playlist[i])
		}
	}
	// Next song: its row backfills too (the fake reports the
	// same tags for every file, so this proves the row, not
	// the tags, follows the playing file — distinct tags are
	// covered against real mpv).
	if err := s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	st = waitState(t, s, 5*time.Second, "song02 row backfilled", func(st PlayerState) bool {
		return st.PlaylistPos == 1 && len(st.Playlist) > 1 &&
			st.Playlist[1].Artist == "测试歌手" && st.Playlist[1].Album == "测试专辑"
	})
	if got := st.Playlist[0]; got.Artist != "测试歌手" || got.Album != "测试专辑" {
		t.Fatalf("Playlist[0] = %+v, want its tags kept after advancing", got)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestBackfillCurrentItemMetadataLocked is the unit half of
// the backfill: only empty fields are filled (never
// overwritten), the match is by ref, and origItems (the
// Shuffle-restore source) is synced too.
func TestBackfillCurrentItemMetadataLocked(t *testing.T) {
	s := New(Deps{})
	s.st.Ref = "song02.mp3"
	s.st.Playlist = []PlaylistItem{
		{Name: "test-song01.mp3", Ref: "song01.mp3"},
		{Name: "test-song02.mp3", Ref: "song02.mp3", Artist: "旧歌手"},
		{Name: "test-song03.flac", Ref: "song03.flac"},
	}
	s.origItems = append([]PlaylistItem(nil), s.st.Playlist...)
	s.backfillCurrentItemMetadataLocked(&AudioMetadata{Artist: "新歌手", Album: "新专辑"})
	if got := s.st.Playlist[1]; got.Artist != "旧歌手" || got.Album != "新专辑" {
		t.Fatalf("Playlist[1] = %+v, want artist kept, album filled", got)
	}
	if got := s.origItems[1]; got.Artist != "旧歌手" || got.Album != "新专辑" {
		t.Fatalf("origItems[1] = %+v, want the same fill as the live row", got)
	}
	if got := s.st.Playlist[0]; got.Artist != "" || got.Album != "" {
		t.Fatalf("Playlist[0] = %+v, want untouched (not the current file)", got)
	}
	// Nil metadata and an unknown ref are no-ops.
	s.backfillCurrentItemMetadataLocked(nil)
	s.st.Ref = "no-such.mp3"
	s.backfillCurrentItemMetadataLocked(&AudioMetadata{Artist: "X", Album: "Y"})
	for i, it := range s.st.Playlist {
		if it.Artist == "X" || it.Album == "Y" {
			t.Fatalf("Playlist[%d] = %+v, want no fill for an unknown ref", i, it)
		}
	}
}

// TestDoneIndicesLocked is the unit half of the done push:
// indices in order, and markItemDoneLocked syncs origItems
// so an unshuffle keeps the badge.
func TestDoneIndicesLocked(t *testing.T) {
	s := New(Deps{})
	s.st.Playlist = []PlaylistItem{
		{Ref: "a"}, {Ref: "b"}, {Ref: "c"},
	}
	s.origItems = append([]PlaylistItem(nil), s.st.Playlist...)
	s.markItemDoneLocked(0)
	s.markItemDoneLocked(2)
	if got := s.doneIndicesLocked(); len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Fatalf("doneIndicesLocked = %v, want [0 2]", got)
	}
	if !s.origItems[0].Done || !s.origItems[2].Done || s.origItems[1].Done {
		t.Fatalf("origItems done = %v %v %v, want true false true",
			s.origItems[0].Done, s.origItems[1].Done, s.origItems[2].Done)
	}
	// Out of range is a no-op, never a panic.
	s.markItemDoneLocked(-1)
	s.markItemDoneLocked(3)
	if got := s.doneIndicesLocked(); len(got) != 2 {
		t.Fatalf("doneIndicesLocked after bad marks = %v, want [0 2]", got)
	}
}

// TestDoneIndicesPushedToMpv covers the user-data/zydrive/done
// contract (item 22-Go): Play pushes [] for a fresh queue,
// end-of-file pushes [0], a move re-pushes in the new order,
// Clear pushes [] again. The fake mpv records every set into
// ZYDRIVE_FAKE_MPV_DONE_FILE (the fake runs in a child
// process, so a file is the only channel back).
func TestDoneIndicesPushedToMpv(t *testing.T) {
	fakeMpvEnv(t, "2") // 2-second episodes: eof comes fast
	doneFile := filepath.Join(t.TempDir(), "done.json")
	t.Setenv("ZYDRIVE_FAKE_MPV_DONE_FILE", doneFile)
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "song01.mp3", "dir1", false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	// Fresh queue: nothing done yet — the Play push clears
	// any stale indices a reused mpv may carry.
	if got := readDoneFile(t, doneFile); got != "[]" {
		t.Fatalf("done after Play = %s, want []", got)
	}
	// First song plays through: [0].
	waitState(t, s, 10*time.Second, "song01 done and song02 playing", func(st PlayerState) bool {
		return len(st.Playlist) > 0 && st.Playlist[0].Done && st.PlaylistPos == 1
	})
	if got := waitDoneFile(t, doneFile, 5*time.Second, "[0]"); got != "[0]" {
		t.Fatalf("done after eof = %s, want [0]", got)
	}
	// Move the done item 0→2: mpv lands it at 1, so [1].
	if err := s.MoveInPlaylist(0, 2); err != nil {
		t.Fatalf("MoveInPlaylist: %v", err)
	}
	if got := readDoneFile(t, doneFile); got != "[1]" {
		t.Fatalf("done after move = %s, want [1]", got)
	}
	// Clear keeps only the playing item: nothing done.
	if err := s.ClearPlaylist(); err != nil {
		t.Fatalf("ClearPlaylist: %v", err)
	}
	if got := readDoneFile(t, doneFile); got != "[]" {
		t.Fatalf("done after Clear = %s, want []", got)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// readDoneFile reads the fake mpv's last recorded done push
// ("" when nothing was pushed yet).
func readDoneFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// waitDoneFile polls the recorded done push until it equals
// want or the timeout passes (the eof push races the
// waitState poll that observes Done).
func waitDoneFile(t *testing.T, path string, timeout time.Duration, want string) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if got := readDoneFile(t, path); got == want {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	return readDoneFile(t, path)
}

// TestServiceKindSwitchStopsSession covers design §3.4: one
// Service, one session — switching kind stops the running
// mpv and spawns a fresh one with the other kind's flags.
func TestServiceKindSwitchStopsSession(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{
			"ep01.mp4":   {name: "test-ep01.mp4", size: 1000, mtime: now},
			"song01.mp3": {name: "test-song01.mp3", size: 2000, mtime: now},
		},
		dirs: map[string][]DirEntry{
			"dir1": {
				{Name: "test-ep01.mp4", Ref: "ep01.mp4", Size: 1000, ModTime: now},
				{Name: "test-song01.mp3", Ref: "song01.mp3", Size: 2000, ModTime: now},
			},
		},
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.Play(ctx, "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play video: %v", err)
	}
	waitState(t, s, 5*time.Second, "video playing", func(st PlayerState) bool {
		return st.Active && st.Kind == "video"
	})
	if got := s.State().Accent; got != "" {
		t.Fatalf("video session Accent = %q, want empty (accent is audio-only)", got)
	}
	if err := s.PlayAudio(ctx, "m1", "song01.mp3", "dir1", false); err != nil {
		t.Fatalf("PlayAudio after video: %v", err)
	}
	st := waitState(t, s, 5*time.Second, "audio playing", func(st PlayerState) bool {
		return st.Active && st.Kind == "audio" && st.Name == "test-song01.mp3"
	})
	if len(st.Playlist) != 1 {
		t.Fatalf("audio playlist = %d items, want 1 (only the song)", len(st.Playlist))
	}
	if err := s.Play(ctx, "m1", "ep01.mp4", "dir1", false); err != nil {
		t.Fatalf("Play video after audio: %v", err)
	}
	waitState(t, s, 5*time.Second, "video playing again", func(st PlayerState) bool {
		return st.Active && st.Kind == "video" && st.Name == "test-ep01.mp4"
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestServiceMoveInPlaylistFake(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	defer s.Shutdown()
	ctx := context.Background()
	if err := s.PlayAudio(ctx, "m1", "song01.mp3", "dir1", false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	waitState(t, s, 5*time.Second, "audio playing", func(st PlayerState) bool {
		return st.Active && st.PlaylistPos == 0
	})
	// Move the last song to the front: [s3, s1, s2], and the
	// playing song (s1) follows to pos 1.
	if err := s.MoveInPlaylist(2, 0); err != nil {
		t.Fatalf("MoveInPlaylist(2,0): %v", err)
	}
	st := s.State()
	if got := playlistNames(st); got != "test-song03.flac,test-song01.mp3,test-song02.mp3" {
		t.Fatalf("playlist after move(2,0) = %q, want s3,s1,s2", got)
	}
	if st.PlaylistPos != 1 || st.Ref != "song01.mp3" {
		t.Fatalf("after move(2,0): pos=%d ref=%q, want pos 1 ref song01.mp3", st.PlaylistPos, st.Ref)
	}
	assertURLsFollowPlaylist(t, s)
	// Move the front song to the end: mpv lands it at to-1
	// when from < to, so [s1, s3, s2] with s1 at pos 0.
	if err := s.MoveInPlaylist(0, 2); err != nil {
		t.Fatalf("MoveInPlaylist(0,2): %v", err)
	}
	st = s.State()
	if got := playlistNames(st); got != "test-song01.mp3,test-song03.flac,test-song02.mp3" {
		t.Fatalf("playlist after move(0,2) = %q, want s1,s3,s2", got)
	}
	if st.PlaylistPos != 0 || st.Ref != "song01.mp3" {
		t.Fatalf("after move(0,2): pos=%d ref=%q, want pos 0 ref song01.mp3", st.PlaylistPos, st.Ref)
	}
	assertURLsFollowPlaylist(t, s)
	// No-op and out-of-range.
	if err := s.MoveInPlaylist(1, 1); err != nil {
		t.Fatalf("MoveInPlaylist(1,1): %v", err)
	}
	if err := s.MoveInPlaylist(5, 0); err == nil {
		t.Fatalf("MoveInPlaylist(5,0) should fail")
	}
	if err := s.MoveInPlaylist(0, 5); err == nil {
		t.Fatalf("MoveInPlaylist(0,5) should fail")
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.MoveInPlaylist(0, 1); err == nil {
		t.Fatalf("MoveInPlaylist with no session should fail")
	}
}

func playlistNames(st PlayerState) string {
	var names []string
	for _, it := range st.Playlist {
		names = append(names, it.Name)
	}
	return strings.Join(names, ",")
}

// assertURLsFollowPlaylist is a white-box check: the parallel
// itemURLs slice must stay paired with st.Playlist after a
// move. Both test URL shapes end with the ref (memDeps:
// ".../preview/tok-<ref>"; realDeps: "<srv>/<ref>").
func assertURLsFollowPlaylist(t *testing.T, s *Service) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.itemURLs) != len(s.st.Playlist) {
		t.Fatalf("itemURLs = %d, playlist = %d, want equal", len(s.itemURLs), len(s.st.Playlist))
	}
	for i, it := range s.st.Playlist {
		if !strings.HasSuffix(s.itemURLs[i], it.Ref) {
			t.Fatalf("itemURLs[%d] = %q, want the URL for %q", i, s.itemURLs[i], it.Ref)
		}
	}
}

// playAudioFakeWithExit starts audio playback with the fake
// mpv exiting on its own (like playFakeWithExit, audio).
func playAudioFakeWithExit(t *testing.T, exitAfter, exitCode string) *Service {
	t.Helper()
	fakeMpvEnv(t, "")
	t.Setenv("ZYDRIVE_FAKE_MPV_EXIT_AFTER", exitAfter)
	if exitCode != "" {
		t.Setenv("ZYDRIVE_FAKE_MPV_EXIT_CODE", exitCode)
	}
	db := openPlayerDB(t)
	s, _ := audioMemDeps(t, db)
	t.Cleanup(func() { s.Shutdown() })
	if err := s.PlayAudio(context.Background(), "m1", "song01.mp3", "dir1", false); err != nil {
		t.Fatalf("PlayAudio: %v", err)
	}
	waitState(t, s, 5*time.Second, "audio playing", func(st PlayerState) bool {
		return st.Active && st.Kind == "audio"
	})
	return s
}

func TestServiceAudioExitReason(t *testing.T) {
	s := playAudioFakeWithExit(t, "1", "")
	st := waitState(t, s, 5*time.Second, "inactive after mpv exit", func(st PlayerState) bool {
		return !st.Active
	})
	if st.ExitReason != "音乐已停止" {
		t.Fatalf("ExitReason = %q, want exactly 音乐已停止", st.ExitReason)
	}
}

func TestServiceAudioCrashExitReason(t *testing.T) {
	s := playAudioFakeWithExit(t, "1", "3")
	st := waitState(t, s, 5*time.Second, "inactive after mpv crash", func(st PlayerState) bool {
		return !st.Active
	})
	if !strings.Contains(st.ExitReason, "意外退出") || !strings.Contains(st.ExitReason, "退出码 3") {
		t.Fatalf("ExitReason = %q, want a crash reason naming exit code 3", st.ExitReason)
	}
}

func TestExitReasonFor(t *testing.T) {
	if got := exitReasonFor("video", nil); got != "播放器窗口已关闭" {
		t.Fatalf("exitReasonFor(video, nil) = %q", got)
	}
	if got := exitReasonFor("audio", nil); got != "音乐已停止" {
		t.Fatalf("exitReasonFor(audio, nil) = %q", got)
	}
	if got := exitReasonFor("", nil); got != "播放器窗口已关闭" {
		t.Fatalf("exitReasonFor(\"\", nil) = %q, want the video wording", got)
	}
	// A real exit-3 error and a real signal death.
	crash := exec.Command("sh", "-c", "exit 3").Run()
	if crash == nil {
		t.Fatalf("sh -c 'exit 3' should fail")
	}
	if got := exitReasonFor("audio", crash); !strings.Contains(got, "退出码 3") {
		t.Fatalf("exitReasonFor(audio, exit 3) = %q, want exit code 3", got)
	}
	if got := exitReasonFor("video", crash); !strings.Contains(got, "退出码 3") || !strings.Contains(got, "zydrive-mpv.log") {
		t.Fatalf("exitReasonFor(video, exit 3) = %q, want code 3 + log hint", got)
	}
	sig := exec.Command("sh", "-c", "kill -TERM $$").Run()
	if sig == nil {
		t.Fatalf("sh -c 'kill -TERM $$' should fail")
	}
	if got := exitReasonFor("audio", sig); !strings.Contains(got, "被信号终止") {
		t.Fatalf("exitReasonFor(audio, signal) = %q, want 被信号终止", got)
	}
}

// TestPlayAudioBigFolderVirtualQueue is the v0.72.4 regression: a
// 500-track folder queues in full (virtual-queue style), but
// every track mints through the sized path — local token
// minting, zero per-track Stat/cloud requests — and mpv's
// order matches the mirror, so Next from a mid-folder click
// lands on the neighbouring track.
func TestPlayAudioBigFolderVirtualQueue(t *testing.T) {
	fakeMpvEnv(t, "")
	db := openPlayerDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	md := &memDeps{
		files: map[string]*memFile{},
		dirs:  map[string][]DirEntry{},
	}
	for i := 0; i < 500; i++ {
		ref := "song" + pad3(i) + ".mp3"
		md.files[ref] = &memFile{name: ref, size: 1000 + int64(i), mtime: now}
		md.dirs["big"] = append(md.dirs["big"], DirEntry{Name: ref, Ref: ref, Size: 1000 + int64(i), ModTime: now})
	}
	s := NewWithOptions(md.deps(t, db), Options{ExtraArgs: []string{"--vo=null", "--ao=null"}})
	defer s.Shutdown()
	if err := s.PlayAudio(context.Background(), "m1", "song250.mp3", "big", false); err != nil {
		t.Fatalf("PlayAudio(big folder): %v", err)
	}
	st := s.State()
	if len(st.Playlist) != 500 {
		t.Fatalf("playlist = %d items, want the full 500-track queue", len(st.Playlist))
	}
	if st.PlaylistPos != 250 || st.Playlist[250].Ref != "song250.mp3" {
		t.Fatalf("pos = %d ref = %q, want 250/song250.mp3", st.PlaylistPos, st.Playlist[st.PlaylistPos].Ref)
	}
	md.mu.Lock()
	sized, plain := len(md.sizedMinted), len(md.minted)
	md.mu.Unlock()
	if sized != 500 || plain != 0 {
		t.Fatalf("minted sized=%d plain=%d, want 500/0 (no per-track Stat path)", sized, plain)
	}
	if err := s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	waitState(t, s, 5*time.Second, "next track is the neighbour", func(st PlayerState) bool {
		return st.PlaylistPos == 251 && st.Ref == "song251.mp3"
	})
	if err := s.Prev(); err != nil {
		t.Fatalf("Prev: %v", err)
	}
	waitState(t, s, 5*time.Second, "prev track is the neighbour", func(st PlayerState) bool {
		return st.PlaylistPos == 250 && st.Ref == "song250.mp3"
	})
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func pad3(i int) string {
	s := "000"
	n := i
	for k := 2; k >= 0 && n > 0; k-- {
		s = s[:k] + string(rune('0'+n%10)) + s[k+1:]
		n /= 10
	}
	return s
}
