// SPDX-License-Identifier: MPL-2.0
// Command zydrive-fpdaemon is the resident File Provider
// helper (2026-12-18): a login-item daemon (LaunchAgent)
// hosting the Finder-mount backend — fpapi server +
// change-feed polling + descriptor — so mounts keep
// working after the desktop app quits. It shares the
// desktop's config dir (~/.config/zy-drive): same SQLite
// DB (WAL), same encrypted credentials, only FP-enabled
// mounts loaded. It never runs sync jobs and never
// registers domains (only the containing app can).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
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
	// Redact credentials from every log line (stderr now,
	// stderr+file once the log file opens below): provider
	// errors embed delta/page tokens and presigned URLs,
	// and the log file is what users paste into bug reports.
	log.SetOutput(logredact.NewWriter(os.Stderr))
	configDir := flag.String("config-dir", "", "configuration directory (default ~/.config/zy-drive)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Printf("zydrive-fpdaemon %s\n", version.AppVersion)
		return
	}
	dir := *configDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatalf("fp-helper: home dir: %v", err)
		}
		dir = filepath.Join(home, ".config", "zy-drive")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatalf("fp-helper: mkdir %s: %v", dir, err)
	}
	// Same log file as the desktop (poll lines land beside
	// the desktop's); launchd also captures stderr to
	// logs/fp-helper.log via the plist.
	if logDir := filepath.Join(dir, "logs"); os.MkdirAll(logDir, 0o700) == nil {
		if lf, err := os.OpenFile(filepath.Join(logDir, "desktop.log"),
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			log.SetOutput(logredact.NewWriter(io.MultiWriter(os.Stderr, lf)))
			log.SetFlags(log.LstdFlags)
		}
	}

	db, err := cache.Open(filepath.Join(dir, "app.db"))
	if err != nil {
		log.Fatalf("fp-helper: open db: %v", err)
	}
	defer db.Close()
	secrets, err := auth.LoadOrCreateMasterKey(dir)
	if err != nil {
		log.Fatalf("fp-helper: master key: %v", err)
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

	application := app.New(db, registry, transfer.NewQueue(db))
	application.SetSecrets(secrets)
	application.SetConfigDir(dir)
	if err := application.LoadCustomOAuthClients(filepath.Join(dir, "custom-oauth-clients.json")); err != nil {
		log.Printf("fp-helper: custom-oauth-clients.json: %v", err)
	}
	if err := application.ApplyProxySettings(); err != nil {
		log.Printf("fp-helper: proxy settings: %v (falling back to system proxy)", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := application.RunFPHelper(ctx); err != nil {
		log.Fatalf("fp-helper: %v", err)
	}
}
