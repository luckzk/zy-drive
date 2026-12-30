// SPDX-License-Identifier: MPL-2.0
// Package player is the built-in video player (v0.60.0, design
// docs/mpv-player-design.md): one mpv subprocess per playback
// session, driven over its JSON IPC Unix socket. Desktop-only —
// the Agent never imports this package.
//
// The service never talks to a provider directly. All cloud
// access arrives through Deps callbacks wired by internal/app
// (player.go), so this package stays free of the app layer and
// cannot create an import cycle.
package player

import (
	"context"
	"database/sql"
	"io"
	"time"
)

// DirEntry is one directory listing row, as the player needs it.
type DirEntry struct {
	Name    string
	Ref     string
	IsDir   bool
	Size    int64
	ModTime time.Time
}

// Deps is everything the player needs from the outside world.
// Every callback is wired by internal/app; tests substitute
// in-memory fakes.
type Deps struct {
	DB *sql.DB
	// PlaybackURL mints a playable URL for one file and returns
	// the URL plus its playback token (for revocation). The URL
	// must be fetchable by the mpv subprocess — internal/app
	// translates its preview-scheme token URL to the loopback
	// HTTP form before handing it here.
	PlaybackURL func(ctx context.Context, mountID, ref string) (url, token string, err error)
	// PlaybackURLSized mints like PlaybackURL but takes the
	// file's name/size from the directory listing instead of
	// Stat-ing the file again (v0.72.4). Optional: nil falls
	// back to PlaybackURL; a zero-size non-requested item is
	// skipped rather than Stat'ed. Audio and video queues
	// use it — on cloud189 one Stat re-lists the whole
	// parent folder, so minting a big folder item by item
	// was one huge listing per item.
	PlaybackURLSized func(ctx context.Context, mountID, ref, name string, size int64) (url, token string, err error)
	RevokeToken      func(token string)
	Browse           func(ctx context.Context, mountID, ref string) ([]DirEntry, error)
	// ListDir is a live (uncached) listing of one folder,
	// used by WatchList to validate every continue-watching
	// row in a folder with one listing instead of one Stat
	// per row (v0.72.5). Optional: nil keeps the per-row
	// Stat validation.
	ListDir  func(ctx context.Context, mountID, ref string) ([]DirEntry, error)
	Stat     func(ctx context.Context, mountID, ref string) (size int64, mtime time.Time, name string, err error)
	OpenRead func(ctx context.Context, mountID, ref string) (io.ReadCloser, error)
	// DownloadSubtitle downloads one subtitle file through the
	// preview cache and returns its local path.
	DownloadSubtitle func(ctx context.Context, mountID, ref string) (string, error)
	// MpvPath is the configured mpv path ("" = auto-discover).
	MpvPath func() string
	// ReplayGain is the configured ReplayGain mode for audio
	// sessions ("track" | "album" | "off", "" = "track").
	// Read at spawn time: changing the setting applies to the
	// next playback, not the running one — the flag is baked
	// into the per-session mpv command line (M2).
	ReplayGain func() string
	// UseBuiltinOSC reports whether mpv's own OSC is used
	// instead of the ZyDrive Lua script.
	UseBuiltinOSC func() bool
	Logf          func(format string, args ...any)
	// LocalRefCodec seals vault-mount playback refs at rest
	// (v0.71.0). Nil = store plaintext (tests / non-vault).
	LocalRefCodec *LocalRefCodec
}

// LocalRefCodec transforms playback_progress refs for vault
// mounts: Seal returns the stored (ref, dirRef) pair, Open
// reverses it, Token maps a plaintext ref to its stored key.
type LocalRefCodec struct {
	Seal  func(mountID, ref, dirRef string) (string, string, error)
	Open  func(mountID, storedRef, storedDirRef string) (string, string, error)
	Token func(mountID, ref string) string
}

// Options tunes a Service. Only NewWithOptions takes it; New
// uses the zero value.
type Options struct {
	// ExtraArgs are appended to the mpv command line (after the
	// built-in flags, before the media URL). Tests pass
	// --vo=null --ao=null here so a headless Linux VM can spawn
	// a real mpv without a display.
	ExtraArgs []string
}

// PlayerTrack is one subtitle or audio track. Source is "embedded"
// (from the file itself) or "external" (a sidecar file ZyDrive
// downloaded and sub-add'ed).
type PlayerTrack struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Lang   string `json:"lang"`
	Source string `json:"source"`
}

// AudioDevice is one mpv audio output device.
type AudioDevice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Chapter is one entry of the file's chapter list.
type Chapter struct {
	Time  float64 `json:"time"`
	Title string  `json:"title"`
}

// PlaylistItem is one queue entry. Duration is 0 until the item
// has played (mpv's playlist property carries no durations).
// Artist/Album are the played file's tags (music player, 待播
// rows): backfilled from mpv's metadata when the item plays.
// Unplayed items keep "" — the frontend treats empty as "no
// tags", never invented data.
type PlaylistItem struct {
	Name string `json:"name"`
	Ref  string `json:"ref"`
	// Size is the listing size, kept for sized minting
	// (v0.72.4); never sent to the frontend.
	Size     int64   `json:"-"`
	Duration float64 `json:"duration"`
	Done     bool    `json:"done"`
	Artist   string  `json:"artist,omitempty"`
	Album    string  `json:"album,omitempty"`
}

// ABLoop is the active A-B loop segment, in seconds.
type ABLoop struct {
	A float64 `json:"a"`
	B float64 `json:"b"`
}

// AudioMetadata is one audio file's embedded tags, from mpv's
// metadata property (music player M1, design §6). Keys are
// matched case-insensitively — tag writers disagree on case
// ("artist" vs "ARTIST") — and a missing tag stays "" (the
// frontend falls back to the file name, never a made-up value).
// Track is kept verbatim ("3/12" stays "3/12").
type AudioMetadata struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	Track  string `json:"track"`
	Date   string `json:"date"`
	Genre  string `json:"genre"`
}

// LyricLine is one synced lyric line (music player M1, design
// §7.3): the text that starts at TimeSec.
type LyricLine struct {
	TimeSec float64 `json:"timeSec"`
	Text    string  `json:"text"`
}

// PlayerState is the whole player state the frontend polls. Field
// names are frozen (the frontend binds to them); State() only
// reads in-memory state and never blocks on IPC.
type PlayerState struct {
	Active     bool    `json:"active"`
	Playing    bool    `json:"playing"`
	MountID    string  `json:"mountId"`
	Ref        string  `json:"ref"`
	Name       string  `json:"name"`
	Position   float64 `json:"position"`
	Duration   float64 `json:"duration"`
	Buffered   float64 `json:"buffered"`
	Speed      float64 `json:"speed"`
	Volume     float64 `json:"volume"`
	Muted      bool    `json:"muted"`
	Fullscreen bool    `json:"fullscreen"`
	OnTop      bool    `json:"onTop"`
	Loop       string  `json:"loop"`

	ABLoop *ABLoop `json:"abLoop,omitempty"`

	// Kind is the session mode (music player M1): "video" or
	// "audio". "" means no session is running — and the field
	// is omitted then, so the frontend's idle PlayerState
	// literal (client.ts) and its "missing kind as video"
	// fallback keep working: absent means "no session".
	Kind string `json:"kind,omitempty"`
	// Metadata is the current audio file's tags (audio only,
	// nil for video and when the file carries no tags).
	Metadata *AudioMetadata `json:"metadata,omitempty"`
	// Accent is the current song's theme colour, #rrggbb
	// (audio only): the album name — or the file name when
	// there is no album — hashed into a fixed palette, so the
	// same song always gets the same colour (design §6).
	// Omitted when empty (no session), like kind.
	Accent string `json:"accent,omitempty"`

	Subtitles           []PlayerTrack  `json:"subtitles"`
	Audios              []PlayerTrack  `json:"audios"`
	AudioDevices        []AudioDevice  `json:"audioDevices"`
	SubtitleID          string         `json:"subtitleId"`
	SecondarySubtitleID string         `json:"secondarySubtitleId"`
	AudioID             string         `json:"audioId"`
	AudioDeviceID       string         `json:"audioDeviceId"`
	PitchCorrection     bool           `json:"pitchCorrection"`
	SubtitleDelay       float64        `json:"subtitleDelay"`
	AudioDelay          float64        `json:"audioDelay"`
	SubtitleSize        int            `json:"subtitleSize"`
	SubtitlePos         int            `json:"subtitlePos"`
	Chapters            []Chapter      `json:"chapters"`
	Playlist            []PlaylistItem `json:"playlist"`
	PlaylistPos         int            `json:"playlistPos"`
	Shuffle             bool           `json:"shuffle"`
	Timer               string         `json:"timer"`
	TimerLeft           int            `json:"timerLeft"`

	Error string `json:"error,omitempty"`
	// ExitReason is why the last session ended without a Stop:
	// "播放器窗口已关闭" when mpv exited on its own (exit code
	// 0), "mpv 意外退出（退出码 N）…" when it crashed. Audio
	// sessions have no window, so theirs reads "音乐已停止"
	// instead. Empty while a session is active, and after a
	// Stop — the frontend shows it when a poll sees active
	// flip to false without the user pressing Stop.
	ExitReason   string `json:"exitReason,omitempty"`
	MpvInstalled bool   `json:"mpvInstalled"`
}

// PlayerResumeInfo is the resume-playback answer for one file: where
// playback stopped, and the folder to rebuild the playlist from.
type PlayerResumeInfo struct {
	MountID  string  `json:"mountId"`
	Ref      string  `json:"ref"`
	Name     string  `json:"name"`
	Position float64 `json:"position"`
	Duration float64 `json:"duration"`
	DirRef   string  `json:"dirRef"`
}

// PlayerWatchItem is one "继续观看" row.
type PlayerWatchItem struct {
	MountID  string  `json:"mountId"`
	Ref      string  `json:"ref"`
	Name     string  `json:"name"`
	Position float64 `json:"position"`
	Duration float64 `json:"duration"`
	DirRef   string  `json:"dirRef"`
}

// PlayerMpvStatus is the single return value of
// Service.MpvStatus / DesktopService.PlayerMpvStatus: the RPC layer
// allows one value plus an error, so the three fields travel as
// one struct. Path is the resolved mpv binary ("" when not
// found); Version is "0.37.0" style ("" when it cannot run).
type PlayerMpvStatus struct {
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
}
