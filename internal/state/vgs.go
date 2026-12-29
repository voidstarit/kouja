package state

import (
	"fmt"

	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func (tx *sqlTx) GetVG(name string) (VG, error) {
	if name == "" {
		return VG{}, fmt.Errorf("%w: vg name is required", ErrInvalid)
	}
	var record model.Vgs
	err := jet.SELECT(table.Vgs.AllColumns).
		FROM(table.Vgs).
		WHERE(table.Vgs.Name.EQ(jet.String(name))).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return VG{}, mapError(err)
	}
	return vgFromModel(record)
}

func (tx *sqlTx) ListVGs() ([]VG, error) {
	var records []model.Vgs
	err := jet.SELECT(table.Vgs.AllColumns).
		FROM(table.Vgs).
		ORDER_BY(table.Vgs.Name.ASC()).
		QueryContext(tx.ctx, tx.tx, &records)
	if err != nil {
		return nil, mapError(err)
	}
	vgs := make([]VG, 0, len(records))
	for _, record := range records {
		vg, err := vgFromModel(record)
		if err != nil {
			return nil, err
		}
		vgs = append(vgs, vg)
	}
	return vgs, nil
}

func (tx *sqlTx) PutVG(vg VG) error {
	if vg.Name == "" || vg.UUID == "" || vg.State == "" {
		return fmt.Errorf("%w: vg name, uuid, and state are required", ErrInvalid)
	}
	record := vgToModel(vg)
	stmt := table.Vgs.INSERT(table.Vgs.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Vgs.Name).
		DO_UPDATE(jet.SET(
			table.Vgs.UUID.SET(table.Vgs.EXCLUDED.UUID),
			table.Vgs.State.SET(table.Vgs.EXCLUDED.State),
			table.Vgs.UpdatedAt.SET(table.Vgs.EXCLUDED.UpdatedAt),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) DeleteVG(name string) error {
	if name == "" {
		return fmt.Errorf("%w: vg name is required", ErrInvalid)
	}
	result, err := table.Vgs.DELETE().
		WHERE(table.Vgs.Name.EQ(jet.String(name))).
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

func (tx *sqlTx) GetSetting(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("%w: setting key is required", ErrInvalid)
	}
	var record model.Settings
	err := jet.SELECT(table.Settings.AllColumns).
		FROM(table.Settings).
		WHERE(table.Settings.Key.EQ(jet.String(key))).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return "", mapError(err)
	}
	return record.Value, nil
}

func (tx *sqlTx) PutSetting(key, value string) error {
	if key == "" {
		return fmt.Errorf("%w: setting key is required", ErrInvalid)
	}
	record := model.Settings{Key: stringPtr(key), Value: value}
	stmt := table.Settings.INSERT(table.Settings.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Settings.Key).
		DO_UPDATE(jet.SET(
			table.Settings.Value.SET(table.Settings.EXCLUDED.Value),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}
