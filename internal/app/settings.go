// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/coldstart"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/sync"
	"github.com/luckzk/zy-drive/internal/transfer"
	"github.com/luckzk/zy-drive/internal/version"
)

// Settings is the whole user-facing settings surface, persisted as
// key/value rows in the pre-existing `settings` table (see
// internal/cache/settings.go — no new table was needed). The frontend
// loads it once at startup and saves it from the Settings page; a
// restart reloads the same rows, so theme/language/download folder
// and the sync defaults all survive.
//
// Fields the engine cannot honour yet are still stored, and the UI
// says so instead of pretending: SyncConflict has a single
// implemented value ("keep-both", the frozen V0.1 rule in
// internal/sync/conflict.go: newer keeps the name, the other copy is
// kept as a conflict copy); anything else is rejected here.
// SyncConcurrency / SyncSpeedLimitKBps are wired since V0.9.0:
// ApplyTransferSettings pushes them into the transfer worker and
// the sync runner live (see settings.go).
type Settings struct {
	Theme              string             `json:"theme"`              // light | dark
	Language           string             `json:"language"`           // zh | en
	DownloadDir        string             `json:"downloadDir"`        // default download folder, "" = unset
	SyncCompare        domain.CompareMode `json:"syncCompare"`        // size+time | size | checksum
	SyncConcurrency    int                `json:"syncConcurrency"`    // 1..16, wired into the sync engine + transfer worker (V0.9.0)
	SyncSpeedLimitKBps int                `json:"syncSpeedLimitKBps"` // 0 = unlimited; global cap across all transfers (V0.9.0)
	SyncConflict       string             `json:"syncConflict"`       // keep-both (only implemented value)
	// Sync delete safety (roadmap §20/§22, v0.20.0): the delete
	// switch defaults OFF — a sync never deletes unless the
	// user turns it on (globally here, or per job). The gate
	// thresholds are the §22 trip lines (count / % of target
	// files); both are editable in Settings → 同步默认.
	SyncDeleteDefault        bool `json:"syncDeleteDefault"`        // global delete switch, default false
	SyncDeleteGateMaxCount   int  `json:"syncDeleteGateMaxCount"`   // > this many deletes trips the gate, default 20
	SyncDeleteGateMaxPercent int  `json:"syncDeleteGateMaxPercent"` // > this % of target files trips the gate, default 10
	// SyncScanConcurrency (v0.72.34): how many folder List
	// calls a sync scan (both sides together) and the
	// parent-dir creation run at once, 1–8, default 1.
	// Parallel listing speeds nested trees but can trip
	// provider 429s, so the user owns the trade-off.
	SyncScanConcurrency int `json:"syncScanConcurrency"`
	// Proxy (Settings -> Network, 2026-11-25): where outbound
	// traffic goes. system (default) = macOS system proxy when
	// detected, else HTTP(S)_PROXY env vars; manual = the two
	// addresses below; direct = no proxy at all. Saved as
	// proxy.mode / proxy.http / proxy.socks5. Applies
	// immediately on save — the shared netproxy transport reads
	// the current config per request, no restart.
	ProxyMode   string `json:"proxyMode"`   // system | manual | direct
	ProxyHTTP   string `json:"proxyHttp"`   // manual HTTP proxy, "host:port" or full URL
	ProxySOCKS5 string `json:"proxySocks5"` // manual SOCKS5 proxy, "host:port" or full URL
	// Preview cache (Settings → 缓存， v0.9.1): the cap for
	// downloaded "open with system app" copies, in MB — one of
	// 512 / 1024 / 2048 / 5120, default 2048. ClearOnExit wipes
	// the cache when the app quits (mygo has no OnExit hook, so
	// main runs it after App.Run returns); default off.
	PreviewCacheLimitMB     int  `json:"previewCacheLimitMB"`
	PreviewCacheClearOnExit bool `json:"previewCacheClearOnExit"`
	// Gallery thumbnail cache (Settings → 缓存）: cap for
	// locally generated / Box-bytes thumbnails, MB — one of
	// 256 / 512 / 1024 / 2048, default 1024. Stored as
	// "gallery.thumb_cache_limit_mb".
	GalleryThumbCacheLimitMB int `json:"galleryThumbCacheLimitMB"`
	// Mount content cache + small-file prefetch (Settings →
	// 缓存， 2026-12-29): opening a mounted folder warms its
	// small files into a local cache so first open is
	// instant; materialised copies stay cached under an LRU
	// cap. Stored as fp.content_* keys, read directly by
	// the fpapi daemon (helper included) — see
	// internal/fpapi/contentcache.go.
	ContentPrefetchEnabled     bool `json:"contentPrefetchEnabled"`
	ContentPrefetchThresholdKB int  `json:"contentPrefetchThresholdKB"` // 256/512/1024/2048/5120, default 1024
	ContentCacheLimitMB        int  `json:"contentCacheLimitMB"`        // 256/512/1024/2048/5120, default 1024
	// GalleryShowVideos is the gallery toolbar's 展示视频
	// switch: off leaves only photos in the stream (counts
	// follow). Default on. Stored as "gallery.show_videos".
	GalleryShowVideos bool `json:"galleryShowVideos"`
	// Cross-mount live search (Settings → 搜索， v0.21.0,
	// roadmap §21): the master switch for live (server-side)
	// search across mounts. Off means every mount searches
	// only its local filename index. Default on. Stored as
	// the "search.cross_mount_live" key ("1"/"0"); the
	// per-mount switches live in each mount's config map
	// ("search_live"), not here.
	SearchCrossMountLive bool `json:"searchCrossMountLive"`
	// Built-in player (v0.60.0): the mpv binary path ("" =
	// auto-discover: PATH, then the Homebrew locations) and
	// whether to use mpv's own OSC instead of the ZyDrive
	// Lua script. Stored as "player.mpv_path" /
	// "player.builtin_osc".
	MpvPath          string `json:"mpvPath"`
	PlayerBuiltinOSC bool   `json:"playerBuiltinOsc"`
	// Music player ReplayGain (v0.62.0 M2): per-track volume
	// normalisation for audio sessions — "track" (default),
	// "album" or "off". Stored as "player.replaygain". Read
	// at mpv spawn time: changing it applies to the next
	// playback, not the running one (the flag is baked into
	// the per-session command line; see player.spawnArgs).
	PlayerReplayGain string `json:"playerReplayGain"`
	// DefaultPlayer is the video double-click / "打开" target:
	// "" = the built-in mpv player (the default, unchanged
	// behaviour), otherwise an external player ID
	// (movist-pro / infuse / iina / vlc / quicktime, see
	// external_player.go). Stored as "player.default". A
	// default whose player is not installed, or that cannot
	// play the format (QuickTime + mkv), falls back to the
	// built-in player with a Toast — never a silent failure.
	DefaultPlayer string `json:"defaultPlayer"`
	// Image-host target (menu-bar full version): the mount
	// the 图床 page / menu-bar clipboard upload sends to,
	// and the remembered folder per mount (mountID ->
	// folder ref). These used to live only in the
	// frontend's localStorage, which the native menu bar
	// cannot read, so they moved into Settings: the 图床
	// page writes them via getSettings + saveSettings and
	// the menu bar reads them back through MenuBarStatus.
	// Stored as "imagehost.mount_id" / "imagehost.folders"
	// (the map as one JSON object). "" mount = never
	// picked; a missing folder entry means the default
	// folder (see menubar.go). GetSettings always returns
	// a non-nil map so JSON consumers see {} not null.
	ImageHostMountID string            `json:"imageHostMountId"`
	ImageHostFolders map[string]string `json:"imageHostFolders"`
}

// DefaultSettings is what a fresh install (or a missing key) gets.
func DefaultSettings() Settings {
	return Settings{
		Theme:                      "light",
		Language:                   "zh",
		DownloadDir:                "",
		SyncCompare:                domain.CompareSizeTime,
		SyncConcurrency:            4,
		SyncSpeedLimitKBps:         0,
		SyncConflict:               "keep-both",
		SyncDeleteDefault:          false,
		SyncDeleteGateMaxCount:     sync.DefaultDeleteGateMaxCount,
		SyncDeleteGateMaxPercent:   sync.DefaultDeleteGateMaxPercent,
		SyncScanConcurrency:        1,
		ProxyMode:                  string(netproxy.ModeSystem),
		ProxyHTTP:                  "",
		ProxySOCKS5:                "",
		PreviewCacheLimitMB:        previewCacheLimitDefaultMB,
		PreviewCacheClearOnExit:    false,
		GalleryThumbCacheLimitMB:   galleryThumbDefaultLimitMB,
		ContentPrefetchEnabled:     true,
		ContentPrefetchThresholdKB: 1024,
		ContentCacheLimitMB:        1024,
		GalleryShowVideos:          true,
		SearchCrossMountLive:       true,
		MpvPath:                    "",
		PlayerBuiltinOSC:           false,
		PlayerReplayGain:           "track",
		DefaultPlayer:              "",
		ImageHostMountID:           "",
		ImageHostFolders:           map[string]string{},
	}
}

func (a *App) getSetting(key string) (string, bool) {
	if a.DB == nil {
		return "", false
	}
	v, ok, err := a.DB.GetSetting(key)
	if err != nil {
		return "", false
	}
	return v, ok
}

// GetSettings loads settings, applying defaults for keys that were
// never saved or hold an unknown value. It never errors on a missing
// key: an unset setting is a default, not a failure.
func (a *App) GetSettings() (Settings, error) {
	s := DefaultSettings()
	if a.DB == nil {
		return s, nil
	}
	if v, ok := a.getSetting("theme"); ok && (v == "light" || v == "dark") {
		s.Theme = v
	}
	if v, ok := a.getSetting("language"); ok && (v == "zh" || v == "en") {
		s.Language = v
	}
	if v, ok := a.getSetting("download_dir"); ok {
		s.DownloadDir = v
	}
	if v, ok := a.getSetting("sync.compare"); ok {
		switch domain.CompareMode(v) {
		case domain.CompareSizeTime, domain.CompareSize, domain.CompareChecksum:
			s.SyncCompare = domain.CompareMode(v)
		}
	}
	if v, ok := a.getSetting("sync.concurrency"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 16 {
			s.SyncConcurrency = n
		}
	}
	if v, ok := a.getSetting("sync.speed_limit_kbps"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			s.SyncSpeedLimitKBps = n
		}
	}
	if v, ok := a.getSetting("sync.conflict"); ok && v == "keep-both" {
		s.SyncConflict = v
	}
	if v, ok := a.getSetting("sync.delete_default"); ok {
		s.SyncDeleteDefault = v == "1"
	}
	if v, ok := a.getSetting("sync.delete_gate_max_count"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 100000 {
			s.SyncDeleteGateMaxCount = n
		}
	}
	if v, ok := a.getSetting("sync.delete_gate_max_percent"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 100 {
			s.SyncDeleteGateMaxPercent = n
		}
	}
	if v, ok := a.getSetting("sync.scan_concurrency"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 8 {
			s.SyncScanConcurrency = n
		}
	}
	if v, ok := a.getSetting("proxy.mode"); ok {
		switch v {
		case string(netproxy.ModeSystem), string(netproxy.ModeManual), string(netproxy.ModeDirect):
			s.ProxyMode = v
		}
	}
	if v, ok := a.getSetting("proxy.http"); ok {
		s.ProxyHTTP = v
	}
	if v, ok := a.getSetting("proxy.socks5"); ok {
		s.ProxySOCKS5 = v
	}
	if v, ok := a.getSetting("preview.cache_limit_mb"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			switch n {
			case 512, 1024, 2048, 5120:
				s.PreviewCacheLimitMB = n
			}
		}
	}
	if v, ok := a.getSetting("preview.cache_clear_on_exit"); ok {
		s.PreviewCacheClearOnExit = v == "1"
	}
	if v, ok := a.getSetting("gallery.thumb_cache_limit_mb"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			switch n {
			case 256, 512, 1024, 2048:
				s.GalleryThumbCacheLimitMB = n
			}
		}
	}
	if v, ok := a.getSetting("fp.content_prefetch_enabled"); ok {
		s.ContentPrefetchEnabled = v == "1"
	}
	if v, ok := a.getSetting("fp.content_prefetch_threshold_kb"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			switch n {
			case 256, 512, 1024, 2048, 5120:
				s.ContentPrefetchThresholdKB = n
			}
		}
	}
	if v, ok := a.getSetting("fp.content_cache_limit_mb"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			switch n {
			case 256, 512, 1024, 2048, 5120:
				s.ContentCacheLimitMB = n
			}
		}
	}
	if v, ok := a.getSetting("gallery.show_videos"); ok {
		s.GalleryShowVideos = v == "1"
	}
	if v, ok := a.getSetting("search.cross_mount_live"); ok {
		s.SearchCrossMountLive = v == "1"
	}
	if v, ok := a.getSetting("player.mpv_path"); ok {
		s.MpvPath = v
	}
	if v, ok := a.getSetting("player.builtin_osc"); ok {
		s.PlayerBuiltinOSC = v == "1"
	}
	if v, ok := a.getSetting("player.replaygain"); ok {
		switch v {
		case "track", "album", "off":
			s.PlayerReplayGain = v
		}
	}
	if v, ok := a.getSetting("player.default"); ok && validDefaultPlayer(v) {
		s.DefaultPlayer = v
	}
	if v, ok := a.getSetting("imagehost.mount_id"); ok {
		s.ImageHostMountID = v
	}
	if v, ok := a.getSetting("imagehost.folders"); ok && v != "" {
		folders := map[string]string{}
		if err := json.Unmarshal([]byte(v), &folders); err != nil {
			// A corrupt row must not break every settings
			// load: fall back to no remembered folders
			// (the default folder applies) and say so in
			// the log, never in the UI.
			log.Printf("app: imagehost.folders unreadable, ignoring: %v", err)
		} else if folders != nil {
			s.ImageHostFolders = folders
		}
	}
	return s, nil
}

// SaveSettings validates and persists the whole settings struct.
// The download folder is checked against the real filesystem here:
// it must exist and be a directory, so a typo never gets saved.
func (a *App) SaveSettings(s Settings) error {
	if s.Theme != "light" && s.Theme != "dark" {
		return fmt.Errorf("app: 主题不对，请重新选一次")
	}
	if s.Language != "zh" && s.Language != "en" {
		return fmt.Errorf("app: 语言不对，请重新选一次")
	}
	switch s.SyncCompare {
	case domain.CompareSizeTime, domain.CompareSize, domain.CompareChecksum:
	default:
		return fmt.Errorf("app: 比较方式不对，请重新选一次")
	}
	if s.SyncConcurrency < 1 || s.SyncConcurrency > 16 {
		return fmt.Errorf("app: 并发数要在 1–16 之间")
	}
	if s.SyncSpeedLimitKBps < 0 {
		return fmt.Errorf("app: 限速不能是负数")
	}
	if s.SyncConflict != "keep-both" {
		return fmt.Errorf("app: 冲突处理只有“保留双方”已实现，其他策略在后续版本提供")
	}
	// An empty ReplayGain (old clients, hand-built structs)
	// is the default, not an error — same rule as the other
	// zero-value fields above. An unknown value is refused:
	// the player would silently fall back to "track" and the
	// UI would show a mode that is not in effect.
	if s.PlayerReplayGain == "" {
		s.PlayerReplayGain = "track"
	}
	switch s.PlayerReplayGain {
	case "track", "album", "off":
	default:
		return fmt.Errorf("app: 音量归一只能是“单曲”、“专辑”或“关”")
	}
	if !validDefaultPlayer(s.DefaultPlayer) {
		return fmt.Errorf("app: 默认播放器不对，请重新选一次")
	}
	// A zero gate value (old clients, hand-built structs) is the
	// default, not an error — same rule as the cache limits above.
	if s.SyncDeleteGateMaxCount == 0 {
		s.SyncDeleteGateMaxCount = sync.DefaultDeleteGateMaxCount
	}
	if s.SyncDeleteGateMaxCount < 1 || s.SyncDeleteGateMaxCount > 100000 {
		return fmt.Errorf("app: 删除安全闸数量上限要在 1–100000 之间")
	}
	if s.SyncDeleteGateMaxPercent == 0 {
		s.SyncDeleteGateMaxPercent = sync.DefaultDeleteGateMaxPercent
	}
	if s.SyncDeleteGateMaxPercent < 1 || s.SyncDeleteGateMaxPercent > 100 {
		return fmt.Errorf("app: 删除安全闸比例上限要在 1–100%% 之间")
	}
	// Zero (old clients) is the default 1, not an error.
	if s.SyncScanConcurrency == 0 {
		s.SyncScanConcurrency = 1
	}
	if s.SyncScanConcurrency < 1 || s.SyncScanConcurrency > 8 {
		return fmt.Errorf("app: 扫描并行数要在 1–8 之间")
	}
	switch s.GalleryThumbCacheLimitMB {
	case 0:
		s.GalleryThumbCacheLimitMB = galleryThumbDefaultLimitMB
	case 256, 512, 1024, 2048:
	default:
		return fmt.Errorf("app: 画廊缩略图缓存上限只能是 256 MB、512 MB、1 GB 或 2 GB")
	}
	if s.ContentPrefetchThresholdKB == 0 && s.ContentCacheLimitMB == 0 {
		// Old client predating these fields: keep stored
		// values instead of resetting the switch to off.
		if stored, err := a.GetSettings(); err == nil {
			s.ContentPrefetchEnabled = stored.ContentPrefetchEnabled
			s.ContentPrefetchThresholdKB = stored.ContentPrefetchThresholdKB
			s.ContentCacheLimitMB = stored.ContentCacheLimitMB
		} else {
			s.ContentPrefetchEnabled = true
			s.ContentPrefetchThresholdKB = 1024
			s.ContentCacheLimitMB = 1024
		}
	}
	switch s.ContentPrefetchThresholdKB {
	case 256, 512, 1024, 2048, 5120:
	default:
		return fmt.Errorf("app: 小文件预取阈值只能是 256 KB、512 KB、1 MB、2 MB 或 5 MB")
	}
	switch s.ContentCacheLimitMB {
	case 256, 512, 1024, 2048, 5120:
	default:
		return fmt.Errorf("app: 挂载内容缓存上限只能是 256 MB、512 MB、1 GB、2 GB 或 5 GB")
	}
	switch s.PreviewCacheLimitMB {
	case 0:
		// An empty value (old clients, hand-built structs) is the
		// default, not an error.
		s.PreviewCacheLimitMB = previewCacheLimitDefaultMB
	case 512, 1024, 2048, 5120:
	default:
		return fmt.Errorf("app: 预览缓存上限只能是 500 MB、1 GB、2 GB 或 5 GB")
	}
	// An empty mode (old clients, hand-built structs) is the
	// system default, not an error.
	if s.ProxyMode == "" {
		s.ProxyMode = string(netproxy.ModeSystem)
	}
	proxyCfg := netproxy.Config{Mode: netproxy.Mode(s.ProxyMode), HTTP: s.ProxyHTTP, SOCKS5: s.ProxySOCKS5}
	if err := proxyCfg.Validate(); err != nil {
		return err
	}
	// Normalize manual addresses before persisting, so the
	// stored value is always the canonical "scheme://host:port".
	if s.ProxyMode == string(netproxy.ModeManual) {
		if addr, err := netproxy.NormalizeAddr(s.ProxyHTTP, "http"); err == nil {
			s.ProxyHTTP = addr
			proxyCfg.HTTP = addr
		}
		if addr, err := netproxy.NormalizeAddr(s.ProxySOCKS5, "socks5"); err == nil {
			s.ProxySOCKS5 = addr
			proxyCfg.SOCKS5 = addr
		}
	}
	if dir := strings.TrimSpace(s.DownloadDir); dir != "" {
		if err := checkDownloadDir(dir); err != nil {
			return err
		}
		s.DownloadDir = dir
	} else {
		s.DownloadDir = ""
	}
	if a.DB == nil {
		return fmt.Errorf("app: 数据库还没初始化，设置保存不了")
	}
	// Image-host target zero-value rule: SaveSettings is a
	// whole-struct save, so an old client that predates
	// these fields sends mount "" + folders nil and must
	// not wipe the stored target. A nil map therefore
	// keeps the stored map (a stale settings-page cache
	// cannot clear the remembered folders either), and
	// nil map + empty mount keeps the stored mount too.
	// A new client that really clears the target sends a
	// non-nil map (it loaded one from GetSettings) with
	// mount "", which clears the mount and keeps whatever
	// folders it sent — {} clears them for real.
	imageHostMountID := s.ImageHostMountID
	imageHostFolders := s.ImageHostFolders
	if imageHostFolders == nil {
		if stored, err := a.GetSettings(); err == nil {
			imageHostFolders = stored.ImageHostFolders
			if imageHostMountID == "" {
				imageHostMountID = stored.ImageHostMountID
			}
		} else {
			imageHostFolders = map[string]string{}
		}
	}
	imageHostFoldersJSON, err := json.Marshal(imageHostFolders)
	if err != nil {
		return fmt.Errorf("app: 图床文件夹保存不了，请重试")
	}
	kv := map[string]string{
		"theme":                 s.Theme,
		"language":              s.Language,
		"download_dir":          s.DownloadDir,
		"sync.compare":          string(s.SyncCompare),
		"sync.concurrency":      strconv.Itoa(s.SyncConcurrency),
		"sync.speed_limit_kbps": strconv.Itoa(s.SyncSpeedLimitKBps),
		"sync.conflict":         s.SyncConflict,
		"sync.delete_default": func() string {
			if s.SyncDeleteDefault {
				return "1"
			}
			return "0"
		}(),
		"sync.delete_gate_max_count":   strconv.Itoa(s.SyncDeleteGateMaxCount),
		"sync.delete_gate_max_percent": strconv.Itoa(s.SyncDeleteGateMaxPercent),
		"sync.scan_concurrency":        strconv.Itoa(s.SyncScanConcurrency),
		"proxy.mode":                   s.ProxyMode,
		"proxy.http":                   s.ProxyHTTP,
		"proxy.socks5":                 s.ProxySOCKS5,
		"preview.cache_limit_mb":       strconv.Itoa(s.PreviewCacheLimitMB),
		"gallery.thumb_cache_limit_mb": strconv.Itoa(s.GalleryThumbCacheLimitMB),
		"fp.content_prefetch_enabled": func() string {
			if s.ContentPrefetchEnabled {
				return "1"
			}
			return "0"
		}(),
		"fp.content_prefetch_threshold_kb": strconv.Itoa(s.ContentPrefetchThresholdKB),
		"fp.content_cache_limit_mb":        strconv.Itoa(s.ContentCacheLimitMB),
		"gallery.show_videos": func() string {
			if s.GalleryShowVideos {
				return "1"
			}
			return "0"
		}(),
		"preview.cache_clear_on_exit": func() string {
			if s.PreviewCacheClearOnExit {
				return "1"
			}
			return "0"
		}(),
		"search.cross_mount_live": func() string {
			if s.SearchCrossMountLive {
				return "1"
			}
			return "0"
		}(),
		"imagehost.mount_id": imageHostMountID,
		"imagehost.folders":  string(imageHostFoldersJSON),
		"player.mpv_path":    s.MpvPath,
		"player.replaygain":  s.PlayerReplayGain,
		"player.default":     s.DefaultPlayer,
		"player.builtin_osc": func() string {
			if s.PlayerBuiltinOSC {
				return "1"
			}
			return "0"
		}(),
	}
	for k, v := range kv {
		if err := a.DB.SetSetting(k, v); err != nil {
			return err
		}
	}
	// Apply immediately: the next outbound request already uses
	// the new proxy (Validate passed above, so this cannot fail
	// for a config reason).
	if err := netproxy.Configure(proxyCfg); err != nil {
		return err
	}
	// And the transfer engine: concurrency + speed limit take
	// effect for the next transfer / sync run, no restart.
	a.ApplyTransferSettings()
	sync.SetScanConcurrency(s.SyncScanConcurrency)
	// And the preview cache: shrinking the limit trims to the new
	// cap right away (a cache failure here is best-effort — the
	// settings themselves are already saved, and the next cache
	// use trims again).
	if pc, err := a.previewCacheManager(); err == nil {
		pc.mu.Lock()
		_ = pc.trimLocked(s.PreviewCacheLimitMB)
		pc.mu.Unlock()
	}
	if svc, err := a.galleryThumbs(); err == nil {
		svc.trim(int64(s.GalleryThumbCacheLimitMB) << 20)
	}
	// Shrinking the mount content cache trims it now, not
	// at the next store.
	a.trimContentCache(s.ContentCacheLimitMB)
	// The menu aggregate embeds settings (图床 target): a
	// save must show on the next menu pull, not after the
	// cache TTL.
	a.invalidateMenuStatusCache()
	return nil
}

// DeletePolicy resolves the engine-side delete policy from the
// stored settings (§20/§22): the global switch plus the gate
// thresholds. Defaults apply when nothing was ever saved.
func (a *App) DeletePolicy() sync.DeletePolicy {
	s, err := a.GetSettings()
	if err != nil {
		return sync.DefaultDeletePolicy()
	}
	return sync.DeletePolicy{
		Enabled:        s.SyncDeleteDefault,
		GateMaxCount:   s.SyncDeleteGateMaxCount,
		GateMaxPercent: s.SyncDeleteGateMaxPercent,
	}.Normalize()
}

// DeletePolicyFor resolves the policy for one job: the per-job
// DeleteEnabled override wins when set, otherwise the global
// switch. The returned policy's Enabled is the effective value;
// the thresholds always come from the global settings.
func (a *App) DeletePolicyFor(job *domain.SyncJob) sync.DeletePolicy {
	p := a.DeletePolicy()
	p.Enabled = job.DeletesAllowed(p.Enabled)
	return p
}

// ApplyTransferSettings pushes the stored sync concurrency and
// speed limit into the transfer worker and the shared rate limiter
// (V0.9.0 — these used to be saved but ignored). It is safe to
// call before the worker exists (tests, Agent before startup):
// the limiter is still created, and RunJob reads the same values
// from Settings each run. The limit is a global cap shared by all
// concurrent transfers — one setting, one ceiling — so a 1 MB/s
// limit with 4-way concurrency still totals 1 MB/s, not 4.
//
// Drime caution: Drime 429s can cost a ~15-hour penalty ban, so
// the default concurrency stays 4 (the Settings default) and the
// UI warns before raising it; the engine itself never retries a
// 429 in a loop (see the Drime driver).
func (a *App) ApplyTransferSettings() {
	s, err := a.GetSettings()
	if err != nil {
		return
	}
	// Scan parallelism rides along (v0.72.34): applied at
	// startup and on every settings save.
	sync.SetScanConcurrency(s.SyncScanConcurrency)
	conc := s.SyncConcurrency
	if conc < 1 {
		conc = 1
	}
	if conc > 16 {
		conc = 16
	}
	if a.Worker != nil {
		a.Worker.SetConcurrency(conc)
	}
	if a.transferLimiter == nil {
		a.transferLimiter = transfer.NewLimiter(int64(s.SyncSpeedLimitKBps) * 1024)
	} else {
		a.transferLimiter.SetRate(int64(s.SyncSpeedLimitKBps) * 1024)
	}
	if a.Worker != nil {
		a.Worker.SetLimiter(a.transferLimiter)
	}
}

// transferEngineSettings returns the concurrency and limiter the
// sync runner should use for the next run (live Settings values,
// defaults when nothing was ever saved).
func (a *App) transferEngineSettings() (int, *transfer.Limiter) {
	s, err := a.GetSettings()
	if err != nil {
		return 4, nil
	}
	conc := s.SyncConcurrency
	if conc < 1 {
		conc = 1
	}
	if conc > 16 {
		conc = 16
	}
	if a.transferLimiter == nil {
		a.transferLimiter = transfer.NewLimiter(int64(s.SyncSpeedLimitKBps) * 1024)
	}
	return conc, a.transferLimiter
}

// ApplyProxySettings reads the stored proxy settings and applies
// them to the shared transport. Called once at startup (after the
// DB opens, before LoadMounts) so a saved manual proxy is live
// from the first request; SaveSettings applies the same way.
func (a *App) ApplyProxySettings() error {
	s, err := a.GetSettings()
	if err != nil {
		return err
	}
	return netproxy.Configure(netproxy.Config{
		Mode:   netproxy.Mode(s.ProxyMode),
		HTTP:   s.ProxyHTTP,
		SOCKS5: s.ProxySOCKS5,
	})
}

// CheckDownloadDir reports whether a path exists and is a directory.
// The Settings page calls it for instant feedback before saving.
func (a *App) CheckDownloadDir(path string) error {
	return checkDownloadDir(strings.TrimSpace(path))
}

func checkDownloadDir(path string) error {
	if path == "" {
		return fmt.Errorf("app: 请先填一个文件夹路径")
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("app: 请填绝对路径，以 / 开头")
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("app: 这个文件夹不存在：%s", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("app: 这不是一个文件夹：%s", path)
	}
	return nil
}

// VersionInfo is the About section: backend + protocol versions
// from the Go build. The frontend version is a frontend constant
// (frontend/src/version.ts); the two are displayed side by side.
type VersionInfo struct {
	Backend  string `json:"backend"`
	Protocol string `json:"protocol"`
	Engine   string `json:"engine"`
}

// GetVersions returns the backend's own versions.
func (a *App) GetVersions() VersionInfo {
	coldstart.Mark("first-rpc")
	return VersionInfo{
		Backend:  version.AppVersion,
		Protocol: version.ProtocolVersion,
		Engine:   version.EngineVersion,
	}
}

// --- File picker (mygo) ---
//
// Same hook shape as the open-at-login hooks above: internal/app
// must not import mygo, so cmd/desktop installs a hook that calls
// mygo.Dialog.Open (native NSOpenPanel sheet on macOS). Without
// the hook — dev shell, tests, plain browser — the picker reports
// itself unavailable instead of the UI showing a dead button.
func (a *App) SetPickFilesHook(pick func(ctx context.Context) ([]string, error)) {
	a.pickFiles = pick
}

// PickFiles opens the system's file picker and returns the chosen
// absolute paths, or nil when the user cancels.
func (a *App) PickFiles(ctx context.Context) ([]string, error) {
	if a.pickFiles == nil {
		return nil, fmt.Errorf("app: 文件选择器在当前运行方式下不可用（需要在 ZyDrive 桌面窗口里打开）")
	}
	return a.pickFiles(ctx)
}

// SetPickFoldersHook installs the folder picker (v0.32.0, upload
// folder): same hook shape as SetPickFilesHook, so internal/app
// stays mygo-free and cmd/desktop is the only bridge.
func (a *App) SetPickFoldersHook(pick func(ctx context.Context) ([]string, error)) {
	a.pickFolders = pick
}

// PickFolders opens the system's folder picker and returns the
// chosen absolute directory paths, or nil when the user cancels.
// The paths feed the same UploadTargetDialog → UploadFiles flow
// as PickFiles: UploadFiles already walks directories recursively
// (expandDrop), so no new upload path was needed.
func (a *App) PickFolders(ctx context.Context) ([]string, error) {
	if a.pickFolders == nil {
		return nil, fmt.Errorf("app: 文件夹选择器在当前运行方式下不可用（需要在 ZyDrive 桌面窗口里打开）")
	}
	return a.pickFolders(ctx)
}

// --- Exit confirmation ---
//
// Same hook shape as the picker above: internal/app must not
// import mygo, so cmd/desktop installs a hook that calls
// mygo.App.Quit, and registers OnBeforeQuit (plus the main
// window's OnClose, for the red-X close — the window is gone
// before OnBeforeQuit runs) to ask the frontend first
// (cmd/desktop/mygo.go). The flow: Quit requested ->
// OnBeforeQuit prevents it and emits "zydrive:exit-request" ->
// the frontend shows the exit dialog -> the user's decision
// comes back through DesktopService.ConfirmExit below.
func (a *App) SetQuitHook(quit func()) {
	a.quitHook = quit
}

// ConfirmExit receives the exit dialog's decision. quit=false
// ("留在应用里" / "不退出，继续等待") does nothing — the dialog
// is already closed on the frontend side. quit=true sets the
// exit-confirmed flag FIRST and then quits: without the flag the
// second Quit would trip OnBeforeQuit again and be blocked by
// its own interception. Without a hook (dev shell, tests) a true
// decision only sets the flag and does nothing.
func (a *App) ConfirmExit(quit bool) {
	log.Printf("exit: ConfirmExit quit=%v", quit)
	if !quit {
		return
	}
	a.exitMu.Lock()
	a.exitConfirmed = true
	hook := a.quitHook
	a.exitMu.Unlock()
	if hook != nil {
		hook()
	}
}

// ExitSummary aggregates everything an exit confirmation must
// warn about: everything on this process that quitting would
// kill mid-flight — sync runs, transfers, external-player
// streams (the player loses its loopback link), 用其他应用打开
// downloads, and 图床 uploads. Agent runs are not counted:
// they keep running on the Agent.
type ExitSummary struct {
	RunningSyncJobs     int `json:"runningSyncJobs"`
	ActiveTransfers     int `json:"activeTransfers"`
	ExternalPlaybacks   int `json:"externalPlaybacks"`
	SystemOpenDownloads int `json:"systemOpenDownloads"`
	ImageHostUploads    int `json:"imageHostUploads"`
}

// Total is every in-flight thing the exit dialog warns about;
// zero means quitting interrupts nothing.
func (s ExitSummary) Total() int {
	return s.RunningSyncJobs + s.ActiveTransfers + s.ExternalPlaybacks +
		s.SystemOpenDownloads + s.ImageHostUploads
}

// ExitSummary reports the aggregate exit state.
func (a *App) ExitSummary() ExitSummary {
	a.runningMu.Lock()
	jobs := len(a.runningJobs)
	a.runningMu.Unlock()
	transfers := 0
	if a.Queue != nil {
		for _, t := range a.Queue.List() {
			if t.Status == domain.TransferRunning || t.Status == domain.TransferQueued {
				transfers++
			}
		}
	}
	// Embedded mount uploads are transfers quitting kills
	// too: Finder edits uploading through the in-process FP
	// runtime die with the process, so they fold into
	// ActiveTransfers (the dialog's "传输正在进行" line).
	// With the resident helper (fpExternal) uploads survive
	// the quit and are not counted; with no runtime running
	// there is nothing in flight to count (a stale 'running'
	// row from a crash must not warn forever — the runtime
	// sweeps those at start).
	a.fpMu.Lock()
	embeddedFP := a.fp != nil && !a.fpExternal
	a.fpMu.Unlock()
	if embeddedFP && a.DB != nil {
		if n, err := a.DB.CountFPRunningUploads(); err == nil {
			transfers += n
		}
	}
	a.sysOpenMu.Lock()
	sysOpen := len(a.sysOpenJobs)
	a.sysOpenMu.Unlock()
	external := 0
	if a.pproxy != nil {
		external = a.pproxy.activeExternalStreams(time.Now())
	}
	return ExitSummary{
		RunningSyncJobs:     jobs,
		ActiveTransfers:     transfers,
		ExternalPlaybacks:   external,
		SystemOpenDownloads: sysOpen,
		ImageHostUploads:    int(a.imageHostUploads.Load()),
	}
}

// ExitConfirmed reports whether ConfirmExit(true) has run in this
// process. cmd/desktop's OnBeforeQuit reads it to let a confirmed
// quit through instead of intercepting it a second time.
func (a *App) ExitConfirmed() bool {
	a.exitMu.Lock()
	defer a.exitMu.Unlock()
	return a.exitConfirmed
}

// --- Open at login (mygo) ---
//
// internal/app must not import mygo (the app layer is UI-shell
// agnostic), so cmd/desktop installs two hooks at startup that call
// mygo.App.OpenAtLogin / SetOpenAtLogin on the main thread. Without
// hooks — dev shell, tests, or any non-mygo run — the setting
// honestly reports itself unavailable instead of pretending to work.
// mygo v0.10.0 (docs/app.md "Start at login"): macOS 13+ needs the
// packaged app bundle (login item); macOS 12 uses a launch agent;
// Linux writes an XDG autostart entry; Windows writes a Run entry.
func (a *App) SetLoginHooks(get func() (bool, error), set func(bool) error) {
	a.loginGet = get
	a.loginSet = set
}

// GetOpenAtLogin reports whether the app starts at login.
func (a *App) GetOpenAtLogin() (bool, error) {
	if a.loginGet == nil {
		return false, fmt.Errorf("app: 开机启动在当前运行方式下不可用（需要打包后的桌面应用）")
	}
	return a.loginGet()
}

// SetOpenAtLogin turns start-at-login on or off.
func (a *App) SetOpenAtLogin(on bool) error {
	if a.loginSet == nil {
		return fmt.Errorf("app: 开机启动在当前运行方式下不可用（需要打包后的桌面应用）")
	}
	return a.loginSet(on)
}
