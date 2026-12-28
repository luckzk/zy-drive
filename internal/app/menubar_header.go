// SPDX-License-Identifier: MPL-2.0
package app

import (
	"fmt"
	"strings"
	"time"
)

// menubar_header.go — the menu status header's state table
// (2026-12-28 post-release audit). The header used to be
// derived in the Swift shell from three counts (running /
// unavailable / failed), which dressed whole classes of
// pending work up as "空闲 · 全部同步完成" (never-ran,
// cancelled/interrupted, paused/failed manual transfers,
// mount errors) and called an all-paused or
// waiting-for-delete-confirmation set "正在同步".
//
// Now the core classifies every source into exactly one
// state, counts them, and computes the header here, where
// the matrix is unit-tested row by row. The shell only
// renders Header.Main/Sub and maps Tone to a dot colour.
//
// Source states (each job / transfer / mount lands in
// exactly one):
//
//	Jobs:      waiting-confirm | running | paused |
//	           agent-missing | unavailable | failed |
//	           interrupted | cancelled | never-ran |
//	           succeeded
//	Transfers: running | queued | paused | failed |
//	           interrupted | (completed/cancelled: settled,
//	           counted nowhere)
//	Mounts:    expired | error | unknown | pending |
//	           normal (off / on / on_readonly)
//
// Header priority, highest first — the first non-empty
// row wins the main line, every other non-empty row is
// named in the sub line (priority order, so truncation
// drops the least important tail):
//
//	1 expired          orange  「X」的授权已过期 (clickable)
//	2 waiting-confirm  orange  有 N 个任务等你确认删除
//	3 mount-error      orange  有 N 个网盘挂载异常
//	4 failed           orange  有 N 个任务上次失败 / 传输失败
//	5 interrupted      orange  有 N 个任务上次被中断
//	6 agent-missing    orange  有 N 个任务找不到 Agent
//	7 unknown          orange  状态未知 (unavailable jobs /
//	                           unknown mounts; never idle)
//	8 running          green   正在同步 N 个任务 (unpaused only)
//	9 transferring     green   正在传输（N 个进行中）
//	10 queued          neutral 有 N 个传输排队中
//	11 paused          neutral 已暂停 N 个任务 / 传输已暂停
//	12 cancelled       neutral 有 N 个任务上次被取消
//	13 never-ran       neutral 有 N 个任务还没运行过
//	14 mount-pending   neutral 有 N 个网盘挂载还没就绪
//	15 idle            neutral 空闲 · 全部同步完成 — only
//	                           when every source is known
//	                           and settled; no jobs at all
//	                           is plain 空闲.
//
// "unknown" is its own state, never folded into idle or
// running: a source that could not be read (Agent
// unreachable, FP broker silent, mount still loading)
// blocks every "all done" claim below it.

// MenuBarHeader is the computed status header. Tone is
// "orange" (needs attention / unknown), "green" (work
// actually moving) or "neutral". State is the winning
// row's key from the table above.
type MenuBarHeader struct {
	State string `json:"state"`
	Tone  string `json:"tone"`
	Main  string `json:"main"`
	Sub   string `json:"sub"`
}

// menuCounts is the classified tally of every source.
// Job fields partition all jobs; transfer fields count
// only unsettled manual transfers; mount fields partition
// all known mounts (loaded + still-loading persisted).
type menuCounts struct {
	jobs           int
	waitingConfirm int
	running        int // running and not paused, not waiting
	pausedJobs     int
	agentMissing   int
	unavailable    int
	failedJobs     int
	interrupted    int
	cancelled      int
	neverRan       int
	succeeded      int

	transfersRunning     int
	transfersQueued      int
	transfersPaused      int
	transfersFailed      int
	transfersInterrupted int

	mountsExpired int
	mountsError   int
	mountsUnknown int
	mountsPending int
	mounted       int

	// First expired drive's name, for the header main line.
	firstExpiredName string
}

// degraded reports whether any source could not be read
// live (unavailable jobs, unknown mounts). A degraded
// aggregation must not be replayed from the 2s cache as
// if authoritative — the next menu open re-pulls.
func (c menuCounts) degraded() bool {
	return c.unavailable > 0 || c.mountsUnknown > 0
}

// pausable is how many jobs PauseAllSyncJobs can newly
// pause right now (running, unpaused, not waiting for a
// delete confirmation — that pause is the user's answer,
// not a bulk action). The menu's 暂停全部 enablement and
// this count come from the same table.
func (c menuCounts) pausable() int { return c.running }

// menuHeaderNote is one sub-line fact with its priority
// (lower = earlier). The winning row's own note is
// dropped — the main line already says it.
type menuHeaderNote struct {
	prio int
	key  string
	text string
}

func computeMenuHeader(c menuCounts, uploadBps, downloadBps int64, lastSync *time.Time, now time.Time) MenuBarHeader {
	notes := []menuHeaderNote{}
	add := func(prio int, key, text string) {
		if text != "" {
			notes = append(notes, menuHeaderNote{prio, key, text})
		}
	}
	if c.waitingConfirm > 0 {
		add(2, "waiting-confirm", fmt.Sprintf("%d 个任务等你确认删除", c.waitingConfirm))
	}
	if c.mountsError > 0 {
		add(3, "mount-error", fmt.Sprintf("%d 个网盘挂载异常", c.mountsError))
	}
	if c.failedJobs > 0 {
		add(4, "failed", fmt.Sprintf("%d 个任务上次失败", c.failedJobs))
	}
	if c.transfersFailed > 0 {
		add(4, "failed", fmt.Sprintf("%d 个传输失败", c.transfersFailed))
	}
	if c.interrupted > 0 {
		add(5, "interrupted", fmt.Sprintf("%d 个任务上次被中断", c.interrupted))
	}
	if c.transfersInterrupted > 0 {
		add(5, "interrupted", fmt.Sprintf("%d 个传输被中断", c.transfersInterrupted))
	}
	if c.agentMissing > 0 {
		add(6, "agent-missing", fmt.Sprintf("%d 个任务找不到 Agent", c.agentMissing))
	}
	if c.unavailable > 0 {
		add(7, "unknown-jobs", fmt.Sprintf("%d 个任务状态未知（连不上 Agent）", c.unavailable))
	}
	if c.mountsUnknown > 0 {
		add(7, "unknown-mounts", fmt.Sprintf("%d 个网盘挂载状态未知", c.mountsUnknown))
	}
	if c.running > 0 {
		add(8, "running", fmt.Sprintf("%d 个任务同步中", c.running))
	}
	if c.transfersRunning > 0 {
		add(9, "transferring", fmt.Sprintf("%d 个传输进行中", c.transfersRunning))
	}
	if c.transfersQueued > 0 {
		add(10, "queued", fmt.Sprintf("%d 个传输排队中", c.transfersQueued))
	}
	if c.pausedJobs > 0 {
		add(11, "paused", fmt.Sprintf("%d 个任务已暂停", c.pausedJobs))
	}
	if c.transfersPaused > 0 {
		add(11, "paused", fmt.Sprintf("%d 个传输已暂停", c.transfersPaused))
	}
	if c.cancelled > 0 {
		add(12, "cancelled", fmt.Sprintf("%d 个任务上次被取消", c.cancelled))
	}
	if c.neverRan > 0 {
		add(13, "never-ran", fmt.Sprintf("%d 个任务还没运行过", c.neverRan))
	}
	if c.mountsPending > 0 {
		add(14, "mount-pending", fmt.Sprintf("%d 个网盘挂载还没就绪", c.mountsPending))
	}

	var h MenuBarHeader
	switch {
	case c.mountsExpired > 0:
		h.State, h.Tone = "expired", "orange"
		name := menuShortName(c.firstExpiredName, 24)
		if c.mountsExpired == 1 {
			h.Main = fmt.Sprintf("「%s」的授权已过期", name)
		} else {
			h.Main = fmt.Sprintf("「%s」等 %d 个网盘授权已过期", name, c.mountsExpired)
		}
	case c.waitingConfirm > 0:
		h.State, h.Tone = "waiting-confirm", "orange"
		h.Main = fmt.Sprintf("有 %d 个任务等你确认删除", c.waitingConfirm)
	case c.mountsError > 0:
		h.State, h.Tone = "mount-error", "orange"
		h.Main = fmt.Sprintf("有 %d 个网盘挂载异常", c.mountsError)
	case c.failedJobs > 0 || c.transfersFailed > 0:
		h.State, h.Tone = "failed", "orange"
		switch {
		case c.failedJobs > 0 && c.transfersFailed > 0:
			h.Main = fmt.Sprintf("有 %d 个任务上次失败，%d 个传输失败", c.failedJobs, c.transfersFailed)
		case c.failedJobs > 0:
			h.Main = fmt.Sprintf("有 %d 个任务上次失败", c.failedJobs)
		default:
			h.Main = fmt.Sprintf("传输队列里有 %d 个传输失败", c.transfersFailed)
		}
	case c.interrupted > 0 || c.transfersInterrupted > 0:
		h.State, h.Tone = "interrupted", "orange"
		if c.interrupted > 0 {
			h.Main = fmt.Sprintf("有 %d 个任务上次被中断", c.interrupted)
		} else {
			h.Main = fmt.Sprintf("有 %d 个传输被中断", c.transfersInterrupted)
		}
	case c.agentMissing > 0:
		// The Agent was deleted (or never picked): a known
		// configuration problem, worded as such — not
		// "连不上", and never swept into idle. Orange until
		// the user re-picks an execution location or deletes
		// the job; the job row says where to fix it.
		h.State, h.Tone = "agent-missing", "orange"
		h.Main = fmt.Sprintf("有 %d 个任务找不到 Agent", c.agentMissing)
	case c.unavailable > 0 || c.mountsUnknown > 0:
		h.State, h.Tone = "unknown", "orange"
		switch {
		case c.unavailable > 0 && c.mountsUnknown > 0:
			h.Main = "状态未知"
		case c.unavailable > 0:
			h.Main = "连不上 Agent，状态未知"
		default:
			h.Main = "挂载状态未知"
		}
	case c.running > 0:
		// Only unpaused, non-waiting runs count as 同步中:
		// all-paused and waiting-confirm sets land in
		// their own rows above/below, never here.
		h.State, h.Tone = "running", "green"
		h.Main = fmt.Sprintf("正在同步 %d 个任务", c.running)
	case c.transfersRunning > 0:
		h.State, h.Tone = "transferring", "green"
		h.Main = fmt.Sprintf("正在传输（%d 个进行中）", c.transfersRunning)
	case c.transfersQueued > 0:
		h.State, h.Tone = "queued", "neutral"
		h.Main = fmt.Sprintf("有 %d 个传输排队中", c.transfersQueued)
	case c.pausedJobs > 0 || c.transfersPaused > 0:
		h.State, h.Tone = "paused", "neutral"
		switch {
		case c.pausedJobs > 0 && c.transfersPaused > 0:
			h.Main = fmt.Sprintf("已暂停 %d 个任务，%d 个传输", c.pausedJobs, c.transfersPaused)
		case c.pausedJobs > 0:
			h.Main = fmt.Sprintf("已暂停 %d 个任务", c.pausedJobs)
		default:
			h.Main = fmt.Sprintf("有 %d 个传输已暂停", c.transfersPaused)
		}
	case c.cancelled > 0:
		h.State, h.Tone = "cancelled", "neutral"
		h.Main = fmt.Sprintf("有 %d 个任务上次被取消", c.cancelled)
	case c.neverRan > 0:
		h.State, h.Tone = "never-ran", "neutral"
		h.Main = fmt.Sprintf("有 %d 个任务还没运行过", c.neverRan)
	case c.mountsPending > 0:
		h.State, h.Tone = "mount-pending", "neutral"
		h.Main = fmt.Sprintf("有 %d 个网盘挂载还没就绪", c.mountsPending)
	case c.jobs == 0:
		h.State, h.Tone = "idle", "neutral"
		h.Main = "空闲"
	default:
		// Every job succeeded, no unsettled transfer, every
		// mount known and normal: only here is the claim true.
		h.State, h.Tone = "idle", "neutral"
		h.Main = "空闲 · 全部同步完成"
	}

	// Sub line: the other rows' facts in priority order,
	// then speeds (when anything moves), mount count and
	// last-sync. Expired leads with the click hint.
	var parts []string
	if h.State == "expired" {
		if c.mountsExpired == 1 {
			parts = append(parts, "点这里重新授权")
		} else {
			parts = append(parts, "点这里去设置里逐个重新授权")
		}
	}
	// Drop only the notes the main line already states.
	// Combined mains (failed/interrupted/paused) cover
	// both their notes; the generic unknown main covers
	// neither side, so the sub line names each.
	covered := map[string]bool{h.State: true}
	if h.State == "unknown" {
		covered = map[string]bool{}
		if c.unavailable > 0 && c.mountsUnknown == 0 {
			covered["unknown-jobs"] = true
		}
		if c.mountsUnknown > 0 && c.unavailable == 0 {
			covered["unknown-mounts"] = true
		}
	}
	for _, n := range notes {
		if covered[n.key] {
			continue
		}
		parts = append(parts, n.text)
	}
	if c.running > 0 || c.transfersRunning > 0 {
		parts = append(parts, fmt.Sprintf("↑ %s · ↓ %s",
			menuBpsText(uploadBps), menuBpsText(downloadBps)))
	}
	if c.mounted > 0 {
		parts = append(parts, fmt.Sprintf("%d 个网盘已挂载到 Finder", c.mounted))
	} else {
		parts = append(parts, "还没有网盘挂载到 Finder")
	}
	if lastSync != nil && !lastSync.IsZero() {
		parts = append(parts, "上次同步 "+menuClockText(*lastSync, now))
	} else if c.jobs > 0 && h.State == "idle" {
		parts = append(parts, "还没同步过")
	}
	h.Sub = strings.Join(parts, " · ")
	return h
}

// menuShortName truncates a display name for the header
// main line (rune-wise, like the shell's menuShort).
func menuShortName(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}

// menuBpsText formats a byte rate like the shell's menuBps.
func menuBpsText(bps int64) string {
	units := []string{"B/s", "KB/s", "MB/s", "GB/s"}
	v := float64(bps)
	if v < 0 {
		v = 0
	}
	u := 0
	for v >= 1024 && u < len(units)-1 {
		v /= 1024
		u++
	}
	if u == 0 {
		return fmt.Sprintf("%d %s", int64(v+0.5), units[u])
	}
	text := fmt.Sprintf("%.1f", v)
	text = strings.TrimSuffix(text, ".0")
	return text + " " + units[u]
}

// menuClockText is "HH:mm" for today, "M月d日 HH:mm"
// otherwise — the shell's menuTimeText wording, in local
// time (core and shell share the machine).
func menuClockText(t, now time.Time) string {
	lt, ln := t.Local(), now.Local()
	if lt.Year() == ln.Year() && lt.YearDay() == ln.YearDay() {
		return lt.Format("15:04")
	}
	return fmt.Sprintf("%d月%d日 %s", int(lt.Month()), lt.Day(), lt.Format("15:04"))
}
