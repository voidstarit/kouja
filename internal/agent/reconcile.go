package agent

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/voidstarit/kouja/internal/credential"
	"github.com/voidstarit/kouja/internal/lvm"
	"github.com/voidstarit/kouja/internal/operations"
	"github.com/voidstarit/kouja/internal/state"
	"github.com/voidstarit/kouja/internal/target"
)

type Reconciler struct {
	store            *state.Store
	lvm              lvm.Backend
	exporters        map[string]target.Exporter
	credentials      credential.Manager
	health           *HealthMonitor
	operationAuditor OperationAuditor
	interval         time.Duration
	now              func() time.Time
}

type OperationAuditor interface {
	AuditStaleOperations(context.Context) (operations.StaleOperationAudit, error)
}

type ReconcilerOption func(*Reconciler)

// WithReconcilerCredentials enables automatic repair of recoverable target
// drift. Without a credential manager the reconciler only reports drift.
func WithReconcilerCredentials(credentials credential.Manager) ReconcilerOption {
	return func(reconciler *Reconciler) {
		reconciler.credentials = credentials
	}
}

// WithReconcilerHealth records volume, export, target, and drift counts after
// every reconciliation pass for /readyz and the drift gauges.
func WithReconcilerHealth(health *HealthMonitor) ReconcilerOption {
	return func(reconciler *Reconciler) {
		reconciler.health = health
	}
}

// WithReconcilerOperationAuditor enables the periodic stale-operation audit.
// The audit only marks expired, inactive operation rows needs_attention; it
// never retries operations or deletes volume/target state.
func WithReconcilerOperationAuditor(auditor OperationAuditor) ReconcilerOption {
	return func(reconciler *Reconciler) {
		reconciler.operationAuditor = auditor
	}
}

func NewReconciler(store *state.Store, lvmBackend lvm.Backend, exporters map[string]target.Exporter, interval time.Duration, options ...ReconcilerOption) *Reconciler {
	if interval <= 0 {
		interval = time.Minute
	}
	reconciler := &Reconciler{
		store: store, lvm: lvmBackend, exporters: exporters, interval: interval,
		now: func() time.Time { return time.Now().UTC() },
	}
	for _, option := range options {
		option(reconciler)
	}
	return reconciler
}

// Run starts the periodic reconciliation loop. The caller performs the
// startup reconciliation explicitly before the agent reports ready.
func (reconciler *Reconciler) Run(ctx context.Context) {
	ticker := time.NewTicker(reconciler.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconciler.auditOperationsAndLog(ctx)
			reconciler.reconcileAndLog(ctx)
			if repaired := reconciler.repairAndLog(ctx); repaired > 0 {
				// Refresh observations so the readiness snapshot and status
				// surfaces reflect the repaired targets immediately.
				reconciler.reconcileAndLog(ctx)
			}
		}
	}
}

func (reconciler *Reconciler) auditOperationsAndLog(ctx context.Context) {
	if reconciler.operationAuditor == nil {
		return
	}
	result, err := reconciler.operationAuditor.AuditStaleOperations(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("operation audit failed", "error", err)
		return
	}
	for _, operation := range result.Recovered {
		slog.Warn("stale operation marked needs_attention",
			"operation_id", operation.ID, "owner", operation.Owner,
			"volume_id", operation.VolumeID, "action", operation.Action)
	}
}

func (reconciler *Reconciler) reconcileAndLog(ctx context.Context) {
	if err := reconciler.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("reconcile failed", "error", err)
	}
}

func (reconciler *Reconciler) Reconcile(ctx context.Context) error {
	snapshot := HealthSnapshot{ObservedAt: reconciler.now()}
	defer func() {
		if reconciler.health != nil {
			snapshot.ObservedAt = reconciler.now()
			reconciler.health.Update(snapshot)
		}
	}()
	cursor := ""
	for {
		var volumes []state.Volume
		if err := reconciler.store.Transact(ctx, func(tx state.Tx) error {
			values, err := tx.ListVolumes("", state.Page{Limit: 100, Cursor: cursor})
			volumes = values
			return err
		}); err != nil {
			return err
		}
		if len(volumes) == 0 {
			return nil
		}
		for _, volume := range volumes {
			snapshot.Volumes++
			if err := reconciler.reconcileVolume(ctx, volume, &snapshot); err != nil {
				return err
			}
		}
		cursor = volumes[len(volumes)-1].VolumeID
		if len(volumes) < 100 {
			return nil
		}
	}
}

func (reconciler *Reconciler) reconcileVolume(ctx context.Context, volume state.Volume, snapshot *HealthSnapshot) error {
	now := reconciler.now()
	observed, observeErr := reconciler.lvm.Observe(ctx, volume.VGName, volume.LVName)
	present := observeErr == nil
	observation := state.Observation{
		Owner: volume.Owner, VolumeID: volume.VolumeID, LVPresent: present,
		ObservedAt: now, Source: "lvm",
	}
	if present {
		observation.ObservedSizeBytes = observed.SizeBytes
		observation.DevicePath = observed.DevicePath
	}
	if err := reconciler.store.Transact(ctx, func(tx state.Tx) error {
		return tx.PutObservation(observation)
	}); err != nil {
		return err
	}

	reasons := make([]string, 0)
	if !present && (volume.State == "available" || volume.State == "exported" || volume.State == "drift") {
		reasons = append(reasons, "lv_absent")
	}
	if present && volume.ActualSizeBytes != 0 && observed.SizeBytes != volume.ActualSizeBytes {
		reasons = append(reasons, "size_mismatch")
	}

	var export state.Export
	exportErr := reconciler.store.Transact(ctx, func(tx state.Tx) error {
		value, err := tx.GetExport(volume.Owner, volume.VolumeID)
		if err != nil {
			return err
		}
		export = value
		return nil
	})
	if exportErr != nil && !errors.Is(exportErr, state.ErrNotFound) {
		return exportErr
	}
	if exportErr == nil {
		if export.State == "exported" {
			snapshot.Exports++
		}
		exporter := reconciler.exporters[export.Protocol]
		if exporter != nil {
			exportObservation, observeErr := exporter.Observe(ctx, specForExport(volume, export))
			if observeErr != nil && !errors.Is(observeErr, target.ErrNotFound) {
				return observeErr
			}
			record := state.ExportObservation{
				Owner: volume.Owner, VolumeID: volume.VolumeID,
				TargetPresent:     exportObservation.TargetPresent,
				NamespacePresent:  exportObservation.NamespacePresent,
				ACLPresent:        exportObservation.ACLPresent,
				ActiveSessions:    exportObservation.ActiveSessions,
				SessionState:      string(exportObservation.SessionState),
				ObservedInitiator: exportObservation.ObservedInitiator,
				ObservedAt:        now, Source: "target",
			}
			if record.SessionState == "" {
				record.SessionState = string(target.SessionUnknown)
			}
			if err := reconciler.store.Transact(ctx, func(tx state.Tx) error {
				return tx.PutExportObservation(record)
			}); err != nil {
				return err
			}
			if export.State == "exported" {
				if record.TargetPresent {
					snapshot.Targets++
				}
				if !record.TargetPresent {
					reasons = append(reasons, "target_absent")
				}
				if export.Protocol == "nvme-tcp" && !record.NamespacePresent {
					reasons = append(reasons, "namespace_absent")
				}
				if !record.ACLPresent {
					reasons = append(reasons, "acl_absent")
				}
				if record.ObservedInitiator != "" && record.ObservedInitiator != export.Initiator {
					reasons = append(reasons, "initiator_mismatch")
				}
			}
		}
	}

	if len(reasons) != 0 && volume.State != "deleting" {
		for _, reason := range reasons {
			if !containsString(volume.DriftReasons, reason) {
				volume.DriftReasons = append(volume.DriftReasons, reason)
			}
		}
		volume.State = "drift"
		volume.UpdatedAt = now
		if err := reconciler.store.Transact(ctx, func(tx state.Tx) error {
			return tx.PutVolume(volume)
		}); err != nil {
			return err
		}
	}
	if volume.State == "drift" {
		snapshot.DriftVolumes++
	}
	return nil
}

func (reconciler *Reconciler) repairAndLog(ctx context.Context) int {
	if reconciler.credentials == nil {
		return 0
	}
	repaired, err := reconciler.RepairDrift(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("drift repair failed", "error", err)
	}
	return repaired
}

// RepairDrift recreates exported targets whose only recorded mismatches are a
// missing target or ACL. Those conditions are recoverable from SQLite with no
// administrator judgement. Every other drift reason remains admin-only.
func (reconciler *Reconciler) RepairDrift(ctx context.Context) (int, error) {
	if reconciler.credentials == nil {
		return 0, nil
	}
	volumes, err := listStartupVolumes(ctx, reconciler.store)
	if err != nil {
		return 0, err
	}
	options := RestoreOptions{
		Store: reconciler.store, LVM: reconciler.lvm,
		Credentials: reconciler.credentials, Exporters: reconciler.exporters,
		Now: reconciler.now,
	}
	repaired := 0
	for _, volume := range volumes {
		if volume.State != "drift" || !state.RecoverableTargetDrift(volume.DriftReasons) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return repaired, err
		}
		active, err := reconciler.hasActiveOperation(ctx, volume.Owner, volume.VolumeID)
		if err != nil {
			return repaired, err
		}
		if active {
			continue
		}
		changed, err := options.restoreVolume(ctx, volume, true)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			slog.Error("automatic target repair failed",
				"volume_id", volume.VolumeID, "owner", volume.Owner, "error", err)
			continue
		}
		if changed {
			repaired++
		}
	}
	return repaired, nil
}

func (reconciler *Reconciler) hasActiveOperation(ctx context.Context, owner, volumeID string) (bool, error) {
	var active bool
	err := reconciler.store.Transact(ctx, func(tx state.Tx) error {
		operations, err := tx.ListOperations(owner, volumeID)
		if err != nil {
			return err
		}
		for _, operation := range operations {
			if operation.State == "running" || operation.State == "needs_attention" {
				active = true
				return nil
			}
		}
		return nil
	})
	return active, err
}

func specForExport(volume state.Volume, export state.Export) target.ExportSpec {
	return target.ExportSpec{
		Owner: volume.Owner, VolumeID: volume.VolumeID, ResourceUUID: volume.ResourceUUID,
		VGName: volume.VGName, LVName: volume.LVName, Protocol: export.Protocol,
		Initiator: export.Initiator, TargetName: export.TargetName,
		LUN: export.LUN, NSID: export.NSID, Portal: export.Portal,
	}
}
