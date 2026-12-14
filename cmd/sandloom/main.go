package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/fliaping/sandloom/internal/blobstore"
	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/doctor"
	"github.com/fliaping/sandloom/internal/httpapi"
	"github.com/fliaping/sandloom/internal/landlock"
	"github.com/fliaping/sandloom/internal/layerfs"
	"github.com/fliaping/sandloom/internal/observability"
	"github.com/fliaping/sandloom/internal/preflight"
	"github.com/fliaping/sandloom/internal/registry"
	sbxruntime "github.com/fliaping/sandloom/internal/runtime"
	"github.com/fliaping/sandloom/internal/service"
	"github.com/fliaping/sandloom/internal/storage"
	"github.com/fliaping/sandloom/internal/workspace"
	"github.com/fliaping/sandloom/pkg/spi"
	_ "github.com/fliaping/sandloom/pkg/spi/extplugin"
)

func main() {
	// Fast-path subcommands before logging / server bootstrap.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "uid-helper":
			os.Exit(workspace.RunHelperLoop())
		case "landlock-exec":
			os.Exit(landlock.RunCLI(os.Args[2:]))
		case "doctor":
			os.Exit(doctor.Run(os.Args[2:], os.Stdout))
		}
	}

	os.Exit(runServer())
}

func runServer() int {
	startupLog := os.Getenv("SANDBOX_STARTUP_LOG_PATH")
	if startupLog == "" {
		startupLog = "/tmp/agent-sandbox-startup.log"
	}
	observability.Configure(filepath.Dir(startupLog), "")
	defer observability.Close()

	settings, err := config.Load()
	if err != nil {
		failStartup(startupLog, "settings", err)
		return 3
	}
	if settings.TelemetrySink != "" {
		sink, err := spi.CreateTelemetrySink(settings.TelemetrySink, settings.ToSPIConfig())
		if err != nil {
			failStartup(startupLog, "telemetry_sink", err)
			return 3
		}
		observability.AttachSink(settings.TelemetrySink, sink)
	}

	if settings.WorkspaceBackend == "layerfs" {
		mode, err := layerfs.CheckFuseMountMode(settings.UIDStart, settings.UIDEnd)
		if err != nil {
			failStartup(startupLog, "layerfs_mount_mode", err)
			return 3
		}
		observability.Event("layerfs_mount_mode", "INFO", map[string]any{
			"outcome": mode,
		})
	}

	store, err := blobstore.New(settings)
	if err != nil {
		failStartup(startupLog, "blobstore", err)
		return 3
	}

	db, err := storage.New(settings)
	if err != nil {
		failStartup(startupLog, "database", err)
		return 3
	}
	defer func() { _ = db.Close() }()

	reg, err := registry.New(settings)
	if err != nil {
		failStartup(startupLog, "registry", err)
		return 3
	}
	defer func() { _ = reg.Close() }()

	rt, err := sbxruntime.NewBackend(settings, store)
	if err != nil {
		failStartup(startupLog, "runtime", err)
		return 3
	}
	defer rt.Shutdown()

	svc := service.New(settings, db, reg, rt, store)
	if settings.CredentialBroker != "" && settings.CredentialBroker != "disabled" {
		broker, err := spi.CreateCredentialBroker(settings.CredentialBroker, settings.ToSPIConfig())
		if err != nil {
			failStartup(startupLog, "credential_broker", err)
			return 3
		}
		defer func() { _ = broker.Close() }()
		svc.CredentialBroker = broker
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := db.Connect(ctx); err != nil {
		failStartup(startupLog, "database_connect", err)
		return 3
	}

	observability.Event("agent_sandbox_booting", "INFO", map[string]any{
		"worker_id":    svc.WorkerID,
		"worker_epoch": svc.WorkerEpoch,
	})
	preflight.WriteStartupMarker(
		startupLog,
		"starting",
		fmt.Sprintf("phase=http,host=%s,port=%d", settings.Host, settings.Port),
	)

	if err := svc.Start(ctx); err != nil {
		failStartup(startupLog, "service_start", err)
		return 3
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		svc.Stop(shutCtx)
	}()

	srv := httpapi.NewServer(svc)
	addr := fmt.Sprintf("%s:%d", settings.Host, settings.Port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return 0
	case err := <-errCh:
		if err != nil {
			failStartup(startupLog, "http_listen", err)
			return 3
		}
		return 0
	}
}

func failStartup(startupLog, phase string, err error) {
	observability.Event("agent_sandbox_startup_crashed", "ERROR", map[string]any{
		"error_type": phase,
		"message":    err.Error(),
	})
	preflight.WriteStartupMarker(
		startupLog,
		"failed",
		fmt.Sprintf("phase=%s", phase),
	)
	_, _ = fmt.Fprintf(os.Stderr, "agent-sandbox startup crashed (%s): %v\n", phase, err)
}
