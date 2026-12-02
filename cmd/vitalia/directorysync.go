package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fikua/fikua-vitalia/internal/config"
	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/dirsync"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/store"
)

const directorySyncUsage = "usage: vitalia directory-sync [--reset-doctorid-bindings] [--dry-run]"

// newDirectory builds the configured directory, or nil when there is none.
func newDirectory(cfg config.Config) enrollment.Directory {
	if cfg.DirectoryURL == nil {
		return nil
	}
	dirHTTP := &http.Client{Timeout: 15 * time.Second}
	if cfg.DirectoryKind == config.DirectoryKeycloak {
		return &directory.Keycloak{BaseURL: cfg.DirectoryURL, Realm: cfg.DirectoryRealm, ClientID: cfg.DirectoryClientID,
			ClientSecret: cfg.DirectoryClientSecret, Group: cfg.DirectoryGroup, HTTP: dirHTTP}
	}
	return &directory.Authentik{BaseURL: cfg.DirectoryURL, Token: cfg.DirectoryToken, Group: cfg.DirectoryGroup, HTTP: dirHTTP}
}

// runDirectorySync is `vitalia directory-sync`. It returns the exit code.
func runDirectorySync(args []string, logger *slog.Logger) int {
	fs := flag.NewFlagSet("directory-sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts dirsync.Options
	fs.BoolVar(&opts.ResetBindings, "reset-doctorid-bindings", false, "clear every stored DoctorID binding after the sync")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "print what would be done and change nothing")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, directorySyncUsage)
		return 2
	}
	if err := directorySync(opts, logger); err != nil {
		logger.Error("directory-sync failed", "err", err)
		return 1
	}
	return 0
}

func directorySync(opts dirsync.Options, logger *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	dir := newDirectory(cfg)
	if dir == nil {
		return errors.New("VITALIA_DIRECTORY_URL is required: there is no directory to sync to")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	_, err = dirsync.Run(ctx, st, dir, opts, logger)
	return err
}
