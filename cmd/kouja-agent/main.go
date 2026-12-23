package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/voidstarit/kouja/internal/adminui"
	"github.com/voidstarit/kouja/internal/agent"
	"github.com/voidstarit/kouja/internal/audit"
	"github.com/voidstarit/kouja/internal/config"
	"github.com/voidstarit/kouja/internal/credential"
	"github.com/voidstarit/kouja/internal/hostid"
	"github.com/voidstarit/kouja/internal/lvm"
	"github.com/voidstarit/kouja/internal/naming"
	"github.com/voidstarit/kouja/internal/observability"
	"github.com/voidstarit/kouja/internal/operations"
	"github.com/voidstarit/kouja/internal/pki"
	"github.com/voidstarit/kouja/internal/state"
	"github.com/voidstarit/kouja/internal/target"
	"golang.org/x/sys/unix"
)

var agentVersion = "dev"

const apiVersion = "v1"

func main() {
	if err := run(); err != nil {
		slog.Error("agent stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "/etc/kouja/config.yaml", "path to the agent configuration")
	checkConfig := flag.Bool("check-config", false, "validate the configuration and exit")
	flag.Parse()

	cfg, configData, err := config.LoadCoreWithData(*configPath)
	if err != nil {
		return err
	}
	if *checkConfig {
		_, _ = fmt.Fprintln(os.Stdout, "configuration valid")
		return nil
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	if err := agent.CheckDependencies(context.Background(), cfg); err != nil {
		return err
	}
	lock, err := acquireLock(filepath.Join(cfg.DataDir, "lock"))
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	store, err := state.Open(context.Background(), filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	hostManager := hostid.New(cfg.HostIDFile, store)
	hostUUID, err := hostManager.Ensure(context.Background())
	if err != nil {
		return err
	}
	bootState, err := hostManager.BootState(context.Background())
	if err != nil {
		return err
	}
	logger.Info("startup boot state", "boot_id", bootState.Current,
		"previous_boot_id", bootState.Previous, "changed", bootState.Changed)

	credentials, err := credential.Open(store, cfg.SecretKeyFile)
	if err != nil {
		return err
	}
	lvmBackend := lvm.New(
		lvm.WithHeadroom(cfg.Storage.HeadroomPercent, cfg.Storage.HeadroomMinBytes),
		lvm.WithCriticalPaths([]string{"/", cfg.DataDir, cfg.State.BackupDir}),
	)
	iscsi := target.NewISCSI(target.NewConfigFS(""))
	nvme := target.NewNVMe(target.NewConfigFS(""))
	exporters := map[string]target.Exporter{"iscsi": iscsi, "nvme-tcp": nvme}
	vgClassGate := &sync.Mutex{}
	classMap := agent.NewClassMap(cfg.Storage.Classes, *configPath)
	vgManager := agent.NewVGManager(store, lvmBackend, classMap)
	metrics := observability.New()
	health := agent.NewHealthMonitor(metrics)
	otelReporter, err := observability.NewOTel(context.Background(), observability.OTelOptions{
		Enabled:        cfg.Observability.OTel.Enabled,
		ServiceName:    cfg.Observability.OTel.ServiceName,
		ServiceVersion: agentVersion,
		HostUUID:       hostUUID,
		StorageClass:   classMap.ClassName,
		Logger:         logger,
		Metrics:        metrics,
		Volumes: func(ctx context.Context) ([]state.VolumeStatus, error) {
			var statuses []state.VolumeStatus
			err := store.Transact(ctx, func(tx state.Tx) error {
				values, err := tx.ListVolumeStatusesAll()
				statuses = values
				return err
			})
			return statuses, err
		},
	})
	if err != nil {
		logger.Error("OpenTelemetry metrics disabled", "error", err)
	}
	if otelReporter != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := otelReporter.Shutdown(shutdownCtx); err != nil {
				logger.Error("OpenTelemetry shutdown failed", "error", err)
			}
		}()
	}
	auditRecorder := audit.NewRecorder(store, logger, metrics)
	validators := naming.NewValidators()
	vgClassManager := agent.NewVGClassManager(vgManager, classMap, vgClassGate, auditRecorder)

	stepTimeouts := make(map[operations.Action]time.Duration)
	for action, seconds := range cfg.Operations.StepTimeoutSecs {
		stepTimeouts[operations.Action(action)] = time.Duration(seconds) * time.Second
	}
	manager := operations.New(store, lvmBackend, iscsi, nvme, credentials, operations.Options{
		MaxAttempts:  cfg.Operations.MaxAttempts,
		TotalTimeout: time.Duration(cfg.Operations.TotalTimeoutSecs) * time.Second,
		StepTimeouts: stepTimeouts,
		Metrics:      metrics,
	})

	admission := agent.NewAdmission(
		cfg.Admission.MaxConcurrentOperations,
		cfg.Admission.PerCallerOperations,
		cfg.Admission.CapacityRequestsPerSec,
	)
	volumeService := agent.NewVolumeService(store, lvmBackend, manager, credentials, agent.ServiceOptions{
		HostUUID:       hostUUID,
		AgentVersion:   agentVersion,
		APIVersion:     apiVersion,
		ISCSIEnabled:   cfg.Targets.ISCSI.Enabled,
		ISCSIPrefix:    cfg.Targets.ISCSI.IQNPrefix,
		ISCSIPortals:   cfg.Targets.ISCSI.Portals,
		NVMeEnabled:    cfg.Targets.NVMeTCP.Enabled,
		NVMePrefix:     cfg.Targets.NVMeTCP.NQNPrefix,
		NVMePortals:    cfg.Targets.NVMeTCP.Portals,
		Ready:          health.Ready,
		Admission:      admission,
		Capabilities:   []string{"certificates", "storage_classes"},
		StorageClasses: cfg.Storage.Classes,
		Classes:        classMap,
	})
	pkiService, err := pki.New(pki.Options{
		Config: cfg, Store: store, Audit: auditRecorder, Logger: logger,
		Metrics: metrics, Naming: validators,
	})
	if err != nil {
		return err
	}
	adminOptions := []agent.AdminOption{
		agent.WithTargetExporters(exporters),
		agent.WithCredentialManager(credentials),
		agent.WithDriftRetrier(manager),
		agent.WithStorageClasses(cfg.Storage.Classes),
		agent.WithClassRegistry(classMap),
		agent.WithVGService(vgManager),
		agent.WithVGClassGate(vgClassGate),
		agent.WithVGClassManager(vgClassManager),
	}
	adminOptions = append(adminOptions, agent.WithCertificateService(pkiService, pkiService, pkiService, pkiService))
	adminService := agent.NewAdminService(store, lvmBackend, adminOptions...)
	serverOptions := []agent.ServerOption{agent.WithReadiness(health.StartupComplete), agent.WithHealthStatus(health.Snapshot), agent.WithMetrics(metrics), agent.WithOTelMetrics(otelReporter), agent.WithRevocationChecker(pkiService)}
	server, err := agent.NewServer(cfg, volumeService, adminService, serverOptions...)
	if err != nil {
		return err
	}
	health.SetObserver(func(snapshot agent.HealthSnapshot) {
		server.SetReady(snapshot.Ready)
	})
	var metricsServer *observability.HTTPServer
	var metricsDone chan struct{}
	if cfg.Observability.Metrics.Enabled {
		metricsHandler := metrics.Handler()
		if otelReporter != nil {
			metricsHandler = otelReporter.Handler()
		}
		metricsServer, err = observability.NewHTTPServer(cfg.Observability.Metrics.Address, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/metrics" {
				http.NotFound(response, request)
				return
			}
			metricsHandler.ServeHTTP(response, request)
		}))
		if err != nil {
			logger.Error("metrics listener failed to start", "error", err)
		} else {
			metricsDone = make(chan struct{})
			logger.Warn("plaintext metrics listener enabled without authentication", "address", metricsServer.Addr().String())
			go func() {
				defer close(metricsDone)
				if err := metricsServer.Serve(); err != nil {
					logger.Error("metrics listener stopped", "error", err)
				}
			}()
		}
	}
	metrics.Set("kouja_admin_ui_up", 0)
	adminServer := startAdminServer(cfg, adminui.Options{
		ConfigPath: *configPath, Config: cfg, ConfigData: configData,
		Store: store, Capacity: lvmBackend, VGs: vgManager, Classes: classMap,
		VGClass: vgClassManager,
		Issuer:  pkiService, Registry: pkiService, ExternalRevoker: pkiService,
		Files: pkiService, CAStatus: pkiService,
		Ready: health.Ready, HostUUID: hostUUID, AgentVersion: agentVersion,
		APIVersion: apiVersion, StartedAt: time.Now(), Logger: logger, Metrics: metrics,
		TargetMetrics: iscsi, DisableTarget: manager, EnableTarget: manager,
		VGClassGate: vgClassGate,
	})
	if adminServer != nil {
		logger.Warn("local admin UI enabled without authentication; any local process is root-equivalent",
			"address", cfg.AdminUI.Address)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdownAdmin := func() {
		if adminServer != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = adminServer.Shutdown(shutdownCtx)
			cancel()
		}
	}
	shutdownMetrics := func() {
		if metricsServer == nil {
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = metricsServer.Shutdown(shutdownCtx)
		cancel()
		if metricsDone != nil {
			<-metricsDone
		}
	}
	shutdown := func() {
		health.SetStartupReady(false)
		server.SetReady(false)
		shutdownAdmin()
		shutdownMetrics()
		server.Stop()
	}
	certDone := make(chan struct{})
	go func() {
		defer close(certDone)
		if err := pkiService.Run(ctx); err != nil {
			logger.Error("certificate cleanup stopped", "error", err)
		}
	}()
	abort := func() {
		stop()
		shutdown()
		<-certDone
	}
	fail := func(err error) error {
		abort()
		return err
	}
	reconciler := agent.NewReconciler(store, lvmBackend, exporters,
		time.Duration(cfg.State.ReconcileIntervalSeconds)*time.Second,
		agent.WithReconcilerCredentials(credentials),
		agent.WithReconcilerHealth(health),
		agent.WithReconcilerOperationAuditor(manager))

	if err := manager.Resume(ctx); err != nil {
		return fail(fmt.Errorf("startup operation recovery: %w", err))
	}

	logger.Info("agent listening", "address", cfg.Listen.Address, "host_uuid", hostUUID)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve() }()

	// Serve before reconciliation so /readyz and the gRPC health service can
	// report 503/NOT_SERVING while the host rebuilds its data path.
	if err := agent.InitializeVGs(ctx, store, lvmBackend, cfg.EffectiveVGs()); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			abort()
			return nil
		}
		return fail(fmt.Errorf("startup VG verification: %w", err))
	}
	if err := agent.ActivateManagedLVs(ctx, store, lvmBackend); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			abort()
			return nil
		}
		return fail(fmt.Errorf("startup LV activation: %w", err))
	}
	if err := agent.RestoreExports(ctx, agent.RestoreOptions{
		Store: store, LVM: lvmBackend, Credentials: credentials, Exporters: exporters,
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			abort()
			return nil
		}
		return fail(fmt.Errorf("startup export restore: %w", err))
	}
	if err := reconciler.Reconcile(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			abort()
			return nil
		}
		return fail(fmt.Errorf("startup reconciliation: %w", err))
	}
	if _, err := hostManager.RecordBootID(ctx); err != nil {
		return fail(fmt.Errorf("record boot id: %w", err))
	}
	select {
	case err := <-serveErr:
		abort()
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	default:
	}

	health.SetStartupReady(true)
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		reconciler.Run(ctx)
	}()
	if adminServer != nil {
		if err := adminServer.MarkRunning(); err != nil {
			logger.Error("write last-good configuration", "error", err)
		}
		go func() {
			if err := adminServer.Serve(); err != nil {
				logger.Error("admin UI server stopped", "error", err)
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = adminServer.Shutdown(shutdownCtx)
				cancel()
			}
		}()
	}

	select {
	case <-ctx.Done():
		health.SetStartupReady(false)
		server.SetReady(false)
		shutdownAdmin()
		shutdownMetrics()
		server.GracefulStop()
		<-reconcileDone
		<-certDone
		return nil
	case err := <-serveErr:
		health.SetStartupReady(false)
		server.SetReady(false)
		stop()
		shutdownAdmin()
		shutdownMetrics()
		server.Stop()
		<-reconcileDone
		<-certDone
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}
}

func startAdminServer(cfg *config.Config, options adminui.Options) *adminui.Server {
	if cfg == nil || !cfg.AdminUI.Enabled {
		return nil
	}
	server, err := adminui.New(options)
	if err != nil {
		slog.Error("admin UI listener failed; continuing without it", "error", err)
		return nil
	}
	return server
}

func acquireLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // path is the configured data-directory lock
	if err != nil {
		return nil, fmt.Errorf("open agent lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("another agent instance holds %s: %w", path, err)
	}
	return file, nil
}
