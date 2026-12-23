// SPDX-License-Identifier: MPL-2.0
// Command zydrive-core is the headless Go core of the
// Swift-shell architecture (docs/swift-shell-plan.md): the same
// assembly as cmd/desktop (config, providers, mounts, transfer
// worker, File Provider init) minus the mygo window, serving
// the frontend and the DesktopService RPC interface over
// loopback HTTP (internal/coreserver). The Swift shell launches
// it, passes the bearer token via ZYDRIVE_CORE_TOKEN, and reads
// one ZYCORE_READY line from stdout for the bound address.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/coldstart"
	"github.com/luckzk/zy-drive/internal/coreserver"
	"github.com/luckzk/zy-drive/internal/crashlog"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/logredact"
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
)

func main() {
	log.SetOutput(logredact.NewWriter(os.Stderr))
	coldstart.Start("swift")
	configDir := flag.String("config-dir", "", "configuration directory (default ~/.config/zy-drive)")
	addr := flag.String("addr", "127.0.0.1:0", "loopback listen address")
	frontendDir := flag.String("frontend-dir", "frontend/dist", "built frontend directory")
	showVersion := flag.Bool("version", false, "print version and exit")
	noFP := flag.Bool("no-fp", false, "skip File Provider init (prototype against a copied config)")
	noRestore := flag.Bool("no-mount-restore", false, "skip FUSE mount-switch restore (prototype)")
	flag.Parse()
	if *showVersion {
		fmt.Printf("zydrive-core %s (protocol %s)\n", version.AppVersion, version.ProtocolVersion)
		return
	}
	// Inside ZyDrive.app the frontend ships in
	// Contents/Resources/frontend/dist (same probe as desktop).
	if _, err := os.Stat(*frontendDir); err != nil {
		if exe, err := os.Executable(); err == nil {
			for _, cand := range []string{
				filepath.Join(filepath.Dir(exe), "..", "Resources", "frontend", "dist"),
				filepath.Join(filepath.Dir(exe), "frontend", "dist"),
			} {
				if _, err := os.Stat(cand); err == nil {
					*frontendDir = cand
					break
				}
			}
		}
	}
	dir := *configDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatalf("core: home dir: %v", err)
		}
		dir = filepath.Join(home, ".config", "zy-drive")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatalf("core: mkdir %s: %v", dir, err)
	}
	// Crash capture + log file: same files as the desktop, so
	// [fp-poll] and crash evidence land in one place.
	stderrSink, crashErr := crashlog.Open(filepath.Join(dir, "logs"), version.AppVersion)
	termStderr := io.Writer(os.Stderr)
	if crashErr != nil {
		log.Printf("core: stderr capture unavailable: %v", crashErr)
	} else {
		termStderr = stderrSink.OriginalStderr()
		log.SetOutput(logredact.NewWriter(termStderr))
	}
	_ = stderrSink
	if logDir := filepath.Join(dir, "logs"); os.MkdirAll(logDir, 0o700) == nil {
		logPath := filepath.Join(logDir, "desktop.log")
		if fi, err := os.Stat(logPath); err == nil && fi.Size() > 10<<20 {
			_ = os.Rename(logPath, logPath+".1")
		}
		if lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			log.SetOutput(logredact.NewWriter(io.MultiWriter(termStderr, lf)))
			log.SetFlags(log.LstdFlags)
			log.Printf("core: log file %s", logPath)
			coldstart.LogProcessStart()
		}
	}

	db, err := cache.Open(filepath.Join(dir, "app.db"))
	if err != nil {
		log.Fatalf("core: open db: %v", err)
	}
	defer db.Close()
	if jobIDs, err := db.MarkInterruptedRuns("应用重启中断：上次运行还没结束应用就关了，已传完的文件保留，下次同步接着来。", time.Now()); err != nil {
		log.Printf("core: mark interrupted runs: %v", err)
	} else if len(jobIDs) > 0 {
		log.Printf("core: interrupted run(s) for %d job(s) marked 已中断", len(jobIDs))
	}
	secrets, err := auth.LoadOrCreateMasterKey(dir)
	if err != nil {
		log.Fatalf("core: master key: %v", err)
	}
	registry := storage.Default()
	registry.Register(domain.ProviderS3, s3.New)
	registry.Register(domain.ProviderDropbox, dropbox.New)
	registry.Register(domain.ProviderDrive, drive.New)
	registry.Register(domain.ProviderCloud189, cloud189.New)
	registry.Register(domain.ProviderDrime, drime.New)
	registry.Register(domain.ProviderOneDrive, onedrive.New)
	registry.Register(domain.ProviderBox, box.New)
	registry.Register(domain.ProviderPCloud, pcloud.New)
	registry.Register(domain.ProviderMega, mega.New)
	registry.Register(domain.ProviderLocal, local.New)

	queue := transfer.NewQueue(db)
	application := app.New(db, registry, queue)
	application.SetSecrets(secrets)
	application.SetConfigDir(dir)
	registerProLicense(dir, secrets)
	application.SetSearchIndexEnabled(true)
	if err := application.LoadAgents(); err != nil {
		log.Printf("core: restore agents: %v", err)
	}
	if n, err := application.MigrateLegacyOAuthClients(filepath.Join(dir, "oauth-clients.json"), filepath.Join(dir, "custom-oauth-clients.json")); err != nil {
		log.Printf("core: oauth-clients.json migration: %v", err)
	} else if n > 0 {
		log.Printf("core: migrated %d provider(s) into custom-oauth-clients.json", n)
	}
	if err := application.LoadCustomOAuthClients(filepath.Join(dir, "custom-oauth-clients.json")); err != nil {
		log.Printf("core: custom-oauth-clients.json: %v (own apps unavailable this run)", err)
	}
	if err := application.ApplyProxySettings(); err != nil {
		log.Printf("core: proxy settings: %v (falling back to system proxy)", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// ConfirmExit(true) in the page reaches this hook: shut the
	// core down gracefully (the shell then exits).
	application.SetQuitHook(stop)
	// Native pickers / open-at-login live in the Swift shell;
	// hooks are wired to the coreserver shell broker below once
	// the server exists (plan §4.4, stage 2).

	go application.LoadMountsAsync()
	if err := application.InitMountService(); err != nil {
		log.Printf("core: mount service: %v", err)
	}
	if !*noRestore {
		go func() {
			deadline := time.Now().Add(150 * time.Second)
			for application.MountsLoading() && time.Now().Before(deadline) {
				time.Sleep(500 * time.Millisecond)
			}
			application.RestoreMounts()
		}()
	}
	if err := application.InitPreviewCache(); err != nil {
		log.Printf("core: preview cache: %v", err)
	}
	worker := transfer.NewWorker(queue, application.ExecuteTransfer, 2, nil)
	application.Worker = worker
	worker.OnCompleted = func(t domain.Transfer) { application.RecordTransferBytes(t.Kind, t.Size) }
	application.ApplyTransferSettings()
	go worker.Start(ctx)
	if items, err := queue.RestoreInterrupted(); err != nil {
		log.Printf("core: restore interrupted: %v", err)
	} else if len(items) > 0 {
		log.Printf("core: %d interrupted transfer(s) restored", len(items))
	}

	token := os.Getenv("ZYDRIVE_CORE_TOKEN")
	if token == "" {
		log.Printf("core: ZYDRIVE_CORE_TOKEN empty; interface auth disabled (dev only)")
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("core: listen %s: %v", *addr, err)
	}
	coreSrv := coreserver.New(application, coreserver.Options{
		FrontendDir: *frontendDir,
		Token:       token,
	})
	// Domain management must run in the shell's main process
	// (core is a Helpers/ child; NSFileProviderManager rejects
	// it — stage 3 compile-Mac finding). Wire the broker hook,
	// then init File Provider in the background: the startup
	// domain re-register rides the page SSE stream, so it
	// waits for the page instead of blocking core-ready.
	application.SetFPDomainHook(coreSrv.FPDomainHook)
	if !*noFP {
		go func() {
			if err := application.InitFileProvider(); err != nil {
				log.Printf("core: file provider: %v", err)
			}
		}()
		defer application.ShutdownFileProvider()
	}
	application.SetPickFilesHook(coreSrv.PickFilesHook)
	application.SetPickFoldersHook(coreSrv.PickFoldersHook)
	loginGet, loginSet := coreSrv.LoginHooks()
	application.SetLoginHooks(loginGet, loginSet)
	srv := &http.Server{Handler: coreSrv.Handler()}
	ready, _ := json.Marshal(map[string]any{
		"addr":    ln.Addr().String(),
		"version": version.AppVersion,
	})
	coldstart.Mark("core-ready")
	fmt.Printf("ZYCORE_READY %s\n", ready)
	log.Printf("zydrive-core %s on http://%s", version.AppVersion, ln.Addr())
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("core: http: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	// End SSE streams first, or Shutdown waits out the timeout
	// on the page's /api/events connection (see coreserver.Close).
	coreSrv.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	application.ShutdownPlayer()
	if err := application.ShutdownMounts(); err != nil {
		log.Printf("core: shutdown mounts: %v", err)
	}
	if err := application.ClearPreviewCacheOnExit(); err != nil {
		log.Printf("core: clear preview cache on exit: %v", err)
	}
	log.Println("core: stopped")
}
