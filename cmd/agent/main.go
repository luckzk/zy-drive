// SPDX-License-Identifier: MPL-2.0
// Command zy-drive-agent is entry two: the headless Agent.
// It runs the Agent API (jobs, runs, SSE) and the in-process
// scheduler, and it executes the sync jobs stored in its own
// database. It has no UI. It must sit behind HTTPS (reverse proxy
// terminates TLS) with an API token — the port is never exposed bare.
//
// Self-hosted model (docs/monetization.md): the Agent runs on the
// customer's own server. Credentials reach it two ways, both in
// the user's own hands: the user exports an encrypted config
// bundle on the desktop, copies the file to the server
// themselves, and runs `zy-drive-agent import --file <bundle>`
// here — or the desktop pushes the same per-task bundle in one
// click (POST /api/bundles), as plaintext JSON over the SSH
// tunnel, authenticated by the API token and never by a
// passphrase. There is no central server, no account system,
// and no credential ever travels through any of our servers
// (there are none).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/agentrun"
	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/logredact"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/box"
	"github.com/luckzk/zy-drive/internal/storage/providers/cloud189"
	"github.com/luckzk/zy-drive/internal/storage/providers/drime"
	"github.com/luckzk/zy-drive/internal/storage/providers/drive"
	"github.com/luckzk/zy-drive/internal/storage/providers/dropbox"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
	"github.com/luckzk/zy-drive/internal/storage/providers/mega"
	"github.com/luckzk/zy-drive/internal/storage/providers/onedrive"
	"github.com/luckzk/zy-drive/internal/storage/providers/pcloud"
	"github.com/luckzk/zy-drive/internal/storage/providers/s3"
	"github.com/luckzk/zy-drive/internal/transfer"
	"github.com/luckzk/zy-drive/internal/version"
	"golang.org/x/term"
)

// installLogRedaction routes the standard logger through
// the redacting writer (2026-12-18, same as desktop/
// fphelper): Agent logs land in journald / a log file the
// user pastes into bug reports, and provider errors embed
// delta/cursor token URLs and Authorization headers. Only
// log output is touched — the fmt user output of the CLI
// subcommands (import/list/...) is not.
func installLogRedaction(w io.Writer) {
	log.SetOutput(logredact.NewWriter(w))
}

func main() {
	installLogRedaction(os.Stderr)
	log.SetPrefix("zy-drive-agent: ")
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "import":
			runImport(os.Args[2:])
			return
		case "list":
			runList(os.Args[2:])
			return
		case "list-mounts":
			runListMounts(os.Args[2:])
			return
		case "delete":
			runDelete(os.Args[2:])
			return
		case "version", "--version", "-version":
			fmt.Printf("zy-drive agent %s (protocol %s)\n", version.AppVersion, version.ProtocolVersion)
			return
		case "help", "--help", "-h":
			printUsage()
			return
		}
	}
	runServer(os.Args[1:])
}

func printUsage() {
	fmt.Println("用法：")
	fmt.Println("  zy-drive-agent [--addr 127.0.0.1:8080] [--token <token>] [--config-dir <dir>]")
	fmt.Println("      启动 Agent API + 定时调度器（默认只监听本机 8080）。")
	fmt.Println("  zy-drive-agent import --file <bundle.json> [--passphrase <口令>] [--config-dir <dir>]")
	fmt.Println("      导入桌面导出的加密配置包（网盘 + 同步任务）。口令不给时交互输入（不回显），")
	fmt.Println("      也可用环境变量 ZY_DRIVE_BUNDLE_PASSPHRASE。导入成功后包文件归档进")
	fmt.Println("      <config-dir>/bundles/<taskID>.json（任务在包就在），传入的临时文件会被删除。")
	fmt.Println("  zy-drive-agent list [--config-dir <dir>]")
	fmt.Println("      列出 Agent 上已导入的全部任务包（任务表 + bundles/ 目录 + 清单对照，不解密包）。")
	fmt.Println("  zy-drive-agent list-mounts [--config-dir <dir>]")
	fmt.Println("      列出 Agent 上已导入的全部网盘，并标出哪些没有任务在用（孤儿挂载：凭证还在，")
	fmt.Println("      但没有任务引用它——删任务时留下的盘、或导入中途失败 stranded 的盘，都在这里看）。")
	fmt.Println("  zy-drive-agent delete --task <id> [--config-dir <dir>]")
	fmt.Println("      删除指定任务：调度注销 → 删任务行与运行记录 → 删清单行 → 删包文件 →")
	fmt.Println("      按引用计数条件删网盘（还有别的任务在用就保留）。")
	fmt.Println("  zy-drive-agent version")
	fmt.Println("环境变量：ZY_DRIVE_AGENT_TOKEN（API 令牌；旧名 MCM_AGENT_TOKEN 仍可用）。")
}

// configDir resolves --config-dir or the default.
func configDir(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("home dir: %v", err)
	}
	return filepath.Join(home, ".config", "zy-drive-agent")
}

// buildAgentApp assembles the shared App over the Agent's own
// database: master key, mounts rebuilt from SQLite, settings
// applied. The Agent is an App without a UI.
func buildAgentApp(dir string) (*app.App, *cache.DB, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	secrets, err := auth.LoadOrCreateMasterKey(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("master key: %w", err)
	}
	db, err := cache.Open(filepath.Join(dir, "agent.db"))
	if err != nil {
		return nil, nil, fmt.Errorf("open db: %w", err)
	}
	registry := storage.Default()
	registry.Register(domain.ProviderS3, s3.New)
	registry.Register(domain.ProviderDropbox, dropbox.New)
	registry.Register(domain.ProviderDrive, drive.New)
	registry.Register(domain.ProviderCloud189, cloud189.New)
	registry.Register(domain.ProviderDrime, drime.New)
	registry.Register(domain.ProviderOneDrive, onedrive.New)
	registry.Register(domain.ProviderSharePoint, onedrive.New)
	registry.Register(domain.ProviderBox, box.New)
	registry.Register(domain.ProviderPCloud, pcloud.New)
	registry.Register(domain.ProviderMega, mega.New)
	registry.Register(domain.ProviderLocal, local.New)
	a := app.New(db, registry, transfer.NewQueue(db))
	a.SetSecrets(secrets)
	// Sync spool under the config dir (v0.72.67): the service
	// user's home may not exist, so the desktop's ~/.cache
	// default can never be created here — resumable upload
	// silently never engaged and every large file restarted
	// from zero after a drop. The config dir is the Agent's
	// state directory, writable by construction.
	a.SyncSpoolDir = filepath.Join(dir, "sync-spool")
	if err := a.LoadMounts(); err != nil {
		log.Printf("restore mounts: %v", err)
	}
	return a, db, nil
}

// runImport implements `zy-drive-agent import`.
func runImport(args []string) {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	file := fs.String("file", "", "加密配置包文件（桌面端导出）")
	passphrase := fs.String("passphrase", "", "配置包口令（不给则交互输入；也可用 ZY_DRIVE_BUNDLE_PASSPHRASE）")
	dirFlag := fs.String("config-dir", "", "configuration directory (default ~/.config/zy-drive-agent)")
	_ = fs.Parse(args)
	if strings.TrimSpace(*file) == "" {
		log.Fatal("import: 需要 --file <bundle.json>")
	}
	pass := strings.TrimSpace(*passphrase)
	if pass == "" {
		pass = strings.TrimSpace(os.Getenv("ZY_DRIVE_BUNDLE_PASSPHRASE"))
	}
	if pass == "" {
		fmt.Print("配置包口令：")
		b, err := term.ReadPassword(int(syscall.Stdin))
		fmt.Println()
		if err != nil {
			log.Fatalf("import: 读口令失败：%v", err)
		}
		pass = strings.TrimSpace(string(b))
	}
	if pass == "" {
		log.Fatal("import: 口令不能为空")
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		log.Fatalf("import: 读 %s 失败：%v", *file, err)
	}
	// Filename check (B6c, design §1.4): a task bundle's file
	// name carries its task ID; a name carrying a different ID
	// is almost certainly the wrong file. Renaming is a normal
	// user action, so this is a warning, not a refusal — the
	// taskId inside the (encrypted) envelope is the authority.
	if peek, err := agentapi.DecryptBundle(data, pass); err == nil {
		if warn := agentapi.ValidateTaskBundleFilename(peek, *file); warn != "" {
			log.Printf("import: 警告：%s", warn)
		}
	}
	dir := configDir(*dirFlag)
	// Update trampoline (v0.72.70): if a remote update left a
	// newer binary in <config-dir>/updates, exec into it
	// before serving — systemd restarts land on the new
	// version even though the unit still points at the base
	// install. No-op when there is nothing newer.
	agentapi.MaybeExecUpdatedBinary(dir)
	application, db, err := buildAgentApp(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	runner := agentrun.New(application, db, scheduler.New())
	runner.SetConfigDir(dir)
	bundle, err := runner.ImportBundle(data, pass)
	if err != nil {
		log.Fatalf("import: %v", err)
	}
	// Task bundle: the first line names the task (v0.24.0).
	if bundle.Scope == "task" && len(bundle.Jobs) == 1 {
		fmt.Printf("已导入任务包：%s（%s）\n", bundle.Jobs[0].Name, bundle.Jobs[0].ID)
	} else {
		fmt.Printf("已导入配置包（导出于 %s）：\n", bundle.ExportedAt.Format("2006-01-02 15:04"))
	}
	for _, bm := range bundle.Mounts {
		fmt.Printf("  网盘：%s（%s）\n", bm.Mount.DisplayName, bm.Mount.Provider)
	}
	for _, j := range bundle.Jobs {
		sched := j.Schedule
		if sched == "" {
			sched = "手动（不定时）"
		}
		fmt.Printf("  任务：%s（%s，%s）\n", j.Name, j.Direction, sched)
	}
	fmt.Printf("共 %d 个网盘、%d 个任务。定时任务已接上调度器，Agent 启动后按时跑。\n", len(bundle.Mounts), len(bundle.Jobs))
	// The bundle is archived under bundles/<taskID>.json; the file
	// handed to import was only the transport copy — remove it,
	// unless it already IS the archived copy.
	if abs, err := filepath.Abs(*file); err == nil {
		archived := false
		for _, j := range bundle.Jobs {
			if filepath.Join(dir, "bundles", j.ID+".json") == abs {
				archived = true
			}
		}
		if !archived {
			if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
				log.Printf("import: 临时包文件 %s 删失败（归档的包不受影响）：%v", abs, err)
			}
		}
	}
}

// runList implements `zy-drive-agent list`.
func runList(args []string) {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	dirFlag := fs.String("config-dir", "", "configuration directory (default ~/.config/zy-drive-agent)")
	_ = fs.Parse(args)
	dir := configDir(*dirFlag)
	// Update trampoline (v0.72.70): if a remote update left a
	// newer binary in <config-dir>/updates, exec into it
	// before serving — systemd restarts land on the new
	// version even though the unit still points at the base
	// install. No-op when there is nothing newer.
	agentapi.MaybeExecUpdatedBinary(dir)
	application, db, err := buildAgentApp(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	runner := agentrun.New(application, db, scheduler.New())
	runner.SetConfigDir(dir)
	infos, err := runner.ListBundles()
	if err != nil {
		log.Fatalf("list: %v", err)
	}
	if len(infos) == 0 {
		fmt.Println("没有已导入的任务包。")
		return
	}
	for _, in := range infos {
		sched := in.Schedule
		if sched == "" {
			sched = "手动（不定时）"
		}
		have := "包文件：有"
		if !in.HasFile {
			have = "包文件：无"
		}
		scope := "整包"
		if in.Scope == "task" {
			scope = "分包"
		}
		exported := ""
		if !in.ExportedAt.IsZero() {
			exported = "，导出于 " + in.ExportedAt.Format("2006-01-02 15:04")
		}
		fmt.Printf("%s  %s（%s，%s，%s%s）\n", in.JobID, in.Name, sched, scope, have, exported)
		if in.Mismatch != "" {
			fmt.Printf("  注意：%s\n", in.Mismatch)
		}
	}
}

// runListMounts implements `zy-drive-agent list-mounts` (B12):
// every stored mount, with the jobs using it — orphan mounts
// (credentials kept, no task using them) are flagged in plain
// words instead of sitting silently in the secrets table.
func runListMounts(args []string) {
	fs := flag.NewFlagSet("list-mounts", flag.ExitOnError)
	dirFlag := fs.String("config-dir", "", "configuration directory (default ~/.config/zy-drive-agent)")
	_ = fs.Parse(args)
	dir := configDir(*dirFlag)
	// Update trampoline (v0.72.70): if a remote update left a
	// newer binary in <config-dir>/updates, exec into it
	// before serving — systemd restarts land on the new
	// version even though the unit still points at the base
	// install. No-op when there is nothing newer.
	agentapi.MaybeExecUpdatedBinary(dir)
	application, db, err := buildAgentApp(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	runner := agentrun.New(application, db, scheduler.New())
	runner.SetConfigDir(dir)
	mounts, err := runner.ListMounts()
	if err != nil {
		log.Fatalf("list-mounts: %v", err)
	}
	if len(mounts) == 0 {
		fmt.Println("Agent 上还没有网盘（先导入配置包）。")
		return
	}
	for _, m := range mounts {
		if m.Orphan {
			fmt.Printf("%s  %s（%s）—— 没有任务在用（孤儿挂载：凭证还在库里）\n", m.ID, m.DisplayName, m.Provider)
		} else {
			fmt.Printf("%s  %s（%s）—— %d 个任务在用：%s\n", m.ID, m.DisplayName, m.Provider, len(m.UsedBy), strings.Join(m.UsedBy, "、"))
		}
	}
}

// runDelete implements `zy-drive-agent delete --task <id>`.
func runDelete(args []string) {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	taskID := fs.String("task", "", "要删除的任务 ID")
	dirFlag := fs.String("config-dir", "", "configuration directory (default ~/.config/zy-drive-agent)")
	_ = fs.Parse(args)
	if strings.TrimSpace(*taskID) == "" {
		log.Fatal("delete: 需要 --task <任务 ID>")
	}
	dir := configDir(*dirFlag)
	// Update trampoline (v0.72.70): if a remote update left a
	// newer binary in <config-dir>/updates, exec into it
	// before serving — systemd restarts land on the new
	// version even though the unit still points at the base
	// install. No-op when there is nothing newer.
	agentapi.MaybeExecUpdatedBinary(dir)
	application, db, err := buildAgentApp(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	runner := agentrun.New(application, db, scheduler.New())
	runner.SetConfigDir(dir)
	if err := runner.DeleteJob(*taskID); err != nil {
		log.Fatalf("delete: %v", err)
	}
	fmt.Printf("已删除任务 %s（任务行、运行记录、包清单与包文件已清；共用网盘按引用计数保留或删除）。\n", *taskID)
}

// runServer implements the default mode: API + scheduler.
func runServer(args []string) {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	token := fs.String("token", "", "API token (required in production; empty only for local dev)")
	dirFlag := fs.String("config-dir", "", "configuration directory (default ~/.config/zy-drive-agent)")
	showVersion := fs.Bool("version", false, "print version and exit")
	_ = fs.Parse(args)
	if *showVersion {
		fmt.Printf("zy-drive agent %s (protocol %s)\n", version.AppVersion, version.ProtocolVersion)
		return
	}
	apiToken := strings.TrimSpace(*token)
	if apiToken == "" {
		apiToken = strings.TrimSpace(os.Getenv("ZY_DRIVE_AGENT_TOKEN"))
	}
	if apiToken == "" {
		if legacy := strings.TrimSpace(os.Getenv("MCM_AGENT_TOKEN")); legacy != "" {
			log.Println("WARNING: MCM_AGENT_TOKEN is deprecated, use ZY_DRIVE_AGENT_TOKEN")
			apiToken = legacy
		}
	}
	if apiToken == "" {
		log.Println("WARNING: no --token given and ZY_DRIVE_AGENT_TOKEN is unset; API auth is disabled (local dev only)")
	}

	dir := configDir(*dirFlag)
	// Update trampoline (v0.72.70): if a remote update left a
	// newer binary in <config-dir>/updates, exec into it
	// before serving — systemd restarts land on the new
	// version even though the unit still points at the base
	// install. No-op when there is nothing newer.
	agentapi.MaybeExecUpdatedBinary(dir)
	application, db, err := buildAgentApp(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	// Startup cleanup (v0.72.38): runs left "running" by a
	// previous Agent life (binary swap, crash, kill) are
	// interrupted, not still running — rewrite them before the
	// scheduler or API can serve the stale status. Server path
	// only: CLI subcommands may run beside a live Agent and
	// must not touch its in-flight run.
	interruptedJobIDs, err := db.MarkInterruptedRuns("Agent 重启中断：上次运行还没结束 Agent 就停了，已传完的文件保留，重启后自动接着同步。", time.Now())
	if err != nil {
		log.Printf("mark interrupted runs: %v", err)
	} else if len(interruptedJobIDs) > 0 {
		log.Printf("interrupted run(s) for %d job(s) from a previous Agent life marked 已中断", len(interruptedJobIDs))
	}

	// Transfer worker: queued moves (batch copies the Agent itself
	// enqueues, e.g. sync plan items go through the sync runner,
	// not this queue — the worker is for ad-hoc transfers) run with
	// the stored concurrency/limit (defaults 4 / unlimited).
	worker := transfer.NewWorker(application.Queue, application.ExecuteTransfer, 2, nil)
	application.Worker = worker
	// Daily-stats ledger: every queued transfer that completes
	// records its bytes (see internal/app/transfer_stats.go).
	// The Agent counts into its own database; the desktop's
	// dock shows the desktop's numbers only.
	worker.OnCompleted = func(t domain.Transfer) { application.RecordTransferBytes(t.Kind, t.Size) }
	application.ApplyTransferSettings()
	application.ApplyProxySettings()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go worker.Start(ctx)
	if items, err := application.Queue.RestoreInterrupted(); err != nil {
		log.Printf("restore interrupted: %v", err)
	} else if len(items) > 0 {
		log.Printf("%d interrupted transfer(s) restored", len(items))
	}

	// Scheduler + runner: stored jobs fire on their own clock;
	// every run is recorded in agent.db and visible to the desktop.
	sched := scheduler.New()
	runner := agentrun.New(application, db, sched)
	runner.SetConfigDir(dir)
	// Live run progress (v0.44.0): the sync runner reports each
	// file to the Agent runner, which serves it on
	// GET /api/jobs/:id/progress for the desktop's poll.
	// Bytes (v0.48.0): the runner also reports every chunk read
	// from the source, so the poll shows speed, not just counts.
	application.SyncProgressHook = runner.RecordSyncProgress
	application.SyncBytesHook = runner.RecordSyncBytes
	application.SyncPhaseBytesHook = runner.RecordSyncPhaseBytes
	application.SyncPhaseSeedHook = runner.RecordSyncPhaseSeed
	// Task detail (v0.72.35): per-step log lines + per-item
	// outcomes feed the same progress entry, so an Agent task
	// card shows phase/counts/log like a local one.
	application.SyncLogHook = runner.RecordSyncLog
	application.SyncResultHook = runner.RecordSyncResult
	application.SyncItemBytesHook = runner.RecordSyncItemBytes
	// Startup: read-only bundle reconcile (warnings only — a
	// damaged bundle file never stops a runnable job) + retry
	// bundle deletions promised by earlier job deletes.
	runner.ReconcileBundles()
	runner.RetryPendingCleanups()
	srv := agentapi.NewServer(apiToken)
	if err := srv.SetStore(db); err != nil {
		log.Fatalf("load jobs: %v", err)
	}
	srv.SetExecutor(runner)
	srv.SetRuntimeInfo(dir, filepath.Join(dir, "sync-spool"))
	runner.SetPublish(srv.Publish)
	if err := runner.RegisterJobs(); err != nil {
		log.Fatalf("register jobs: %v", err)
	}
	go sched.Start(ctx)
	// Auto-resume (v0.72.42): jobs whose last run this restart
	// interrupted continue on their own (snapshot reuse inside
	// PlanForRun) — no manual 立即同步 after an Agent update.
	// Manually cancelled / paused jobs are not resumed.
	if n := runner.ResumeInterruptedJobs(interruptedJobIDs); n > 0 {
		log.Printf("%d interrupted job(s) auto-resumed after restart", n)
	}

	httpSrv := &http.Server{
		Addr:         *addr,
		Handler:      srv.Handler(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // SSE streams stay open
	}
	log.Printf("zy-drive agent %s (protocol %s) on http://%s", version.AppVersion, version.ProtocolVersion, *addr)
	log.Printf("config dir: %s (import a bundle with: zy-drive-agent import --file <bundle.json>)", dir)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("http: %v", err)
		}
	}()
	<-ctx.Done()
	_ = httpSrv.Shutdown(context.Background())
	log.Println("stopped")
}
