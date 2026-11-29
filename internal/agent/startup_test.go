package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/voidstarit/kouja/internal/lvm"
	"github.com/voidstarit/kouja/internal/state"
	"github.com/voidstarit/kouja/internal/target"
)

type startupBackend struct {
	*fakeLVM
	capacities map[string]lvm.Capacity
	errs       map[string]error
}

func (backend *startupBackend) Capacity(_ context.Context, vg string) (lvm.Capacity, error) {
	if err := backend.errs[vg]; err != nil {
		return lvm.Capacity{}, err
	}
	capacity, ok := backend.capacities[vg]
	if !ok {
		return lvm.Capacity{}, lvm.ErrNotFound
	}
	return capacity, nil
}

func (backend *startupBackend) Eligibility(_ context.Context, vg string) error {
	if err := backend.errs[vg]; err != nil {
		return err
	}
	_, ok := backend.capacities[vg]
	if !ok {
		return lvm.ErrNotFound
	}
	return nil
}

func bddTestInitializeVGsSeedsOnlyOnce(t testing.TB) {
	store := newAgentStore(t)
	backend := &startupBackend{
		fakeLVM: &fakeLVM{},
		capacities: map[string]lvm.Capacity{
			"vg1": {VGName: "vg1", VGUUID: "vg-uuid", VGState: "active", ObservedAt: time.Now()},
		},
		errs: map[string]error{},
	}
	if err := InitializeVGs(context.Background(), store, backend, []string{"vg1"}); err != nil {
		t.Fatalf("InitializeVGs: %v", err)
	}
	var vgs []state.VG
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		values, err := tx.ListVGs()
		vgs = values
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(vgs) != 1 || vgs[0].Name != "vg1" {
		t.Fatalf("VGs = %#v", vgs)
	}
	if err := InitializeVGs(context.Background(), store, backend, []string{"vg2"}); err != nil {
		t.Fatalf("second InitializeVGs: %v", err)
	}
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		values, err := tx.ListVGs()
		vgs = values
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(vgs) != 1 {
		t.Fatalf("configured VGs were seeded twice: %#v", vgs)
	}
}

func bddTestVerifyVGsMarksUnavailableAndVolumesDrift(t testing.TB) {
	store := newAgentStore(t)
	owner := "spiffe://kouja/caller/one"
	addAgentVolume(t, store, owner, "vol1", "resource-1", "available")
	backend := &startupBackend{
		fakeLVM:    &fakeLVM{},
		capacities: map[string]lvm.Capacity{},
		errs:       map[string]error{"vg1": lvm.ErrNotFound},
	}
	if err := VerifyVGs(context.Background(), store, backend); err != nil {
		t.Fatalf("VerifyVGs: %v", err)
	}
	var vg state.VG
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		value, err := tx.GetVG("vg1")
		vg = value
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if vg.State != "unavailable" {
		t.Fatalf("VG state = %q, want unavailable", vg.State)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "drift" || !containsString(volume.DriftReasons, "vg_unavailable") {
		t.Fatalf("volume = %#v", volume)
	}
	backend.errs = map[string]error{}
	backend.capacities["vg1"] = lvm.Capacity{VGName: "vg1", VGUUID: "vg-uuid", VGState: "active"}
	if err := VerifyVGs(context.Background(), store, backend); err != nil {
		t.Fatalf("recovery VerifyVGs: %v", err)
	}
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		value, err := tx.GetVG("vg1")
		vg = value
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if vg.State != "active" {
		t.Fatalf("recovered VG state = %q, want active", vg.State)
	}
	volume, err = fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "drift" {
		t.Fatalf("volume auto-repaired: %#v", volume)
	}
}

func bddTestVerifyVGsRejectsUUIDMismatch(t testing.TB) {
	store := newAgentStore(t)
	owner := "spiffe://kouja/caller/one"
	addAgentVolume(t, store, owner, "vol1", "resource-1", "available")
	backend := &startupBackend{
		fakeLVM: &fakeLVM{},
		capacities: map[string]lvm.Capacity{
			"vg1": {VGName: "vg1", VGUUID: "different-uuid", VGState: "active"},
		},
		errs: map[string]error{},
	}
	if err := VerifyVGs(context.Background(), store, backend); err != nil {
		t.Fatalf("VerifyVGs: %v", err)
	}
	var vg state.VG
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		value, err := tx.GetVG("vg1")
		vg = value
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if vg.State != "unavailable" {
		t.Fatalf("VG state = %q, want unavailable", vg.State)
	}
}

func fetchStoredVolume(t testing.TB, store *state.Store, owner, volumeID string) (state.Volume, error) {
	t.Helper()
	var volume state.Volume
	err := store.Transact(context.Background(), func(tx state.Tx) error {
		value, err := tx.GetVolume(owner, volumeID)
		volume = value
		return err
	})
	return volume, err
}

type startupLVM struct {
	*fakeLVM
	observations map[string]lvm.LV
	activated    []string
	activateErr  error
}

func (backend *startupLVM) Activate(_ context.Context, vg, lv string) error {
	backend.activated = append(backend.activated, vg+"/"+lv)
	return backend.activateErr
}

func (backend *startupLVM) Observe(_ context.Context, vg, lv string) (lvm.LV, error) {
	value, ok := backend.observations[vg+"/"+lv]
	if !ok {
		return lvm.LV{}, lvm.ErrNotFound
	}
	return value, nil
}

type startupExporter struct {
	reconcileTarget
	restored   []target.ExportSpec
	restoreErr error
}

func (exporter *startupExporter) Restore(_ context.Context, spec target.ExportSpec, _ target.Credential) error {
	exporter.restored = append(exporter.restored, spec)
	return exporter.restoreErr
}

func addStartupCredential(t testing.TB, store *state.Store, owner, volumeID, protocol string) {
	t.Helper()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		return tx.PutCredential(state.Credential{
			ID: "cred-" + volumeID, Owner: owner, VolumeID: volumeID, Protocol: protocol,
			SecretCiphertext: []byte("cipher"), Nonce: []byte("nonce"),
			KeyID: "key", KeyFingerprint: "fingerprint", State: "active", CreatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func newRestoreStore(t testing.TB) (*state.Store, string) {
	t.Helper()
	store := newAgentStore(t)
	owner := "spiffe://kouja/caller/one"
	addAgentVolume(t, store, owner, "vol1", "resource-1", "exported")
	addDriftExport(t, store, owner)
	addStartupCredential(t, store, owner, "vol1", "iscsi")
	return store, owner
}

func bddTestRestoreExportsAfterBootChange(t testing.TB) {
	store, owner := newRestoreStore(t)
	backend := &startupLVM{
		fakeLVM: &fakeLVM{},
		observations: map[string]lvm.LV{
			"vg1/kouja-resource-1": {VG: "vg1", Name: "kouja-resource-1", SizeBytes: 1 << 30, DevicePath: "/dev/vg1/lv1"},
		},
	}
	exporter := &startupExporter{}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	if err := RestoreExports(context.Background(), RestoreOptions{
		Store: store, LVM: backend, Credentials: &fakeCredentialManager{},
		Exporters: map[string]target.Exporter{"iscsi": exporter}, BootChanged: true,
		Now: func() time.Time { return now },
	}); err != nil {
		t.Fatalf("RestoreExports: %v", err)
	}
	if len(exporter.restored) != 1 || exporter.restored[0].TargetName != "iqn.target" {
		t.Fatalf("restored = %#v", exporter.restored)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "exported" || len(volume.DriftReasons) != 0 || !volume.UpdatedAt.Equal(now) {
		t.Fatalf("volume = %#v", volume)
	}
}

func bddTestRestoreExportsSkipsUnchangedBoot(t testing.TB) {
	store, owner := newRestoreStore(t)
	backend := &startupLVM{
		fakeLVM: &fakeLVM{},
		observations: map[string]lvm.LV{
			"vg1/kouja-resource-1": {VG: "vg1", Name: "kouja-resource-1", SizeBytes: 1 << 30},
		},
	}
	exporter := &startupExporter{}
	if err := RestoreExports(context.Background(), RestoreOptions{
		Store: store, LVM: backend, Credentials: &fakeCredentialManager{},
		Exporters: map[string]target.Exporter{"iscsi": exporter}, BootChanged: false,
	}); err != nil {
		t.Fatalf("RestoreExports: %v", err)
	}
	if len(exporter.restored) != 0 {
		t.Fatalf("restored = %#v", exporter.restored)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "exported" {
		t.Fatalf("volume = %#v", volume)
	}
}

func bddTestRestoreExportsFailureMarksDrift(t testing.TB) {
	store, owner := newRestoreStore(t)
	backend := &startupLVM{
		fakeLVM: &fakeLVM{},
		observations: map[string]lvm.LV{
			"vg1/kouja-resource-1": {VG: "vg1", Name: "kouja-resource-1", SizeBytes: 1 << 30},
		},
	}
	exporter := &startupExporter{restoreErr: errors.New("target restore failed")}
	if err := RestoreExports(context.Background(), RestoreOptions{
		Store: store, LVM: backend, Credentials: &fakeCredentialManager{},
		Exporters: map[string]target.Exporter{"iscsi": exporter}, BootChanged: true,
	}); err != nil {
		t.Fatalf("RestoreExports: %v", err)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "drift" || !containsString(volume.DriftReasons, "target_absent") || volume.ErrorCode != "RESTORE_FAILED" {
		t.Fatalf("volume = %#v", volume)
	}
}

func bddTestRestoreExportsMarksAbsentLVDrift(t testing.TB) {
	store, owner := newRestoreStore(t)
	backend := &startupLVM{fakeLVM: &fakeLVM{}, observations: map[string]lvm.LV{}}
	exporter := &startupExporter{}
	if err := RestoreExports(context.Background(), RestoreOptions{
		Store: store, LVM: backend, Credentials: &fakeCredentialManager{},
		Exporters: map[string]target.Exporter{"iscsi": exporter}, BootChanged: true,
	}); err != nil {
		t.Fatalf("RestoreExports: %v", err)
	}
	if len(exporter.restored) != 0 {
		t.Fatalf("restored = %#v", exporter.restored)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "drift" || !containsString(volume.DriftReasons, "lv_absent") || volume.ErrorCode != "LV_ABSENT" {
		t.Fatalf("volume = %#v", volume)
	}
}

func bddTestActivateManagedLVs(t testing.TB) {
	store := newAgentStore(t)
	owner := "spiffe://kouja/caller/one"
	addAgentVolume(t, store, owner, "vol1", "resource-1", "exported")
	addAgentVolume(t, store, owner, "vol2", "resource-2", "available")
	addAgentVolume(t, store, owner, "vol3", "resource-3", "deleting")
	backend := &startupLVM{fakeLVM: &fakeLVM{}, observations: map[string]lvm.LV{
		"vg1/kouja-resource-1": {VG: "vg1", Name: "kouja-resource-1", SizeBytes: 1 << 30},
		"vg1/kouja-resource-2": {VG: "vg1", Name: "kouja-resource-2", SizeBytes: 1 << 30},
	}}
	if err := ActivateManagedLVs(context.Background(), store, backend); err != nil {
		t.Fatalf("ActivateManagedLVs: %v", err)
	}
	if len(backend.activated) != 2 ||
		!containsString(backend.activated, "vg1/kouja-resource-1") ||
		!containsString(backend.activated, "vg1/kouja-resource-2") {
		t.Fatalf("activated = %#v", backend.activated)
	}
}
