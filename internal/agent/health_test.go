package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/voidstarit/kouja/gen/kouja/v1"
	"github.com/voidstarit/kouja/internal/config"
	"github.com/voidstarit/kouja/internal/lvm"
	"github.com/voidstarit/kouja/internal/observability"
	"github.com/voidstarit/kouja/internal/target"
)

func TestEvaluateHealth(t *testing.T) {
	cases := []struct {
		name       string
		snapshot   HealthSnapshot
		startup    bool
		wantReady  bool
		wantReason string
	}{
		{name: "startup incomplete", startup: false, wantReason: "startup reconciliation in progress"},
		{name: "empty host ready", startup: true, wantReady: true},
		{name: "exports without targets", snapshot: HealthSnapshot{Exports: 2}, startup: true, wantReason: "no live targets for exported volumes"},
		{name: "partial targets degraded", snapshot: HealthSnapshot{Exports: 2, Targets: 1}, startup: true, wantReady: true},
		{name: "drift degraded", snapshot: HealthSnapshot{Exports: 1, Targets: 1, DriftVolumes: 1}, startup: true, wantReady: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := evaluateHealth(testCase.snapshot, testCase.startup)
			if got.Ready != testCase.wantReady {
				t.Fatalf("Ready = %v, want %v: %#v", got.Ready, testCase.wantReady, got)
			}
			if testCase.wantReason != "" && got.Reason != testCase.wantReason {
				t.Fatalf("Reason = %q, want %q", got.Reason, testCase.wantReason)
			}
			if !testCase.wantReady && got.Ready {
				t.Fatalf("unexpected ready snapshot: %#v", got)
			}
		})
	}
}

func TestHealthMonitorMetricsAndReconcileSnapshot(t *testing.T) {
	metrics := observability.New()
	monitor := NewHealthMonitor(metrics)
	monitor.Update(HealthSnapshot{Volumes: 2, Exports: 2, Targets: 0, DriftVolumes: 1, ObservedAt: time.Now()})
	monitor.SetStartupReady(true)
	snapshot := monitor.Snapshot()
	if snapshot.Ready || !snapshot.Degraded || snapshot.Reason != "no live targets for exported volumes" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	_, gauges := metrics.Snapshot()
	if gauges["kouja_ready"] != 0 || gauges["kouja_drift_volumes"] != 1 || gauges["kouja_volumes"] != 2 || gauges["kouja_targets"] != 0 {
		t.Fatalf("gauges = %#v", gauges)
	}

	store := newAgentStore(t)
	owner := "spiffe://kouja/caller/one"
	addAgentVolume(t, store, owner, "vol1", "resource-1", "exported")
	addDriftExport(t, store, owner)
	backend := &reconcileLVM{
		fakeLVM: &fakeLVM{},
		observations: map[string]lvm.LV{
			"vg1/kouja-resource-1": {VG: "vg1", Name: "kouja-resource-1", SizeBytes: 1 << 30},
		},
	}
	exporter := &reconcileTarget{observation: target.ExportObservation{
		TargetPresent: true, ACLPresent: true, SessionState: target.SessionNone,
		ObservedInitiator: "iqn.initiator",
	}}
	health := NewHealthMonitor()
	reconciler := NewReconciler(store, backend, map[string]target.Exporter{"iscsi": exporter}, time.Minute,
		WithReconcilerHealth(health))
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	health.SetStartupReady(true)
	snapshot = health.Snapshot()
	if !snapshot.Ready || snapshot.Volumes != 1 || snapshot.Exports != 1 || snapshot.Targets != 1 || snapshot.DriftVolumes != 0 {
		t.Fatalf("reconciled snapshot = %#v", snapshot)
	}
}

func TestReadyzJSONReportsCountsAndFailsWithoutTargets(t *testing.T) {
	cert, key, ca := agentTLSFiles(t)
	cfg := config.Default()
	cfg.Listen.Address = "127.0.0.1:0"
	cfg.Listen.TLS.CertFile = cert
	cfg.Listen.TLS.KeyFile = key
	cfg.Listen.TLS.ClientCAFile = ca
	health := NewHealthMonitor()
	server, err := NewServer(&cfg,
		&koujav1.UnimplementedVolumeServiceServer{},
		&koujav1.UnimplementedAdminServiceServer{},
		WithReadiness(health.Ready), WithHealthStatus(health.Snapshot),
	)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(server.Stop)
	health.Update(HealthSnapshot{Volumes: 2, Exports: 2, Targets: 0, DriftVolumes: 1, ObservedAt: time.Now()})
	health.SetStartupReady(true)

	recorder := httptest.NewRecorder()
	server.http.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get("Retry-After") != "5" {
		t.Fatalf("readyz = %d, retry-after %q: %s", recorder.Code, recorder.Header().Get("Retry-After"), recorder.Body.String())
	}
	var snapshot HealthSnapshot
	if err := json.Unmarshal(recorder.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("decode readyz: %v", err)
	}
	if snapshot.Ready || snapshot.Volumes != 2 || snapshot.Exports != 2 || snapshot.Targets != 0 || snapshot.DriftVolumes != 1 {
		t.Fatalf("snapshot = %#v", snapshot)
	}

	health.Update(HealthSnapshot{Volumes: 2, Exports: 2, Targets: 2, DriftVolumes: 1, ObservedAt: time.Now()})
	recorder = httptest.NewRecorder()
	server.http.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusOK || !json.Valid(recorder.Body.Bytes()) {
		t.Fatalf("readyz = %d: %s", recorder.Code, recorder.Body.String())
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("decode readyz: %v", err)
	}
	if !snapshot.Ready || !snapshot.Degraded || snapshot.DriftVolumes != 1 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}
