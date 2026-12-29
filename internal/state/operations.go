package state

import (
	"fmt"

	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func (tx *sqlTx) GetOperation(owner, volumeID, action, requestHash string) (Operation, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Operation{}, err
	}
	if action == "" || requestHash == "" {
		return Operation{}, fmt.Errorf("%w: action and request_hash are required", ErrInvalid)
	}
	var record model.Operations
	err := jet.SELECT(table.Operations.AllColumns).
		FROM(table.Operations).
		WHERE(
			table.Operations.Owner.EQ(jet.String(owner)).
				AND(table.Operations.VolumeID.EQ(jet.String(volumeID))).
				AND(table.Operations.Action.EQ(jet.String(action))).
				AND(table.Operations.RequestHash.EQ(jet.String(requestHash))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Operation{}, mapError(err)
	}
	return operationFromModel(record)
}

func (tx *sqlTx) GetOperationByID(id string) (Operation, error) {
	if id == "" {
		return Operation{}, fmt.Errorf("%w: operation id is required", ErrInvalid)
	}
	var record model.Operations
	err := jet.SELECT(table.Operations.AllColumns).
		FROM(table.Operations).
		WHERE(table.Operations.ID.EQ(jet.String(id))).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Operation{}, mapError(err)
	}
	return operationFromModel(record)
}

func (tx *sqlTx) ListOperations(owner, volumeID string) ([]Operation, error) {
	stmt := jet.SELECT(table.Operations.AllColumns).FROM(table.Operations)
	switch {
	case owner != "" && volumeID != "":
		stmt = stmt.WHERE(
			table.Operations.Owner.EQ(jet.String(owner)).
				AND(table.Operations.VolumeID.EQ(jet.String(volumeID))),
		)
	case owner != "":
		stmt = stmt.WHERE(table.Operations.Owner.EQ(jet.String(owner)))
	case volumeID != "":
		stmt = stmt.WHERE(table.Operations.VolumeID.EQ(jet.String(volumeID)))
	}
	stmt = stmt.ORDER_BY(table.Operations.CreatedAt.DESC(), table.Operations.ID.ASC())
	return tx.queryOperations(stmt)
}

func (tx *sqlTx) ListRunningOperations() ([]Operation, error) {
	stmt := jet.SELECT(table.Operations.AllColumns).
		FROM(table.Operations).
		WHERE(table.Operations.State.EQ(jet.String("running"))).
		ORDER_BY(table.Operations.CreatedAt.ASC(), table.Operations.ID.ASC())
	return tx.queryOperations(stmt)
}

func (tx *sqlTx) queryOperations(stmt jet.SelectStatement) ([]Operation, error) {
	var records []model.Operations
	if err := stmt.QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	operations := make([]Operation, 0, len(records))
	for _, record := range records {
		operation, err := operationFromModel(record)
		if err != nil {
			return nil, err
		}
		operations = append(operations, operation)
	}
	return operations, nil
}

func (tx *sqlTx) PutOperation(operation Operation) error {
	if err := validateOperation(operation); err != nil {
		return err
	}
	record := operationToModel(operation)
	stmt := table.Operations.INSERT(table.Operations.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Operations.ID).
		DO_UPDATE(jet.SET(
			table.Operations.ResourceUUID.SET(table.Operations.EXCLUDED.ResourceUUID),
			table.Operations.RequestID.SET(table.Operations.EXCLUDED.RequestID),
			table.Operations.RequestHash.SET(table.Operations.EXCLUDED.RequestHash),
			table.Operations.IntentJSON.SET(table.Operations.EXCLUDED.IntentJSON),
			table.Operations.State.SET(table.Operations.EXCLUDED.State),
			table.Operations.Attempt.SET(table.Operations.EXCLUDED.Attempt),
			table.Operations.MaxAttempts.SET(table.Operations.EXCLUDED.MaxAttempts),
			table.Operations.DeadlineAt.SET(table.Operations.EXCLUDED.DeadlineAt),
			table.Operations.LastErrorCode.SET(table.Operations.EXCLUDED.LastErrorCode),
			table.Operations.LastErrorRetryable.SET(table.Operations.EXCLUDED.LastErrorRetryable),
			table.Operations.UpdatedAt.SET(table.Operations.EXCLUDED.UpdatedAt),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) PutGrant(grant Grant) error {
	if err := validateOwnerVolume(grant.Owner, grant.VolumeID); err != nil {
		return err
	}
	if grant.NodeID == "" || grant.NodeCallerID == "" {
		return fmt.Errorf("%w: node_id and node_caller_id are required", ErrInvalid)
	}
	record := grantToModel(grant)
	stmt := table.Grants.INSERT(table.Grants.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Grants.Owner, table.Grants.VolumeID, table.Grants.NodeID).
		DO_UPDATE(jet.SET(
			table.Grants.NodeCallerID.SET(table.Grants.EXCLUDED.NodeCallerID),
			table.Grants.ExpiresAt.SET(table.Grants.EXCLUDED.ExpiresAt),
			table.Grants.CreatedAt.SET(table.Grants.EXCLUDED.CreatedAt),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) GetGrant(owner, volumeID, nodeID string) (Grant, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Grant{}, err
	}
	if nodeID == "" {
		return Grant{}, fmt.Errorf("%w: node_id is required", ErrInvalid)
	}
	var record model.Grants
	err := jet.SELECT(table.Grants.AllColumns).
		FROM(table.Grants).
		WHERE(
			table.Grants.Owner.EQ(jet.String(owner)).
				AND(table.Grants.VolumeID.EQ(jet.String(volumeID))).
				AND(table.Grants.NodeID.EQ(jet.String(nodeID))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Grant{}, mapError(err)
	}
	return grantFromModel(record)
}

func (tx *sqlTx) ListGrants(owner, volumeID string) ([]Grant, error) {
	stmt := jet.SELECT(table.Grants.AllColumns).FROM(table.Grants)
	switch {
	case owner != "" && volumeID != "":
		stmt = stmt.WHERE(
			table.Grants.Owner.EQ(jet.String(owner)).
				AND(table.Grants.VolumeID.EQ(jet.String(volumeID))),
		)
	case owner != "":
		stmt = stmt.WHERE(table.Grants.Owner.EQ(jet.String(owner)))
	case volumeID != "":
		stmt = stmt.WHERE(table.Grants.VolumeID.EQ(jet.String(volumeID)))
	}
	stmt = stmt.ORDER_BY(table.Grants.ExpiresAt.ASC(), table.Grants.NodeID.ASC())
	var records []model.Grants
	if err := stmt.QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, mapError(err)
	}
	grants := make([]Grant, 0, len(records))
	for _, record := range records {
		grant, err := grantFromModel(record)
		if err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	return grants, nil
}

func (tx *sqlTx) DeleteGrant(owner, volumeID, nodeID string) error {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return err
	}
	if nodeID == "" {
		return fmt.Errorf("%w: node_id is required", ErrInvalid)
	}
	result, err := table.Grants.DELETE().
		WHERE(
			table.Grants.Owner.EQ(jet.String(owner)).
				AND(table.Grants.VolumeID.EQ(jet.String(volumeID))).
				AND(table.Grants.NodeID.EQ(jet.String(nodeID))),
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
