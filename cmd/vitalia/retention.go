package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fikua/fikua-vitalia/internal/config"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/store"
)

// runRetentionCount is `vitalia retention-count`: it logs how many rows the
// daily clean-up would delete now, per table, and deletes nothing. It returns
// the exit code.
func runRetentionCount(logger *slog.Logger) int {
	if err := retentionCount(logger); err != nil {
		logger.Error("retention-count failed", "err", err)
		return 1
	}
	return 0
}

func retentionCount(logger *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	n, err := st.CountExpired(ctx, enrollment.RetentionCutoffs(time.Now()))
	if err != nil {
		return err
	}
	logger.Info("the clean-up would delete", "webhook_events", n.WebhookEvents, "adapter_calls", n.AdapterCalls,
		"login_events", n.LoginEvents, "enrollments", n.Enrollments, "practitioners", n.Practitioners)
	return nil
}
