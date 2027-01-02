// SPDX-License-Identifier: MPL-2.0
package agentapi

// update.go: remote Agent update + rollback (v0.72.70
// Dashboard), and the startup trampoline that makes it stick.
//
// Why not replace /usr/local/bin/zy-drive-agent in place: the
// systemd unit's binary is root-owned and the service runs as
// zy-drive-agent, which cannot write there. So updates land
// in <config-dir>/updates/ (writable by construction), a
// pointer file names the current one, and the process execs
// into it — same PID, same args/env, systemd sees no restart.
// On the next real restart the base binary starts, sees the
// pointer in runServer, and execs the updated binary before
// serving (MaybeExecUpdatedBinary). The previous version is
// kept for one-click rollback; older ones are pruned.
//
// Safety rails: an update is refused while any job is
// running (never interrupt a sync to swap binaries), the
// uploaded file must be an ELF for this GOARCH, and it must
// run `version` and report exactly the version the desktop
// declared. Every failure before the pointer write leaves
// the running process untouched and deletes the temp file.

import (
	"context"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/luckzk/zy-drive/internal/version"
)

// execEnvMarker names the binary this process already exec'd
// into, so the trampoline never loops: if the pointer names
// the same file, we are already running it.
const execEnvMarker = "ZY_DRIVE_AGENT_EXECED"

const updateMaxBytes = 200 << 20

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?$`)

// updatePointer is <config-dir>/updates/current.json.
type updatePointer struct {
	CurrentFile     string `json:"currentFile"` // basename in updates/, or abs path of the base install
	CurrentVersion  string `json:"currentVersion"`
	PreviousFile    string `json:"previousFile,omitempty"`
	PreviousVersion string `json:"previousVersion,omitempty"`
}

func updatesDir(configDir string) string { return filepath.Join(configDir, "updates") }

func readUpdatePointer(configDir string) (*updatePointer, error) {
	data, err := os.ReadFile(filepath.Join(updatesDir(configDir), "current.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ptr updatePointer
	if err := json.Unmarshal(data, &ptr); err != nil {
		return nil, err
	}
	return &ptr, nil
}

func writeUpdatePointer(configDir string, ptr *updatePointer) error {
	dir := updatesDir(configDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(ptr, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".current.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "current.json"))
}

// resolveUpdateFile turns a pointer entry into an absolute
// path: basenames live in updates/, absolute paths (the base
// install) pass through.
func resolveUpdateFile(configDir, file string) string {
	if filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(updatesDir(configDir), file)
}

// execSelf replaces this process with the binary at path,
// same args, env plus the loop-guard marker. A var so tests
// can capture the switch instead of exec'ing the test binary.
var execSelf = func(path string) error {
	env := append(os.Environ(), execEnvMarker+"="+path)
	return syscall.Exec(path, os.Args, env)
}

// scheduleExec defers the switch until the HTTP response has
// flushed to the desktop. A var for tests.
var scheduleExec = func(path string) {
	go func() {
		time.Sleep(300 * time.Millisecond)
		if err := execSelf(path); err != nil {
			// The pointer already names the new binary, so a
			// systemd restart lands on it; log and keep serving
			// the old one rather than dying here.
			fmt.Fprintf(os.Stderr, "zy-drive-agent: exec %s failed: %v (restart the service to switch)\n", path, err)
		}
	}()
}

// MaybeExecUpdatedBinary is the startup trampoline, called by
// cmd/agent's runServer once the config dir is known. If the
// pointer names a binary newer than this build and this
// process is not already it, exec into it. Any doubt (no
// pointer, missing file, same/older version, already exec'd)
// means: keep running this binary. It never returns on a
// successful exec.
func MaybeExecUpdatedBinary(configDir string) {
	ptr, err := readUpdatePointer(configDir)
	if err != nil || ptr == nil || ptr.CurrentFile == "" {
		return
	}
	target := resolveUpdateFile(configDir, ptr.CurrentFile)
	if os.Getenv(execEnvMarker) == target {
		return
	}
	if self, err := os.Executable(); err == nil && self == target {
		return
	}
	if compareVersions(ptr.CurrentVersion, version.AppVersion) <= 0 {
		return
	}
	if _, err := os.Stat(target); err != nil {
		return
	}
	_ = execSelf(target) // on failure, fall through and serve this build
}

// compareVersions compares dotted numeric versions
// ("0.72.70" > "0.72.69"). Non-numeric suffixes sort after
// the plain release of the same numbers; unparseable input
// compares equal so the trampoline stays put.
func compareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var na, nb int
		var sa, sb string
		if i < len(pa) {
			na, sa = splitVersionPart(pa[i])
		}
		if i < len(pb) {
			nb, sb = splitVersionPart(pb[i])
		}
		if na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
		if sa != sb {
			if sa < sb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func splitVersionPart(part string) (int, string) {
	n := 0
	i := 0
	for i < len(part) && part[i] >= '0' && part[i] <= '9' {
		n = n*10 + int(part[i]-'0')
		i++
	}
	return n, part[i:]
}

// probeBinaryVersion runs `<path> version` and extracts the
// reported version. A var so tests can fake a binary without
// building one.
var probeBinaryVersion = func(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return "", err
	}
	// "zy-drive agent 0.72.70 (protocol 1)"
	fields := strings.Fields(string(out))
	for i, f := range fields {
		if f == "agent" && i+1 < len(fields) {
			return fields[i+1], nil
		}
	}
	return "", fmt.Errorf("无法识别的 version 输出：%s", strings.TrimSpace(string(out)))
}

// checkELFArch verifies the file is an ELF executable for
// this GOARCH. The desktop could upload an ARM build to an
// amd64 Agent; exec would fail with a cryptic format error
// after the pointer moved — catch it before.
func checkELFArch(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("不是有效的 Linux 可执行文件（ELF）：%v", err)
	}
	defer f.Close()
	want := map[string]elf.Machine{
		"amd64": elf.EM_X86_64,
		"arm64": elf.EM_AARCH64,
		"386":   elf.EM_386,
		"arm":   elf.EM_ARM,
	}[runtime.GOARCH]
	if want != elf.EM_NONE && f.Machine != want {
		return fmt.Errorf("二进制架构是 %s，这台 Agent 是 %s，传错了构建", f.Machine, runtime.GOARCH)
	}
	return nil
}

// handleUpdate serves POST /api/update?version=X.Y.Z with the
// new binary as the raw request body (octet-stream — the
// client sends a file, not JSON; multipart would add parsing
// for no gain).
func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	declared := strings.TrimSpace(r.URL.Query().Get("version"))
	if !versionPattern.MatchString(declared) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "版本号格式不对，应是 x.y.z"})
		return
	}
	configDir, _ := s.runtimeDirs()
	if configDir == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Agent 没配置状态目录，无法远程更新"})
		return
	}
	if n := s.runningCount(); n > 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("有 %d 个同步任务正在运行，等它跑完再更新 Agent", n)})
		return
	}
	dir := updatesDir(configDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "更新目录建不起来：" + err.Error()})
		return
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "临时文件建不起来：" + err.Error()})
		return
	}
	tmpPath := tmp.Name()
	fail := func(status int, msg string) {
		tmp.Close()
		_ = os.Remove(tmpPath)
		writeJSON(w, status, map[string]string{"error": msg})
	}
	written, err := io.Copy(tmp, io.LimitReader(r.Body, updateMaxBytes+1))
	if err != nil {
		fail(http.StatusBadRequest, "新版二进制没收完整，请重试")
		return
	}
	if written > updateMaxBytes {
		fail(http.StatusRequestEntityTooLarge, "二进制太大了（上限 200MB），确认传的是 Agent 程序")
		return
	}
	if err := tmp.Chmod(0o755); err != nil {
		fail(http.StatusInternalServerError, "临时文件设不了可执行权限")
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "临时文件写失败"})
		return
	}
	cleanup := func(status int, msg string) {
		_ = os.Remove(tmpPath)
		writeJSON(w, status, map[string]string{"error": msg})
	}
	if err := checkELFArch(tmpPath); err != nil {
		cleanup(http.StatusBadRequest, err.Error())
		return
	}
	reported, err := probeBinaryVersion(r.Context(), tmpPath)
	if err != nil {
		cleanup(http.StatusBadRequest, "新版二进制跑不起来（version 子命令失败）："+err.Error())
		return
	}
	if reported != declared {
		cleanup(http.StatusBadRequest, fmt.Sprintf("二进制自报版本 %s，与声明的 %s 不一致，确认传对了文件", reported, declared))
		return
	}
	// 切换前复查（74 审计）：入口查完到上传完成之间启动的
	// 任务不能被切换打断——复查有任务就拒绝这次更新，新版
	// 二进制不落盘、指针不动，仍运行旧版。
	if n := s.runningCount(); n > 0 {
		cleanup(http.StatusConflict, fmt.Sprintf("上传期间有 %d 个同步任务开始运行，这次更新已取消、仍在运行旧版；等任务跑完再更新 Agent", n))
		return
	}
	finalName := "zy-drive-agent-" + declared
	finalPath := filepath.Join(dir, finalName)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		cleanup(http.StatusInternalServerError, "新版二进制落盘失败："+err.Error())
		return
	}
	// Pointer: previous = whatever runs now (the old update,
	// or the base install on first update) for rollback.
	ptr, _ := readUpdatePointer(configDir)
	next := &updatePointer{CurrentFile: finalName, CurrentVersion: declared}
	if ptr != nil && ptr.CurrentFile != "" {
		next.PreviousFile, next.PreviousVersion = ptr.CurrentFile, ptr.CurrentVersion
	} else if self, err := os.Executable(); err == nil {
		next.PreviousFile, next.PreviousVersion = self, version.AppVersion
	}
	if err := writeUpdatePointer(configDir, next); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "更新指针写失败，仍在运行旧版：" + err.Error()})
		return
	}
	pruneOldUpdates(dir, next)
	writeJSON(w, http.StatusOK, UpdateResponse{
		Version: declared,
		Message: fmt.Sprintf("已收到 %s，Agent 正在切换，稍等几秒刷新状态确认", declared),
	})
	scheduleExec(finalPath)
}

// handleRollback serves POST /api/update/rollback: swap the
// pointer back to the previous version and exec into it.
func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	configDir, _ := s.runtimeDirs()
	if configDir == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Agent 没配置状态目录，无法回滚"})
		return
	}
	if n := s.runningCount(); n > 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("有 %d 个同步任务正在运行，等它跑完再回滚 Agent", n)})
		return
	}
	ptr, err := readUpdatePointer(configDir)
	if err != nil || ptr == nil || ptr.PreviousFile == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有可回滚的上一版（还没远程更新过，或上一版已被清理）"})
		return
	}
	target := resolveUpdateFile(configDir, ptr.PreviousFile)
	if _, err := os.Stat(target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "上一版二进制文件不见了，无法回滚"})
		return
	}
	// 回滚切换前同样复查（与更新同口径）。
	if n := s.runningCount(); n > 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("有 %d 个同步任务正在运行，这次回滚已取消、仍在运行当前版；等任务跑完再回滚 Agent", n)})
		return
	}
	next := &updatePointer{
		CurrentFile: ptr.PreviousFile, CurrentVersion: ptr.PreviousVersion,
		PreviousFile: ptr.CurrentFile, PreviousVersion: ptr.CurrentVersion,
	}
	if err := writeUpdatePointer(configDir, next); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "回滚指针写失败，仍在运行当前版：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, UpdateResponse{
		Version: next.CurrentVersion,
		Message: fmt.Sprintf("正在回滚到 %s，稍等几秒刷新状态确认", next.CurrentVersion),
	})
	scheduleExec(target)
}

// pruneOldUpdates keeps only the current + previous binaries
// in updates/ (the base install lives elsewhere and is never
// touched).
func pruneOldUpdates(dir string, ptr *updatePointer) {
	keep := map[string]bool{ptr.CurrentFile: true, ptr.PreviousFile: true}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || keep[e.Name()] || e.Name() == "current.json" {
			continue
		}
		if strings.HasPrefix(e.Name(), "zy-drive-agent-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
