package state

import (
	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

// VolumeStatus is the joined read model used by the local admin UI. Related
// rows are nil when the corresponding observation or export does not exist.
type VolumeStatus struct {
	Volume
	Export            *Export
	Observation       *Observation
	ExportObservation *ExportObservation
}

var volumeStates = []string{
	"creating", "available", "exporting", "exported", "unexporting",
	"resizing", "deleting", "failed", "drift",
}

type volumeStatusKey struct {
	owner    string
	volumeID string
}

func (tx *sqlTx) ListVolumeStatuses(limit int) ([]VolumeStatus, error) {
	if limit <= 0 {
		limit = 256
	}
	if limit > 256 {
		limit = 256
	}
	return tx.listVolumeStatuses(limit)
}

// ListVolumeStatusesAll returns every live volume status. It is used by the
// per-volume OpenTelemetry metric callback; the admin UI keeps the bounded
// ListVolumeStatuses view.
func (tx *sqlTx) ListVolumeStatusesAll() ([]VolumeStatus, error) {
	return tx.listVolumeStatuses(0)
}

func (tx *sqlTx) listVolumeStatuses(limit int) ([]VolumeStatus, error) {
	stmt := jet.SELECT(table.Volumes.AllColumns).
		FROM(table.Volumes).
		WHERE(table.Volumes.State.NOT_EQ(jet.String("deleted"))).
		ORDER_BY(
			table.Volumes.UpdatedAt.DESC(),
			table.Volumes.Owner.ASC(),
			table.Volumes.VolumeID.ASC(),
		)
	if limit > 0 {
		stmt = stmt.LIMIT(int64(limit))
	}
	var volumeRecords []model.Volumes
	if err := stmt.QueryContext(tx.ctx, tx.tx, &volumeRecords); err != nil {
		return nil, mapError(err)
	}

	exports, err := tx.exportMap()
	if err != nil {
		return nil, err
	}
	observations, err := tx.observationMap()
	if err != nil {
		return nil, err
	}
	exportObservations, err := tx.exportObservationMap()
	if err != nil {
		return nil, err
	}

	statuses := make([]VolumeStatus, 0, len(volumeRecords))
	for _, record := range volumeRecords {
		volume, err := volumeFromModel(record)
		if err != nil {
			return nil, err
		}
		status := VolumeStatus{Volume: volume}
		key := volumeStatusKey{owner: volume.Owner, volumeID: volume.VolumeID}
		if record, ok := exports[key]; ok {
			export, err := exportFromModel(record)
			if err != nil {
				return nil, err
			}
			status.Export = &export
		}
		if record, ok := observations[key]; ok {
			observation, err := observationFromModel(record)
			if err != nil {
				return nil, err
			}
			status.Observation = &observation
		}
		if record, ok := exportObservations[key]; ok {
			observation, err := exportObservationFromModel(record)
			if err != nil {
				return nil, err
			}
			status.ExportObservation = &observation
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func (tx *sqlTx) exportMap() (map[volumeStatusKey]model.Exports, error) {
	var records []model.Exports
	if err := jet.SELECT(table.Exports.AllColumns).
		FROM(table.Exports).
		QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	result := make(map[volumeStatusKey]model.Exports, len(records))
	for _, record := range records {
		result[volumeStatusKey{owner: record.Owner, volumeID: record.VolumeID}] = record
	}
	return result, nil
}

func (tx *sqlTx) observationMap() (map[volumeStatusKey]model.VolumeObservations, error) {
	var records []model.VolumeObservations
	if err := jet.SELECT(table.VolumeObservations.AllColumns).
		FROM(table.VolumeObservations).
		QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	result := make(map[volumeStatusKey]model.VolumeObservations, len(records))
	for _, record := range records {
		result[volumeStatusKey{owner: record.Owner, volumeID: record.VolumeID}] = record
	}
	return result, nil
}

func (tx *sqlTx) exportObservationMap() (map[volumeStatusKey]model.ExportObservations, error) {
	var records []model.ExportObservations
	if err := jet.SELECT(table.ExportObservations.AllColumns).
		FROM(table.ExportObservations).
		QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	result := make(map[volumeStatusKey]model.ExportObservations, len(records))
	for _, record := range records {
		result[volumeStatusKey{owner: record.Owner, volumeID: record.VolumeID}] = record
	}
	return result, nil
}

func (tx *sqlTx) VolumeStateCounts() (map[string]int, error) {
	counts := make(map[string]int, len(volumeStates))
	for _, state := range volumeStates {
		counts[state] = 0
	}
	var rows []struct {
		State string
		Count int64
	}
	err := jet.SELECT(
		table.Volumes.State.AS("state"),
		jet.COUNT(table.Volumes.State).AS("count"),
	).
		FROM(table.Volumes).
		WHERE(table.Volumes.State.NOT_EQ(jet.String("deleted"))).
		GROUP_BY(table.Volumes.State).
		QueryContext(tx.ctx, tx.tx, &rows)
	if err != nil {
		return nil, mapError(err)
	}
	for _, row := range rows {
		counts[row.State] = int(row.Count)
	}
	return counts, nil
}

func (tx *sqlTx) ListRecentOperations(limit int) ([]Operation, error) {
	if limit <= 0 {
		limit = 64
	}
	if limit > 64 {
		limit = 64
	}
	stmt := jet.SELECT(table.Operations.AllColumns).
		FROM(table.Operations).
		WHERE(
			table.Operations.State.IN(
				jet.String("running"),
				jet.String("failed"),
				jet.String("needs_attention"),
			),
		).
		ORDER_BY(table.Operations.UpdatedAt.DESC(), table.Operations.ID.DESC()).
		LIMIT(int64(limit))
	return tx.queryOperations(stmt)
}

func (tx *sqlTx) OperationCount() (int, error) {
	var result struct {
		Count int64
	}
	err := jet.SELECT(jet.COUNT(table.Operations.ID).AS("count")).
		FROM(table.Operations).
		WHERE(
			table.Operations.State.IN(
				jet.String("running"),
				jet.String("failed"),
				jet.String("needs_attention"),
			),
		).
		QueryContext(tx.ctx, tx.tx, &result)
	if err != nil {
		return 0, mapError(err)
	}
	return int(result.Count), nil
}
