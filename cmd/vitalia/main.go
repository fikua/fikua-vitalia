// Command vitalia runs Clínica Vitalia, a fake healthcare platform that
// enrols its physicians through the DoctorID enrolment API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/config"
	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/doctorlogin"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/health"
	"github.com/fikua/fikua-vitalia/internal/store"
	"github.com/fikua/fikua-vitalia/internal/telemetry"
	"github.com/fikua/fikua-vitalia/internal/web"
	"github.com/fikua/fikua-vitalia/internal/webhook"
)

func main() {
	if health.IsHealthcheck() {
		os.Exit(health.Probe(config.ListenAddr()))
	}
	shutdown, err := telemetry.Setup(context.Background(), "vitalia")
	if err != nil {
		slog.Error("telemetry", "err", err)
		os.Exit(1)
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdown(flush)
	}()
	logger := slog.Default()
	if err := run(logger); err != nil {
		logger.Error("vitalia stopped", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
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

	var tokens cgcom.TokenSource = cgcom.StaticTokenSource(cfg.AdapterToken)
	if cfg.CGCOMTokenURL != "" {
		tokens, err = cgcom.NewPrivateKeyJWTSource(cgcom.TokenConfig{
			TokenURL: cfg.CGCOMTokenURL, Key: cfg.CGCOMSigningKey, Credential: cfg.CGCOMCredential, ClientID: cfg.CGCOMClientID,
			Audience: cfg.CGCOMTokenAudience, Tenant: cfg.CGCOMTenant, Scope: cfg.CGCOMTokenScope,
			HTTP: &http.Client{Timeout: cfg.AdapterTimeout},
		})
		if err != nil {
			return err
		}
	}
	client := cgcom.NewClient(cfg.AdapterBaseURL, &http.Client{Timeout: cfg.AdapterTimeout}, tokens, st)
	svc := enrollment.New(st, client, logger, cfg.RefreshOnWebhook)
	if cfg.DirectoryURL != nil {
		dirHTTP := &http.Client{Timeout: 15 * time.Second}
		if cfg.DirectoryKind == config.DirectoryKeycloak {
			svc.Directory = &directory.Keycloak{BaseURL: cfg.DirectoryURL, Realm: cfg.DirectoryRealm, ClientID: cfg.DirectoryClientID,
				ClientSecret: cfg.DirectoryClientSecret, Group: cfg.DirectoryGroup, HTTP: dirHTTP}
		} else {
			svc.Directory = &directory.Authentik{BaseURL: cfg.DirectoryURL, Token: cfg.DirectoryToken, Group: cfg.DirectoryGroup, HTTP: dirHTTP}
		}
	}
	receiver := &webhook.Receiver{Secret: cfg.WebhookSecret, Tolerance: cfg.SignatureTolerance, Sink: st,
		Notify: svc.Wake, Logger: logger}
	var login *doctorlogin.Client
	if cfg.OIDCIssuer != "" {
		login, err = doctorlogin.New(doctorlogin.Config{
			Issuer: cfg.OIDCIssuer, ClientID: cfg.OIDCClientID, RedirectURL: cfg.PublicURL.JoinPath("/profesional/callback").String(),
			Scopes: cfg.OIDCScopes, ACR: cfg.OIDCACR, SigningKey: cfg.OIDCSigningKey, Secret: cfg.OIDCSecret,
			HTTP: &http.Client{Timeout: 15 * time.Second},
		})
		if err != nil {
			return err
		}
	}
	var staff *doctorlogin.Client
	if cfg.StaffOIDCIssuer != "" {
		staff, err = doctorlogin.New(doctorlogin.Config{
			Issuer: cfg.StaffOIDCIssuer, ClientID: cfg.StaffOIDCClientID, Secret: cfg.StaffOIDCSecret,
			RedirectURL: cfg.PublicURL.JoinPath("/gestion/callback").String(), Scopes: []string{"openid", "profile", "email"},
			HTTP: &http.Client{Timeout: 15 * time.Second},
		})
		if err != nil {
			return err
		}
	}
	ui, err := web.New(web.Config{UIUser: cfg.UIUser, UIPassword: cfg.UIPassword, HidePasswordForm: !cfg.UIPasswordForm, PublicURL: cfg.PublicURL.String(), CookieSecure: cfg.CookieSecure,
		AdapterHost: cfg.AdapterBaseURL.String(), StaffLogin: staff, StaffGroup: cfg.StaffGroup, EnvLabel: cfg.EnvLabel}, st, svc, receiver, login, logger)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr: cfg.ListenAddr, Handler: telemetry.HTTPHandler(ui.Handler()),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second,
	}

	var wg sync.WaitGroup
	// Short safety-net interval: it also adopts the directory's enrolments.
	wg.Go(func() { svc.Run(ctx, 10*time.Second) })

	errc := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.ListenAddr, "adapter", cfg.AdapterBaseURL.String(), "oidc_issuer", cfg.OIDCIssuer, "staff_oidc_issuer", cfg.StaffOIDCIssuer, "directory", cfg.DirectoryURL != nil, "directory_kind", cfg.DirectoryKind, "env_label", cfg.EnvLabel,
			"token_configured", cfg.AdapterToken != "", "cgcom_private_key_jwt", cfg.CGCOMTokenURL != "", "webhook_path", web.WebhookPath)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		stop()
		wg.Wait()
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
