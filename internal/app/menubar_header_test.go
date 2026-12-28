// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// TestMenuHeaderMatrix walks the header state table
// (menubar_header.go) row by row plus the combinations
// the 2026-12-28 audit named: never-ran / cancelled /
// interrupted / paused-or-failed transfers / mount error
// must never read as green idle-complete, and all-paused
// or waiting-confirm must never read as 正在同步. Idle
// appears only when every source is known and settled.
func TestMenuHeaderMatrix(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.Local)
	last := now.Add(-time.Hour)
	cases := []struct {
		name      string
		counts    menuCounts
		wantState string
		wantTone  string
		wantMain  string
		wantSub   []string
	}{
		{"no jobs, clean", menuCounts{}, "idle", "neutral", "空闲", nil},
		{"all succeeded", menuCounts{jobs: 2, succeeded: 2, mounted: 1},
			"idle", "neutral", "空闲 · 全部同步完成", []string{"上次同步"}},
		{"never ran", menuCounts{jobs: 1, neverRan: 1},
			"never-ran", "neutral", "还没运行过", nil},
		{"one never ran among succeeded", menuCounts{jobs: 2, succeeded: 1, neverRan: 1},
			"never-ran", "neutral", "还没运行过", nil},
		{"cancelled", menuCounts{jobs: 1, cancelled: 1},
			"cancelled", "neutral", "上次被取消", nil},
		{"interrupted", menuCounts{jobs: 1, interrupted: 1},
			"interrupted", "orange", "上次被中断", nil},
		{"failed job", menuCounts{jobs: 1, failedJobs: 1},
			"failed", "orange", "上次失败", nil},
		{"failed transfer only", menuCounts{jobs: 1, succeeded: 1, transfersFailed: 2},
			"failed", "orange", "传输失败", nil},
		{"interrupted transfer only", menuCounts{transfersInterrupted: 1},
			"interrupted", "orange", "传输被中断", nil},
		{"paused transfer only", menuCounts{jobs: 1, succeeded: 1, transfersPaused: 1},
			"paused", "neutral", "传输已暂停", nil},
		{"all jobs paused", menuCounts{jobs: 2, pausedJobs: 2},
			"paused", "neutral", "已暂停 2 个任务", nil},
		{"waiting confirm", menuCounts{jobs: 1, waitingConfirm: 1},
			"waiting-confirm", "orange", "等你确认删除", nil},
		{"waiting plus running", menuCounts{jobs: 2, waitingConfirm: 1, running: 1},
			"waiting-confirm", "orange", "等你确认删除", []string{"1 个任务同步中"}},
		{"running", menuCounts{jobs: 1, running: 1},
			"running", "green", "正在同步 1 个任务", nil},
		{"running plus paused", menuCounts{jobs: 2, running: 1, pausedJobs: 1},
			"running", "green", "正在同步 1 个任务", []string{"1 个任务已暂停"}},
		{"running plus failed", menuCounts{jobs: 2, running: 1, failedJobs: 1},
			"failed", "orange", "上次失败", []string{"1 个任务同步中"}},
		{"transferring", menuCounts{transfersRunning: 2},
			"transferring", "green", "正在传输", nil},
		{"queued only", menuCounts{transfersQueued: 1},
			"queued", "neutral", "排队中", nil},
		{"unavailable", menuCounts{jobs: 1, unavailable: 1},
			"unknown", "orange", "连不上 Agent，状态未知", nil},
		{"mount unknown", menuCounts{jobs: 1, succeeded: 1, mountsUnknown: 1},
			"unknown", "orange", "挂载状态未知", nil},
		{"both unknown", menuCounts{jobs: 1, unavailable: 1, mountsUnknown: 1},
			"unknown", "orange", "状态未知",
			[]string{"连不上 Agent", "挂载状态未知"}},
		{"agent missing idle job", menuCounts{jobs: 1, agentMissing: 1},
			"agent-missing", "orange", "找不到 Agent", nil},
		{"mount error", menuCounts{jobs: 1, succeeded: 1, mountsError: 1},
			"mount-error", "orange", "挂载异常", nil},
		{"mount pending", menuCounts{jobs: 1, succeeded: 1, mountsPending: 1},
			"mount-pending", "neutral", "挂载还没就绪", nil},
		{"expired wins over running", menuCounts{
			jobs: 1, running: 1, mountsExpired: 1, firstExpiredName: "zk-dropbox"},
			"expired", "orange", "「zk-dropbox」的授权已过期",
			[]string{"点这里重新授权", "1 个任务同步中"}},
		{"expired several", menuCounts{mountsExpired: 3, firstExpiredName: "甲盘"},
			"expired", "orange", "等 3 个网盘授权已过期", []string{"逐个重新授权"}},
		{"everything at once", menuCounts{
			jobs: 9, waitingConfirm: 1, running: 1, pausedJobs: 1,
			agentMissing: 1, unavailable: 1, failedJobs: 1,
			interrupted: 1, cancelled: 1, neverRan: 1,
			transfersRunning: 1, transfersQueued: 1, transfersPaused: 1,
			transfersFailed: 1, transfersInterrupted: 1,
			mountsError: 1, mountsUnknown: 1, mountsPending: 1},
			"waiting-confirm", "orange", "等你确认删除",
			[]string{"挂载异常", "上次失败", "传输失败", "被中断",
				"找不到 Agent", "状态未知", "同步中", "传输进行中",
				"排队中", "已暂停", "被取消", "还没运行过", "还没就绪"}},
	}
	for _, c := range cases {
		h := computeMenuHeader(c.counts, 1024, 2048, &last, now)
		if h.State != c.wantState || h.Tone != c.wantTone {
			t.Errorf("%s: state/tone = %s/%s, want %s/%s (main %q)",
				c.name, h.State, h.Tone, c.wantState, c.wantTone, h.Main)
		}
		if !strings.Contains(h.Main, c.wantMain) {
			t.Errorf("%s: main = %q, want contains %q", c.name, h.Main, c.wantMain)
		}
		for _, sub := range c.wantSub {
			if !strings.Contains(h.Sub, sub) {
				t.Errorf("%s: sub = %q, want contains %q", c.name, h.Sub, sub)
			}
		}
		// The two audit lies, checked on every row.
		if h.State != "idle" && strings.Contains(h.Main, "全部同步完成") {
			t.Errorf("%s: non-idle header claims 全部同步完成: %q", c.name, h.Main)
		}
		if c.counts.running == 0 && strings.Contains(h.Main, "正在同步") {
			t.Errorf("%s: header claims 正在同步 with nothing running: %q", c.name, h.Main)
		}
		if h.Tone == "green" && c.counts.running == 0 && c.counts.transfersRunning == 0 {
			t.Errorf("%s: green dot with nothing moving: %+v", c.name, h)
		}
	}
	// Pausable follows the same table: waiting/paused do
	// not count, running does.
	if got := (menuCounts{running: 2, pausedJobs: 1, waitingConfirm: 1}).pausable(); got != 2 {
		t.Errorf("pausable = %d, want 2", got)
	}
	if !(menuCounts{unavailable: 1}).degraded() || !(menuCounts{mountsUnknown: 1}).degraded() ||
		(menuCounts{agentMissing: 1, failedJobs: 1}).degraded() {
		t.Error("degraded() must cover unavailable/unknown only")
	}
}

// TestResolveMenuBarImageHost walks the 图床 target table:
// never-picked defaults to the first supported drive (the
// page's default), remembered-deleted is missing (never a
// silent switch), still-loading is pending (never missing),
// root folder "" survives in every state.
func TestResolveMenuBarImageHost(t *testing.T) {
	od := &domain.Mount{ID: "mnt-od", DisplayName: "我的 OneDrive",
		Caps: domain.Caps{SupportsImageHost: true}}
	s3 := &domain.Mount{ID: "mnt-s3", DisplayName: "图床桶",
		Provider: domain.ProviderS3, PublicDomain: "img.example.com",
		Caps: domain.Caps{SupportsImageHost: true}}
	s3NoDomain := &domain.Mount{ID: "mnt-s3nd", DisplayName: "没域名桶",
		Provider: domain.ProviderS3,
		Caps:     domain.Caps{SupportsImageHost: true}}
	local := &domain.Mount{ID: "mnt-local", DisplayName: "本地盘"}
	loaded := func(m *domain.Mount) menuMountEntry { return menuMountEntry{m, true} }
	loading := func(m *domain.Mount) menuMountEntry { return menuMountEntry{m, false} }

	cases := []struct {
		name     string
		settings Settings
		entries  []menuMountEntry
		status   string
		mountID  string
		folder   string
		config   bool
	}{
		{"never picked, first supported wins",
			Settings{}, []menuMountEntry{loaded(local), loaded(od), loaded(s3)},
			"default", "mnt-od", menuBarDefaultImageHostFolder, true},
		{"never picked, default folder remembered root",
			Settings{ImageHostFolders: map[string]string{"mnt-od": ""}},
			[]menuMountEntry{loaded(od)}, "default", "mnt-od", "", true},
		{"never picked, default still loading",
			Settings{}, []menuMountEntry{loading(od), loaded(s3)},
			"pending", "mnt-od", menuBarDefaultImageHostFolder, false},
		{"never picked, none supported",
			Settings{}, []menuMountEntry{loaded(local)},
			"none", "", menuBarDefaultImageHostFolder, false},
		{"never picked, drives loading may support",
			Settings{}, []menuMountEntry{loading(local)},
			"pending", "", menuBarDefaultImageHostFolder, false},
		{"picked ready, root folder",
			Settings{ImageHostMountID: "mnt-s3",
				ImageHostFolders: map[string]string{"mnt-s3": ""}},
			[]menuMountEntry{loaded(od), loaded(s3)}, "ready", "mnt-s3", "", true},
		{"picked still loading is pending not missing",
			Settings{ImageHostMountID: "mnt-od"},
			[]menuMountEntry{loading(od)}, "pending", "mnt-od",
			menuBarDefaultImageHostFolder, false},
		{"picked deleted is missing, no silent switch",
			Settings{ImageHostMountID: "mnt-gone"},
			[]menuMountEntry{loaded(od)}, "missing", "mnt-gone",
			menuBarDefaultImageHostFolder, false},
		{"never picked, s3 without domain skipped for usable",
			Settings{}, []menuMountEntry{loaded(s3NoDomain), loaded(od)},
			"default", "mnt-od", menuBarDefaultImageHostFolder, true},
		{"never picked, only s3 without domain",
			Settings{}, []menuMountEntry{loaded(s3NoDomain)},
			"needs_domain", "mnt-s3nd", menuBarDefaultImageHostFolder, false},
		{"picked s3 without domain",
			Settings{ImageHostMountID: "mnt-s3nd"},
			[]menuMountEntry{loaded(s3NoDomain), loaded(od)},
			"needs_domain", "mnt-s3nd", menuBarDefaultImageHostFolder, false},
		{"picked no longer supports",
			Settings{ImageHostMountID: "mnt-local"},
			[]menuMountEntry{loaded(local), loaded(od)}, "missing", "mnt-local",
			menuBarDefaultImageHostFolder, false},
	}
	for _, c := range cases {
		ih := resolveMenuBarImageHost(c.settings, c.entries)
		if ih.Status != c.status || ih.MountID != c.mountID ||
			ih.Folder != c.folder || ih.Configured != c.config {
			t.Errorf("%s: %+v, want status=%s mount=%s folder=%q configured=%v",
				c.name, ih, c.status, c.mountID, c.folder, c.config)
		}
	}
}

// TestMenuBarDegradedNotCached: an aggregation with an
// unknown source (FP broker silent → mount unknown) is
// not replayed from the 2s cache — reopening the menu
// re-pulls and can show the recovered state at once.
func TestMenuBarDegradedNotCached(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC()
	a.setHandle("mnt-od", MountHandle{Mount: &domain.Mount{
		ID: "mnt-od", DisplayName: "我的 OneDrive", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK, Caps: domain.Caps{SupportsFileProvider: true},
		FPEnabled: true, CreatedAt: now, UpdatedAt: now,
	}})
	if err := a.DB.UpsertFPDomain(&cache.FPDomain{
		DomainID: "dom-od", MountID: "mnt-od", DisplayName: "我的 OneDrive",
		State: "on", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertFPDomain: %v", err)
	}
	var hookCalls atomic.Int32
	a.SetFPDomainHook(func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error) {
		hookCalls.Add(1)
		if hookCalls.Load() == 1 {
			<-ctx.Done() // broker silent past the FP timeout
			return nil, ctx.Err()
		}
		return []FPSystemDomain{{ID: "dom-od", DisplayName: "我的 OneDrive", UserEnabled: true}}, nil
	})
	st := a.MenuBarStatus(context.Background())
	if st.Header.State != "unknown" || st.MountUnknownCount != 1 {
		t.Fatalf("degraded header = %+v unknown=%d, want unknown/1", st.Header, st.MountUnknownCount)
	}
	// Immediate reopen: must re-pull, not replay degraded.
	st = a.MenuBarStatus(context.Background())
	if hookCalls.Load() != 2 {
		t.Fatalf("broker calls = %d, want 2 (degraded result not cached)", hookCalls.Load())
	}
	if st.Header.State == "unknown" || st.MountUnknownCount != 0 {
		t.Fatalf("recovered header = %+v unknown=%d, want known", st.Header, st.MountUnknownCount)
	}
}

// TestMenuBarInvalidationGeneration: an aggregation that
// started before an invalidation (pause-all landing
// mid-pull) is neither joined by later callers nor
// written into the cache — reopening right after
// 暂停全部 cannot resurrect the pre-pause state.
func TestMenuBarInvalidationGeneration(t *testing.T) {
	a := newTestApp(t)
	release := make(chan struct{})
	var hookCalls atomic.Int32
	a.SetFPDomainHook(func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error) {
		if hookCalls.Add(1) == 1 {
			<-release // first pull hangs in the broker
		}
		return []FPSystemDomain{}, nil
	})
	leaderDone := make(chan MenuBarStatus, 1)
	go func() { leaderDone <- a.MenuBarStatus(context.Background()) }()
	// Wait until the leader is inside the aggregation.
	deadline := time.Now().Add(2 * time.Second)
	for hookCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hookCalls.Load() == 0 {
		t.Fatal("leader never reached the broker")
	}
	a.invalidateMenuStatusCache() // the pause-all lands
	joinerDone := make(chan MenuBarStatus, 1)
	go func() { joinerDone <- a.MenuBarStatus(context.Background()) }()
	close(release)
	<-leaderDone
	select {
	case <-joinerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("joiner never returned")
	}
	if hookCalls.Load() != 2 {
		t.Fatalf("broker calls = %d, want 2 (joiner re-led after invalidation)", hookCalls.Load())
	}
	// The joiner's fresh result is cached; the leader's
	// pre-invalidation one must not overwrite it.
	_ = a.MenuBarStatus(context.Background())
	if hookCalls.Load() != 2 {
		t.Fatalf("broker calls after cached pull = %d, want still 2", hookCalls.Load())
	}
}
