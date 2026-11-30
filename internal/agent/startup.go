package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/voidstarit/kouja/internal/credential"
	"github.com/voidstarit/kouja/internal/lvm"
	"github.com/voidstarit/kouja/internal/state"
	"github.com/voidstarit/kouja/internal/target"
)

const vgsSeededSetting = "vgs_seeded"

// InitializeVGs seeds configured VGs only on the first start and then verifies
// every registered VG against the host. A missing or changed VG marks its
// volumes as drift; it is never repaired automatically.
func InitializeVGs(ctx context.Context, store *state.Store, backend lvm.Backend, configured []string) error {
	if store == nil || backend == nil {
		return errors.New("agent: state store and LVM backend are required")
	}
	if err := seedConfiguredVGs(ctx, store, backend, configured); err != nil {
		return err
	}
	return VerifyVGs(ctx, store, backend)
}

func seedConfiguredVGs(ctx context.Context, store *state.Store, backend lvm.Backend, configured []string) error {
	seeded := false
	if err := store.Transact(ctx, func(tx state.Tx) error {
		_, err := tx.GetSetting(vgsSeededSetting)
		if err == nil {
			seeded = true
			return nil
		}
		if errors.Is(err, state.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	if seeded {
		return nil
	}
	now := time.Now().UTC()
	for _, name := range configured {
		capacity, err := backend.Capacity(ctx, name)
		if err != nil {
			slog.Warn("configured VG is unavailable during first-start seed", "vg", name, "error", err)
			continue
		}
		if err := backend.Eligibility(ctx, name); err != nil {
			slog.Warn("configured VG is not eligible during first-start seed", "vg", name, "error", err)
			continue
		}
		if err := store.Transact(ctx, func(tx state.Tx) error {
			return tx.PutVG(state.VG{
				Name: name, UUID: capacity.VGUUID, State: "active",
				RegisteredAt: now, UpdatedAt: now,
			})
		}); err != nil {
			return err
		}
	}
	return store.Transact(ctx, func(tx state.Tx) error {
		return tx.PutSetting(vgsSeededSetting, "true")
	})
}

func VerifyVGs(ctx context.Context, store *state.Store, backend lvm.Backend) error {
	var vgs []state.VG
	if err := store.Transact(ctx, func(tx state.Tx) error {
		values, err := tx.ListVGs()
		vgs = values
		return err
	}); err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, vg := range vgs {
		capacity, err := backend.Capacity(ctx, vg.Name)
		stateValue := "active"
		if err != nil || capacity.VGUUID != vg.UUID || capacity.VGState != "active" {
			stateValue = "unavailable"
		}
		if vg.State != stateValue {
			vg.State = stateValue
			vg.UpdatedAt = now
			if err := store.Transact(ctx, func(tx state.Tx) error {
				return tx.PutVG(vg)
			}); err != nil {
				return err
			}
		}
		if stateValue == "unavailable" {
			if err := markVGDependentVolumesDrift(ctx, store, vg.Name, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func markVGDependentVolumesDrift(ctx context.Context, store *state.Store, vgName string, now time.Time) error {
	cursor := ""
	for {
		var volumes []state.Volume
		if err := store.Transact(ctx, func(tx state.Tx) error {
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
			if volume.VGName != vgName {
				continue
			}
			if !containsString(volume.DriftReasons, "vg_unavailable") {
				volume.DriftReasons = append(volume.DriftReasons, "vg_unavailable")
			}
			volume.State = "drift"
			volume.UpdatedAt = now
			if err := store.Transact(ctx, func(tx state.Tx) error {
				return tx.PutVolume(volume)
			}); err != nil {
				return err
			}
		}
		cursor = volumes[len(volumes)-1].VolumeID
		if len(volumes) < 100 {
			return nil
		}
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

const (
	defaultRestoreWorkers = 8
	defaultRestoreTimeout = 30 * time.Second
)

// ActivateManagedLVs brings every managed logical volume online before startup
// reconciliation runs. A failed volume is logged and left for the reconciler
// to mark as drift; it must not prevent the remaining volumes from serving.
func ActivateManagedLVs(ctx context.Context, store *state.Store, backend lvm.Backend) error {
	if store == nil || backend == nil {
		return errors.New("agent: state store and LVM backend are required")
	}
	volumes, err := listStartupVolumes(ctx, store)
	if err != nil {
		return err
	}
	for _, volume := range volumes {
		if volume.State == "deleting" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := backend.Activate(ctx, volume.VGName, volume.LVName); err != nil {
			if errors.Is(err, lvm.ErrNotFound) {
				continue
			}
			slog.Warn("startup LV activation failed",
				"volume_id", volume.VolumeID, "vg", volume.VGName, "lv", volume.LVName, "error", err)
		}
	}
	return nil
}

// RestoreOptions controls the restoration of exports recorded as exported in
// SQLite. Startup always reconciles the recorded intent against the host;
// a missing boot ID or a missing target is not a reason to leave a volume
// unserved when its LV and credential are still present.
type RestoreOptions struct {
	Store       *state.Store
	LVM         lvm.Backend
	Credentials credential.Manager
	Exporters   map[string]target.Exporter
	Workers     int
	Timeout     time.Duration
	Now         func() time.Time
}

// RestoreExports recreates every export that SQLite records as exported.
// Restores run with a bounded worker pool and a per-volume timeout. A failed
// volume is marked drift and does not stop the others.
func RestoreExports(ctx context.Context, options RestoreOptions) error {
	if options.Store == nil || options.LVM == nil || options.Credentials == nil {
		return errors.New("agent: store, LVM backend, and credential manager are required for export restore")
	}
	workers := options.Workers
	if workers <= 0 {
		workers = defaultRestoreWorkers
	}
	volumes, err := listStartupVolumes(ctx, options.Store)
	if err != nil {
		return err
	}
	jobs := make(chan state.Volume)
	var wait sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for volume := range jobs {
				if ctx.Err() != nil {
					continue
				}
				if _, err := options.restoreVolume(ctx, volume, false); err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						continue
					}
					slog.Error("startup export restore failed",
						"volume_id", volume.VolumeID, "owner", volume.Owner, "error", err)
				}
			}
		}()
	}
send:
	for _, volume := range volumes {
		if volume.State == "deleting" || volume.State == "failed" {
			continue
		}
		select {
		case jobs <- volume:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wait.Wait()
	return ctx.Err()
}

func (options RestoreOptions) restoreVolume(parent context.Context, volume state.Volume, recoverableOnly bool) (bool, error) {
	if volume.State != "exported" && volume.State != "drift" {
		return false, nil
	}
	if recoverableOnly && !state.RecoverableTargetDrift(volume.DriftReasons) {
		return false, nil
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = defaultRestoreTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	var export state.Export
	found := false
	if err := options.Store.Transact(ctx, func(tx state.Tx) error {
		value, err := tx.GetExport(volume.Owner, volume.VolumeID)
		if errors.Is(err, state.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if value.State != "exported" {
			return nil
		}
		export = value
		found = true
		return nil
	}); err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	observed, err := options.LVM.Observe(ctx, volume.VGName, volume.LVName)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return false, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return false, options.markDrift(parent, volume, export, "target_absent", "RESTORE_TIMEOUT")
		}
		return false, options.markDrift(parent, volume, export, "lv_absent", "LV_ABSENT")
	}
	if volume.ActualSizeBytes != 0 && observed.SizeBytes != volume.ActualSizeBytes {
		return false, options.markDrift(parent, volume, export, "size_mismatch", "SIZE_MISMATCH")
	}

	exporter := options.Exporters[export.Protocol]
	if exporter == nil {
		return false, options.markDrift(parent, volume, export, "target_absent", "EXPORTER_UNAVAILABLE")
	}

	var stored state.Credential
	if err := options.Store.Transact(ctx, func(tx state.Tx) error {
		value, err := tx.GetActiveCredential(volume.Owner, volume.VolumeID)
		stored = value
		return err
	}); err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return false, options.markDrift(parent, volume, export, "target_absent", "CREDENTIAL_MISSING")
		}
		return false, err
	}
	if stored.Protocol != export.Protocol {
		return false, options.markDrift(parent, volume, export, "target_absent", "CREDENTIAL_PROTOCOL_MISMATCH")
	}
	plain, err := options.Credentials.Reveal(ctx, storedCredential(stored))
	if err != nil {
		return false, options.markDrift(parent, volume, export, "target_absent", "CREDENTIAL_UNAVAILABLE")
	}

	spec := specForExport(volume, export)
	if err := exporter.Restore(ctx, spec, plain); err != nil {
		slog.Warn("startup target restore failed",
			"volume_id", volume.VolumeID, "protocol", export.Protocol, "error", err)
		options.cleanupFailedRestore(ctx, exporter, spec, volume)
		return false, options.markDrift(parent, volume, export, "target_absent", "RESTORE_FAILED")
	}
	if err := options.Credentials.Install(ctx, spec, storedCredential(stored)); err != nil {
		slog.Warn("startup credential install failed",
			"volume_id", volume.VolumeID, "protocol", export.Protocol, "error", err)
		options.cleanupFailedRestore(ctx, exporter, spec, volume)
		return false, options.markDrift(parent, volume, export, "target_absent", "CREDENTIAL_INSTALL_FAILED")
	}
	if err := options.markRestored(parent, volume, export); err != nil {
		return false, err
	}
	return true, nil
}

func (options RestoreOptions) cleanupFailedRestore(ctx context.Context, exporter target.Exporter, spec target.ExportSpec, volume state.Volume) {
	if err := exporter.Unexport(ctx, spec, true); err != nil {
		slog.Warn("startup restore cleanup failed",
			"volume_id", volume.VolumeID, "protocol", spec.Protocol, "error", err)
	}
}

func (options RestoreOptions) markRestored(ctx context.Context, volume state.Volume, export state.Export) error {
	now := options.now()
	previous := volume.State
	volume.State = "exported"
	volume.ErrorCode = ""
	volume.DriftReasons = removeStrings(volume.DriftReasons,
		"target_absent", "namespace_absent", "acl_absent", "initiator_mismatch", "vg_unavailable")
	if len(volume.DriftReasons) > 0 {
		volume.State = "drift"
	}
	volume.UpdatedAt = now
	export.State = "exported"
	export.UpdatedAt = now
	if err := options.Store.Transact(ctx, func(tx state.Tx) error {
		if err := tx.PutVolume(volume); err != nil {
			return err
		}
		if err := tx.PutExport(export); err != nil {
			return err
		}
		return tx.PutAudit(state.Audit{
			Timestamp: now, Caller: "kouja-agent", OperationID: uuid.NewString(),
			RequestID: "startup-restore", VolumeID: volume.VolumeID,
			Action: "restore_export", Protocol: export.Protocol, Initiator: export.Initiator,
			PreState: previous, PostState: volume.State, Result: "succeeded",
		})
	}); err != nil {
		return err
	}
	slog.Info("startup export restored", "volume_id", volume.VolumeID, "protocol", export.Protocol)
	return nil
}

func (options RestoreOptions) markDrift(ctx context.Context, volume state.Volume, export state.Export, reason, code string) error {
	now := options.now()
	previous := volume.State
	if !containsString(volume.DriftReasons, reason) {
		volume.DriftReasons = append(volume.DriftReasons, reason)
	}
	volume.State = "drift"
	volume.ErrorCode = code
	volume.UpdatedAt = now
	export.UpdatedAt = now
	if err := options.Store.Transact(ctx, func(tx state.Tx) error {
		if err := tx.PutVolume(volume); err != nil {
			return err
		}
		if err := tx.PutExport(export); err != nil {
			return err
		}
		return tx.PutAudit(state.Audit{
			Timestamp: now, Caller: "kouja-agent", OperationID: uuid.NewString(),
			RequestID: "startup-restore", VolumeID: volume.VolumeID,
			Action: "restore_export", Protocol: export.Protocol, Initiator: export.Initiator,
			PreState: previous, PostState: "drift", Result: "failed", ErrorCode: code,
		})
	}); err != nil {
		return err
	}
	slog.Warn("startup export left in drift",
		"volume_id", volume.VolumeID, "protocol", export.Protocol, "reason", reason, "code", code)
	return nil
}

func storedCredential(stored state.Credential) credential.Credential {
	return credential.Credential{
		ID: stored.ID, Owner: stored.Owner, VolumeID: stored.VolumeID,
		Protocol: credential.Protocol(stored.Protocol), SecretCiphertext: stored.SecretCiphertext,
		Nonce: stored.Nonce, KeyID: stored.KeyID, KeyFingerprint: stored.KeyFingerprint,
		State: stored.State, CreatedAt: stored.CreatedAt, RotatedAt: stored.RotatedAt,
	}
}

func (options RestoreOptions) now() time.Time {
	if options.Now != nil {
		return options.Now().UTC()
	}
	return time.Now().UTC()
}

func listStartupVolumes(ctx context.Context, store *state.Store) ([]state.Volume, error) {
	cursor := ""
	var volumes []state.Volume
	for {
		var page []state.Volume
		if err := store.Transact(ctx, func(tx state.Tx) error {
			values, err := tx.ListVolumes("", state.Page{Limit: 100, Cursor: cursor})
			page = values
			return err
		}); err != nil {
			return nil, err
		}
		volumes = append(volumes, page...)
		if len(page) < 100 {
			return volumes, nil
		}
		cursor = page[len(page)-1].VolumeID
	}
}

func removeStrings(values []string, unwanted ...string) []string {
	removed := make(map[string]struct{}, len(unwanted))
	for _, value := range unwanted {
		removed[value] = struct{}{}
	}
	result := values[:0]
	for _, value := range values {
		if _, ok := removed[value]; !ok {
			result = append(result, value)
		}
	}
	return result
}
