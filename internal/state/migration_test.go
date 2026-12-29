package state

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func TestMigration3PreservesVersion2DataAndForeignKeys(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := jet.RawStatement(`
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		)`).ExecContext(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2} {
		for _, statement := range migrations[version] {
			if _, err := jet.RawStatement(statement).ExecContext(ctx, db); err != nil {
				t.Fatalf("apply v%d migration: %v", version, err)
			}
		}
		if _, err := table.SchemaMigrations.INSERT(table.SchemaMigrations.Version, table.SchemaMigrations.AppliedAt).
			VALUES(jet.Int64(int64(version)), jet.String(timeText(testTime))).
			ExecContext(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	now := timeText(testTime)
	vg := model.Vgs{Name: stringPtr("vg1"), UUID: "uuid-vg1", State: "active", RegisteredAt: now, UpdatedAt: now}
	if _, err := table.Vgs.INSERT(table.Vgs.AllColumns).MODEL(&vg).ExecContext(ctx, db); err != nil {
		t.Fatal(err)
	}
	const size = int64(5_000_000_000)
	actual := size
	volume := model.Volumes{
		Owner: "owner", VolumeID: "vol1", ResourceUUID: "resource-vol1",
		LvName: "lv-vol1", VgName: "vg1", RequestedSizeBytes: size, ActualSizeBytes: &actual,
		State: "available", CreatedAt: now, UpdatedAt: now,
	}
	if _, err := table.Volumes.INSERT(table.Volumes.AllColumns).MODEL(&volume).ExecContext(ctx, db); err != nil {
		t.Fatal(err)
	}
	export := model.Exports{
		Owner: "owner", VolumeID: "vol1", Protocol: "iscsi", Initiator: "iqn",
		TargetName: "target", Lun: int32Ptr(1), Nsid: int32Ptr(2), Portal: "127.0.0.1:3260",
		State: "exported", CreatedAt: now, UpdatedAt: now,
	}
	if _, err := table.Exports.INSERT(table.Exports.AllColumns).MODEL(&export).ExecContext(ctx, db); err != nil {
		t.Fatal(err)
	}
	observation := model.VolumeObservations{
		Owner: "owner", VolumeID: "vol1", LvPresent: 1, ObservedSizeBytes: &actual,
		DevicePath: stringPtr("/dev/vg1/lv-vol1"), ObservedAt: now, Source: "lvm",
	}
	if _, err := table.VolumeObservations.INSERT(table.VolumeObservations.AllColumns).MODEL(&observation).ExecContext(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade v2 database: %v", err)
	}
	defer func() { _ = store.Close() }()
	var versionRow struct {
		Current int32
	}
	if err := jet.SELECT(jet.MAX(table.SchemaMigrations.Version).AS("current")).
		FROM(table.SchemaMigrations).
		QueryContext(ctx, store.db, &versionRow); err != nil {
		t.Fatal(err)
	}
	if versionRow.Current != 3 {
		t.Fatalf("schema version = %d, want 3", versionRow.Current)
	}
	if err := store.Transact(ctx, func(tx Tx) error {
		got, err := tx.GetVolume("owner", "vol1")
		if err != nil {
			return err
		}
		if got.RequestedSizeBytes != size || got.ActualSizeBytes != size {
			t.Fatalf("volume sizes = %d/%d, want %d", got.RequestedSizeBytes, got.ActualSizeBytes, size)
		}
		gotExport, err := tx.GetExport("owner", "vol1")
		if err != nil {
			return err
		}
		if gotExport.LUN != 1 || gotExport.NSID != 2 {
			t.Fatalf("export = %#v", gotExport)
		}
		gotObservation, err := tx.GetObservation("owner", "vol1")
		if err != nil {
			return err
		}
		if gotObservation.ObservedSizeBytes != size {
			t.Fatalf("observed size = %d, want %d", gotObservation.ObservedSizeBytes, size)
		}
		if err := tx.DeleteVolume("owner", "vol1"); err != nil {
			return err
		}
		if _, err := tx.GetExport("owner", "vol1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("export after cascade delete = %v, want ErrNotFound", err)
		}
		if _, err := tx.GetObservation("owner", "vol1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("observation after cascade delete = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func int32Ptr(value int32) *int32 {
	return &value
}
