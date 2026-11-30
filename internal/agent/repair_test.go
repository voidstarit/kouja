package agent

import (
	"context"
	"testing"
	"time"

	"github.com/voidstarit/kouja/internal/lvm"
	"github.com/voidstarit/kouja/internal/state"
	"github.com/voidstarit/kouja/internal/target"
)

func newRepairFixture(t testing.TB, reasons ...string) (*state.Store, *startupLVM, *startupExporter, *Reconciler, string) {
	t.Helper()
	store := newAgentStore(t)
	owner := "spiffe://kouja/caller/one"
	addAgentVolume(t, store, owner, "vol1", "resource-1", "drift")
	addDriftExport(t, store, owner)
	addStartupCredential(t, store, owner, "vol1", "iscsi")
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	volume.State = "drift"
	volume.DriftReasons = reasons
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		return tx.PutVolume(volume)
	}); err != nil {
		t.Fatal(err)
	}
	backend := &startupLVM{
		fakeLVM: &fakeLVM{},
		observations: map[string]lvm.LV{
			"vg1/kouja-resource-1": {VG: "vg1", Name: "kouja-resource-1", SizeBytes: 1 << 30},
		},
	}
	exporter := &startupExporter{}
	reconciler := NewReconciler(store, backend, map[string]target.Exporter{"iscsi": exporter}, time.Minute,
		WithReconcilerCredentials(&fakeCredentialManager{}))
	return store, backend, exporter, reconciler, owner
}

func TestRepairDriftRecreatesMissingTargetAndACL(t *testing.T) {
	store, _, exporter, reconciler, owner := newRepairFixture(t, "target_absent", "acl_absent")
	repaired, err := reconciler.RepairDrift(context.Background())
	if err != nil {
		t.Fatalf("RepairDrift: %v", err)
	}
	if repaired != 1 || len(exporter.restored) != 1 {
		t.Fatalf("repaired = %d, restored = %#v", repaired, exporter.restored)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "exported" || len(volume.DriftReasons) != 0 {
		t.Fatalf("volume = %#v", volume)
	}
}

func TestRepairDriftLeavesAmbiguousDriftAlone(t *testing.T) {
	store, _, exporter, reconciler, owner := newRepairFixture(t, "target_absent", "size_mismatch")
	repaired, err := reconciler.RepairDrift(context.Background())
	if err != nil {
		t.Fatalf("RepairDrift: %v", err)
	}
	if repaired != 0 || len(exporter.restored) != 0 {
		t.Fatalf("repaired = %d, restored = %#v", repaired, exporter.restored)
	}
	volume, err := fetchStoredVolume(t, store, owner, "vol1")
	if err != nil {
		t.Fatal(err)
	}
	if volume.State != "drift" || !containsString(volume.DriftReasons, "size_mismatch") {
		t.Fatalf("volume = %#v", volume)
	}
}

func TestRepairDriftSkipsActiveOperation(t *testing.T) {
	store, _, exporter, reconciler, owner := newRepairFixture(t, "target_absent", "acl_absent")
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	if err := store.Transact(context.Background(), func(tx state.Tx) error {
		return tx.PutOperation(state.Operation{
			ID: "op-1", Owner: owner, VolumeID: "vol1", ResourceUUID: "resource-1",
			Action: "delete", RequestHash: "hash", IntentJSON: "{}", State: "running",
			CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	repaired, err := reconciler.RepairDrift(context.Background())
	if err != nil {
		t.Fatalf("RepairDrift: %v", err)
	}
	if repaired != 0 || len(exporter.restored) != 0 {
		t.Fatalf("repaired = %d, restored = %#v", repaired, exporter.restored)
	}
}
