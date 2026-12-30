package state

import (
	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func (tx *sqlTx) GetExport(owner, volumeID string) (Export, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Export{}, err
	}
	var record model.Exports
	err := jet.SELECT(table.Exports.AllColumns).
		FROM(table.Exports).
		WHERE(
			table.Exports.Owner.EQ(jet.String(owner)).
				AND(table.Exports.VolumeID.EQ(jet.String(volumeID))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Export{}, mapError(err)
	}
	return exportFromModel(record)
}

func (tx *sqlTx) PutExport(export Export) error {
	if err := validateExport(export); err != nil {
		return err
	}
	record := exportToModel(export)
	stmt := table.Exports.INSERT(table.Exports.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Exports.Owner, table.Exports.VolumeID).
		DO_UPDATE(jet.SET(
			table.Exports.Protocol.SET(table.Exports.EXCLUDED.Protocol),
			table.Exports.Initiator.SET(table.Exports.EXCLUDED.Initiator),
			table.Exports.TargetName.SET(table.Exports.EXCLUDED.TargetName),
			table.Exports.Lun.SET(table.Exports.EXCLUDED.Lun),
			table.Exports.Nsid.SET(table.Exports.EXCLUDED.Nsid),
			table.Exports.Portal.SET(table.Exports.EXCLUDED.Portal),
			table.Exports.State.SET(table.Exports.EXCLUDED.State),
			table.Exports.UpdatedAt.SET(table.Exports.EXCLUDED.UpdatedAt),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) DeleteExport(owner, volumeID string) error {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return err
	}
	result, err := table.Exports.DELETE().
		WHERE(
			table.Exports.Owner.EQ(jet.String(owner)).
				AND(table.Exports.VolumeID.EQ(jet.String(volumeID))),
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
