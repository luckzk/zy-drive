// SPDX-License-Identifier: MPL-2.0
package mount

import (
	"fmt"
	"os"
	"runtime"
	"strings"
)

// driver.go — FUSE driver detection and mount-error classification.
//
// Detection method: on macOS the installed filesystems live
// under /Library/Filesystems, so the check scans that directory
// for a *fuse* entry and classifies by name (macfuse.fs /
// osxfuse.fs → macFUSE). FUSE-T is NOT there: its own wiki's
// install list is headers (/usr/local/include/fuse), the lib
// (/usr/local/lib/libfuse-t.dylib) and the NFS backends
// (/Library/Application Support/fuse-t) — there is no
// /Library/Filesystems/fuse-t.fs. Scanning only
// /Library/Filesystems therefore reports "missing" on a
// FUSE-T-only Mac even though FUSE-T is installed (v0.29.0
// fix: also probe the two real FUSE-T paths). If the scan
// misses a real install, the mount attempt below still runs
// and its error is classified here, so a missed detection
// degrades to a clear message, not a silent failure. On Linux
// the check is /dev/fuse.
//
// v0.29.0 — the scan reads ALL entries before deciding, and
// FUSE-T wins the label when both drivers are present: the old
// code returned the first *fuse* entry it met, so with macFUSE
// and FUSE-T both installed the reported driver depended on
// directory order. The label is a preference, not the mount
// path — see the note on Mountable below.
//
// ZyDrive never installs a driver itself (admin password +
// system-level install): the UI shows the guidance and the user
// installs it.

// driverInstallGuidance is the human text shown when no FUSE
// driver is found.
//
// macFUSE 5 is a system extension, not a kernel extension: on
// Apple Silicon there is no Recovery Mode step — approve the
// developer (Benjamin Fleischer) in System Settings → Privacy &
// Security, which may ask for one restart (the user's own
// screenshot shows exactly that prompt).
const driverInstallGuidance = "没有装 FUSE 驱动：请先安装 FUSE-T（推荐，brew install --cask fuse-t，或到官网下载安装包，无需内核扩展），备选 macFUSE（官网下载，macFUSE 5 是系统扩展：在“系统设置 → 隐私与安全”里放行开发者 Benjamin Fleischer 即可，不用进恢复模式，可能需要重启一次）。装好后把网盘开关关掉再打开即可重试。"

// fuseTOnlyNote is the human text shown when FUSE-T is the only
// driver installed. It must never read as "no FUSE driver" —
// FUSE-T IS installed — and must say plainly that the current
// build still mounts through macFUSE only, with the install
// command and the Privacy & Security approval step.
const fuseTOnlyNote = "已检测到 FUSE-T，但当前版本只支持 macFUSE 挂载，请安装 macFUSE（brew install --cask macfuse），再在隐私与安全里放行 Benjamin Fleischer。装好后把网盘开关关掉再打开即可重试。"

// classifyDriverEntries decides the driver state from the full
// list of /Library/Filesystems entry names plus whether either
// real FUSE-T path exists (fuseTLib: /usr/local/lib/libfuse-t.dylib
// or /Library/Application Support/fuse-t — FUSE-T's own install
// list has no fuse-t.fs, so the directory scan alone can never
// see it). It is pure so tests can cover every combination
// without a Mac.
//
// Kind is the preferred driver: FUSE-T whenever FUSE-T is
// present, macFUSE only when it is the only driver, "missing"
// when nothing FUSE is installed.
//
// Installed means the current build can actually mount, which
// is NOT the same as "a FUSE driver is installed": go-fuse
// v2.12.1 (go.mod) on darwin is pure Go — it links no libfuse
// at all — and mounts by exec'ing a helper binary at runtime.
// Its fusermountBinary() only looks for
// /Library/Filesystems/macfuse.fs/Contents/Resources/mount_macfuse
// and the osxfuse equivalent; there is no FUSE-T path in it
// (verified against the vendored v2.12.1 source and upstream
// master, 2026-11-30). go-fuse on macOS speaks the macFUSE
// socket protocol and is incompatible with fuse-t — supporting
// both needs cgofuse, not go-fuse (see §12). Consequences,
// all verified, not guessed:
//
//   - Both installed: mount works, via macFUSE's helper. The
//     label says FUSE-T (the preference); the mount path is
//     still macFUSE until the mount backend changes (§12).
//   - FUSE-T only: mount FAILS ("no FUSE mount utility
//     found"), so Installed is false even though FUSE-T is
//     present — reporting it installed would send the user to
//     uninstall macFUSE and break mounting.
//   - Rebuilding (make build) changes nothing either way: the
//     helper lookup happens at mount time, not link time.
func classifyDriverEntries(names []string, fuseTLib bool) DriverStatus {
	hasFuseT := fuseTLib
	hasMacFuse := false
	hasOtherFuse := false
	for _, n := range names {
		name := strings.ToLower(n)
		if !strings.Contains(name, "fuse") {
			continue
		}
		switch {
		case strings.Contains(name, "fuse-t"):
			hasFuseT = true
		case strings.Contains(name, "macfuse"), strings.Contains(name, "osxfuse"):
			hasMacFuse = true
		default:
			hasOtherFuse = true
		}
	}
	switch {
	case hasFuseT && hasMacFuse:
		return DriverStatus{Kind: "fuse-t", Installed: true}
	case hasMacFuse:
		return DriverStatus{Kind: "macfuse", Installed: true}
	case hasFuseT:
		return DriverStatus{Kind: "fuse-t", Installed: false, Detail: fuseTOnlyNote}
	case hasOtherFuse:
		return DriverStatus{Kind: "fuse", Installed: true}
	default:
		return DriverStatus{Kind: "missing", Detail: driverInstallGuidance}
	}
}

// fuseTPaths are the real FUSE-T install markers (FUSE-T's own
// wiki install list): the lib and the backend support dir. Either
// one existing counts as "FUSE-T installed" — there is no
// fuse-t.fs under /Library/Filesystems to look for.
var fuseTPaths = []string{
	"/usr/local/lib/libfuse-t.dylib",
	"/Library/Application Support/fuse-t",
}

func fuseTInstalled() bool {
	for _, p := range fuseTPaths {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// DetectDriver reports whether a FUSE driver is present.
func DetectDriver() DriverStatus {
	switch runtime.GOOS {
	case "darwin":
		entries, err := os.ReadDir("/Library/Filesystems")
		if err != nil {
			return DriverStatus{Kind: "missing", Detail: driverInstallGuidance}
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return classifyDriverEntries(names, fuseTInstalled())
	case "linux":
		if _, err := os.Stat("/dev/fuse"); err == nil {
			return DriverStatus{Kind: "fuse", Installed: true}
		}
		return DriverStatus{Kind: "missing", Detail: "没有 FUSE 支持：Linux 下需要 /dev/fuse（fuse 内核模块），请先加载 fuse 模块再重试。"}
	default:
		return DriverStatus{Kind: "missing", Detail: "当前系统不支持 FUSE 挂载（P0 只支持 macOS 与 Linux）。"}
	}
}

// ClassifyMountError turns a mount failure into human text
// (gmountie's approach: match the error against known driver
// patterns). driverMissing reports whether the cause is a
// missing driver, so the UI can show the install guidance.
func ClassifyMountError(err error) (human string, driverMissing bool) {
	if err == nil {
		return "", false
	}
	msg := strings.ToLower(err.Error())
	// go-fuse's "no FUSE mount utility found" means neither
	// macFUSE helper exists on disk. It must NOT fall through
	// to the generic install guidance below: with FUSE-T
	// installed but macFUSE removed, "install FUSE-T" would be
	// wrong advice — the fix is to install macFUSE for now (§12).
	if strings.Contains(msg, "no fuse mount utility") {
		return fuseTOnlyNote, true
	}
	// NOTE: there is deliberately no bare "no fuse" pattern
	// here — it used to match this error and report the generic
	// "no FUSE driver" guidance, which is exactly the wrong
	// message on a FUSE-T-only Mac (FUSE-T is installed; the
	// build just cannot use it).
	for _, pat := range []string{
		"macfuse", "osxfuse", "mount_macfuse", "/dev/macfuse",
		"fuse-t", "no such device",
	} {
		if strings.Contains(msg, pat) {
			return driverInstallGuidance, true
		}
	}
	if strings.Contains(msg, "fusermount") && strings.Contains(msg, "not found") {
		return driverInstallGuidance, true
	}
	if strings.Contains(msg, "already mounted") || strings.Contains(msg, "device or resource busy") || strings.Contains(msg, "device busy") {
		return "挂载点正被占用：可能上次异常退出留下了旧挂载，重启应用会自动清理；也可以手动在终端里执行 umount ~/ZyDrive 后重试。", false
	}
	if strings.Contains(msg, "permission denied") || strings.Contains(msg, "operation not permitted") {
		return fmt.Sprintf("挂载被系统拒绝（权限不足）：%s", firstLine(err)), false
	}
	return fmt.Sprintf("挂载失败：%s", firstLine(err)), false
}
