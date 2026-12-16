package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"stacknest/server/internal/activity"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/buildinfo"
	"stacknest/server/internal/config"
	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/dockerrunner"
	"stacknest/server/internal/doctor"
	"stacknest/server/internal/egress"
	"stacknest/server/internal/httpserver"
	"stacknest/server/internal/postgres"
	"stacknest/server/internal/project"
	"stacknest/server/internal/staticdeploy"
	"stacknest/server/internal/storage"
	"stacknest/server/internal/traffic"
)

// main 配置结构化日志并启动服务。
func main() {
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		code := doctor.Main(ctx, config.Load(), os.Args[2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("stacknest stopped", "error", err)
		os.Exit(1)
	}
}

// run 初始化持久化、恢复流程及 HTTP 服务。
func run() error {
	cfg := config.Load()
	if len(os.Args) > 1 {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if os.Args[1] == "version" {
			return json.NewEncoder(os.Stdout).Encode(buildinfo.Current())
		}
		if os.Args[1] == "docker-runner" {
			runner, err := dockerrunner.New(ctx, "/var/run/docker.sock", cfg.DataDir, "/docker-storage")
			if err != nil {
				return err
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if err := traffic.Collect(ctx, cfg.DataDir); err != nil {
					slog.Error("访问统计采集停止", "error", err)
				}
			}()
			defer func() { stop(); <-done }()
			return runner.Serve(ctx, cfg.RunnerSocket)
		}
		if os.Args[1] == "runner-health" {
			return containerapp.NewClient(cfg.RunnerSocket).Health(ctx)
		}
		if os.Args[1] == "apps-freeze" || os.Args[1] == "apps-thaw" {
			task, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			return containerapp.NewClient(cfg.RunnerSocket).Maintenance(task, os.Args[1] == "apps-freeze")
		}
		return errors.New("unknown command")
	}

	if err := auth.ValidateSecret(cfg.AuthSecret); err != nil {
		return err
	}
	connectCtx, cancelConnect := context.WithTimeout(context.Background(), 10*time.Second)
	store, err := postgres.Open(connectCtx, cfg.DatabaseURL)
	cancelConnect()
	if err != nil {
		return err
	}
	defer store.Close()

	guard := storage.New(cfg.DataDir)
	activityLog, err := activity.New(cfg.DataDir)
	if err != nil {
		return err
	}
	deployer := staticdeploy.New(staticdeploy.Config{
		DataDir:  cfg.DataDir,
		MaxFiles: storage.MaxFiles,
		MaxBytes: storage.MaxExpandedBytes,
		Guard:    guard,
	})
	recoverCtx, cancelRecover := context.WithTimeout(context.Background(), 30*time.Second)
	err = deployer.RecoverRevisions(recoverCtx, store.Get)
	if err == nil {
		err = deployer.RecoverDeletions(recoverCtx, store.Get)
	}
	if err == nil {
		err = deployer.RecoverPublications(recoverCtx, store.Get)
	}
	if err == nil {
		err = deployer.RecoverDrafts(recoverCtx, store.Get)
	}
	if err == nil {
		err = deployer.RecoverAccess(recoverCtx, store.ListSiteAccess)
	}
	cancelRecover()
	if err != nil {
		return err
	}
	projects := project.NewService(store, deployer)
	if err := deployer.RecoverExports(); err != nil {
		return err
	}
	mailer, err := auth.NewSMTPMailer(auth.SMTPConfig{
		Host:     cfg.SMTPHost,
		Port:     cfg.SMTPPort,
		Username: cfg.SMTPUser,
		Password: cfg.SMTPPassword,
	})
	if err != nil {
		return err
	}
	authService, err := auth.NewService(store, mailer, cfg.AuthSecret)
	if err != nil {
		return err
	}
	if err := authService.BootstrapUsers(context.Background(), cfg.AuthAdminEmail, cfg.AuthInitialUserEmail); err != nil {
		return err
	}

	if err := authService.SetSuperAdmin(context.Background(), cfg.AuthSuperAdminEmail); err != nil {
		return err
	}

	// inspect 复用 CLI 诊断，只向 HTTP 层传递安全摘要。
	inspect := func(ctx context.Context) doctor.Report { return doctor.Inspect(ctx, cfg) }
	apps := containerapp.New(store, containerapp.NewClient(cfg.RunnerSocket), cfg.AuthSecret, guard, activityLog)
	registry := &traffic.Registry{Dir: cfg.DataDir, BaseDomain: cfg.BaseDomain, Load: store.TrafficTargets}
	server := httpserver.New(httpserver.Config{
		Traffic:            registry,
		DeployTokens:       store,
		AppDeployTokens:    store,
		Apps:               apps,
		Network:            egress.NewClient(cfg.EgressSocket),
		Addr:               cfg.Addr,
		WebDir:             cfg.WebDir,
		SitesDir:           cfg.SitesDir(),
		AdminDomain:        cfg.AdminDomain,
		BaseDomain:         cfg.BaseDomain,
		BackupStatusFile:   cfg.BackupStatusFile,
		InvitationLoginURL: cfg.InvitationLoginURL,
		MaxUploadSize:      cfg.MaxUploadSize,
		Storage:            guard,
		CheckDatabase:      store.Ping,
		DatabaseSize:       store.DatabaseSize,
		Inspect:            inspect,
		Activity:           activityLog,
	}, projects, authService)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	workerDone := make(chan struct{})
	if err := registry.Refresh(ctx); err != nil {
		slog.Warn("初始化访问统计域名失败", "error", err)
	}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := registry.Refresh(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("同步访问统计域名失败", "error", err)
				}
			}
		}
	}()
	if cfg.RunnerSocket != "" {
		go func() { defer close(workerDone); apps.Run(ctx) }()
	} else {
		close(workerDone)
	}
	defer func() { stop(); <-workerDone }()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("StackNest server started", "addr", cfg.Addr)
		errCh <- server.Run()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
}
