package state

import (
	"fmt"

	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func (tx *sqlTx) GetVolume(owner, volumeID string) (Volume, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Volume{}, err
	}
	var record model.Volumes
	err := jet.SELECT(table.Volumes.AllColumns).
		FROM(table.Volumes).
		WHERE(
			table.Volumes.Owner.EQ(jet.String(owner)).
				AND(table.Volumes.VolumeID.EQ(jet.String(volumeID))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Volume{}, mapError(err)
	}
	return volumeFromModel(record)
}

func (tx *sqlTx) GetVolumeByResourceUUID(resourceUUID string) (Volume, error) {
	if resourceUUID == "" {
		return Volume{}, fmt.Errorf("%w: resource_uuid is required", ErrInvalid)
	}
	var record model.Volumes
	err := jet.SELECT(table.Volumes.AllColumns).
		FROM(table.Volumes).
		WHERE(table.Volumes.ResourceUUID.EQ(jet.String(resourceUUID))).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Volume{}, mapError(err)
	}
	return volumeFromModel(record)
}

func (tx *sqlTx) ListVolumes(owner string, page Page) ([]Volume, error) {
	limit, cursor := normalizePage(page)
	stmt := jet.SELECT(table.Volumes.AllColumns).FROM(table.Volumes)
	switch {
	case owner != "" && cursor != "":
		stmt = stmt.WHERE(
			table.Volumes.Owner.EQ(jet.String(owner)).
				AND(table.Volumes.VolumeID.GT(jet.String(cursor))),
		)
	case owner != "":
		stmt = stmt.WHERE(table.Volumes.Owner.EQ(jet.String(owner)))
	case cursor != "":
		stmt = stmt.WHERE(table.Volumes.VolumeID.GT(jet.String(cursor)))
	}
	stmt = stmt.ORDER_BY(table.Volumes.VolumeID.ASC()).LIMIT(int64(limit))
	var records []model.Volumes
	if err := stmt.QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	volumes := make([]Volume, 0, len(records))
	for _, record := range records {
		volume, err := volumeFromModel(record)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, volume)
	}
	return volumes, nil
}

func (tx *sqlTx) PutVolume(volume Volume) error {
	if err := validateVolume(volume); err != nil {
		return err
	}
	record, err := volumeToModel(volume)
	if err != nil {
		return err
	}
	stmt := table.Volumes.INSERT(table.Volumes.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Volumes.Owner, table.Volumes.VolumeID).
		DO_UPDATE(jet.SET(
			table.Volumes.ResourceUUID.SET(table.Volumes.EXCLUDED.ResourceUUID),
			table.Volumes.LvName.SET(table.Volumes.EXCLUDED.LvName),
			table.Volumes.VgName.SET(table.Volumes.EXCLUDED.VgName),
			table.Volumes.RequestedSizeBytes.SET(table.Volumes.EXCLUDED.RequestedSizeBytes),
			table.Volumes.ActualSizeBytes.SET(table.Volumes.EXCLUDED.ActualSizeBytes),
			table.Volumes.State.SET(table.Volumes.EXCLUDED.State),
			table.Volumes.DriftReasons.SET(table.Volumes.EXCLUDED.DriftReasons),
			table.Volumes.LastOperationID.SET(table.Volumes.EXCLUDED.LastOperationID),
			table.Volumes.ErrorCode.SET(table.Volumes.EXCLUDED.ErrorCode),
			table.Volumes.LegacyIdentity.SET(table.Volumes.EXCLUDED.LegacyIdentity),
			table.Volumes.UpdatedAt.SET(table.Volumes.EXCLUDED.UpdatedAt),
		))
	_, err = stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) DeleteVolume(owner, volumeID string) error {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return err
	}
	result, err := table.Volumes.DELETE().
		WHERE(
			table.Volumes.Owner.EQ(jet.String(owner)).
				AND(table.Volumes.VolumeID.EQ(jet.String(volumeID))),
		).
		ExecContext(tx.ctx, tx.tx)
	if err != nil {
		return mapError(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (tx *sqlTx) PutTombstone(tombstone Tombstone) error {
	if err := validateTombstone(tombstone); err != nil {
		return err
	}
	record := tombstoneToModel(tombstone)
	stmt := table.VolumeTombstones.INSERT(table.VolumeTombstones.AllColumns).
		MODEL(&record).
		ON_CONFLICT(
			table.VolumeTombstones.Owner,
			table.VolumeTombstones.VolumeID,
			table.VolumeTombstones.ResourceUUID,
		).
		DO_UPDATE(jet.SET(
			table.VolumeTombstones.LvName.SET(table.VolumeTombstones.EXCLUDED.LvName),
			table.VolumeTombstones.VgName.SET(table.VolumeTombstones.EXCLUDED.VgName),
			table.VolumeTombstones.SizeBytes.SET(table.VolumeTombstones.EXCLUDED.SizeBytes),
			table.VolumeTombstones.DeletedAt.SET(table.VolumeTombstones.EXCLUDED.DeletedAt),
			table.VolumeTombstones.LastOperationID.SET(table.VolumeTombstones.EXCLUDED.LastOperationID),
			table.VolumeTombstones.Reason.SET(table.VolumeTombstones.EXCLUDED.Reason),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) GetTombstone(owner, volumeID string) (Tombstone, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Tombstone{}, err
	}
	var record model.VolumeTombstones
	err := jet.SELECT(table.VolumeTombstones.AllColumns).
		FROM(table.VolumeTombstones).
		WHERE(
			table.VolumeTombstones.Owner.EQ(jet.String(owner)).
				AND(table.VolumeTombstones.VolumeID.EQ(jet.String(volumeID))),
		).
		ORDER_BY(table.VolumeTombstones.DeletedAt.DESC()).
		LIMIT(1).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Tombstone{}, mapError(err)
	}
	return tombstoneFromModel(record)
}

func (tx *sqlTx) ListTombstones(owner string) ([]Tombstone, error) {
	stmt := jet.SELECT(table.VolumeTombstones.AllColumns).FROM(table.VolumeTombstones)
	if owner != "" {
		stmt = stmt.WHERE(table.VolumeTombstones.Owner.EQ(jet.String(owner)))
	}
	stmt = stmt.ORDER_BY(table.VolumeTombstones.DeletedAt.DESC())
	var records []model.VolumeTombstones
	if err := stmt.QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	tombstones := make([]Tombstone, 0, len(records))
	for _, record := range records {
		tombstone, err := tombstoneFromModel(record)
		if err != nil {
			return nil, err
		}
		tombstones = append(tombstones, tombstone)
	}
	return tombstones, nil
}

func (tx *sqlTx) GetObservation(owner, volumeID string) (Observation, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Observation{}, err
	}
	var record model.VolumeObservations
	err := jet.SELECT(table.VolumeObservations.AllColumns).
		FROM(table.VolumeObservations).
		WHERE(
			table.VolumeObservations.Owner.EQ(jet.String(owner)).
				AND(table.VolumeObservations.VolumeID.EQ(jet.String(volumeID))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Observation{}, mapError(err)
	}
	return observationFromModel(record)
}

func (tx *sqlTx) PutObservation(observation Observation) error {
	if err := validateOwnerVolume(observation.Owner, observation.VolumeID); err != nil {
		return err
	}
	if observation.Source == "" {
		return fmt.Errorf("%w: source is required", ErrInvalid)
	}
	record := observationToModel(observation)
	stmt := table.VolumeObservations.INSERT(table.VolumeObservations.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.VolumeObservations.Owner, table.VolumeObservations.VolumeID).
		DO_UPDATE(jet.SET(
			table.VolumeObservations.LvPresent.SET(table.VolumeObservations.EXCLUDED.LvPresent),
			table.VolumeObservations.ObservedSizeBytes.SET(table.VolumeObservations.EXCLUDED.ObservedSizeBytes),
			table.VolumeObservations.DevicePath.SET(table.VolumeObservations.EXCLUDED.DevicePath),
			table.VolumeObservations.ObservedAt.SET(table.VolumeObservations.EXCLUDED.ObservedAt),
			table.VolumeObservations.Source.SET(table.VolumeObservations.EXCLUDED.Source),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) GetExportObservation(owner, volumeID string) (ExportObservation, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return ExportObservation{}, err
	}
	var record model.ExportObservations
	err := jet.SELECT(table.ExportObservations.AllColumns).
		FROM(table.ExportObservations).
		WHERE(
			table.ExportObservations.Owner.EQ(jet.String(owner)).
				AND(table.ExportObservations.VolumeID.EQ(jet.String(volumeID))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return ExportObservation{}, mapError(err)
	}
	return exportObservationFromModel(record)
}

func (tx *sqlTx) PutExportObservation(observation ExportObservation) error {
	if err := validateOwnerVolume(observation.Owner, observation.VolumeID); err != nil {
		return err
	}
	if observation.SessionState == "" || observation.Source == "" {
		return fmt.Errorf("%w: session_state and source are required", ErrInvalid)
	}
	record := exportObservationToModel(observation)
	stmt := table.ExportObservations.INSERT(table.ExportObservations.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.ExportObservations.Owner, table.ExportObservations.VolumeID).
		DO_UPDATE(jet.SET(
			table.ExportObservations.TargetPresent.SET(table.ExportObservations.EXCLUDED.TargetPresent),
			table.ExportObservations.NamespacePresent.SET(table.ExportObservations.EXCLUDED.NamespacePresent),
			table.ExportObservations.ACLPresent.SET(table.ExportObservations.EXCLUDED.ACLPresent),
			table.ExportObservations.ActiveSessions.SET(table.ExportObservations.EXCLUDED.ActiveSessions),
			table.ExportObservations.SessionState.SET(table.ExportObservations.EXCLUDED.SessionState),
			table.ExportObservations.ObservedInitiator.SET(table.ExportObservations.EXCLUDED.ObservedInitiator),
			table.ExportObservations.ObservedAt.SET(table.ExportObservations.EXCLUDED.ObservedAt),
			table.ExportObservations.Source.SET(table.ExportObservations.EXCLUDED.Source),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func normalizePage(page Page) (int, string) {
	limit := page.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	return limit, page.Cursor
}
