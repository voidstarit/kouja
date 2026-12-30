package state

import (
	"fmt"
	"time"

	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/google/uuid"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func (tx *sqlTx) PutCredential(credential Credential) error {
	if err := validateCredential(credential); err != nil {
		return err
	}
	record := credentialToModel(credential)
	stmt := table.Credentials.INSERT(table.Credentials.AllColumns).
		MODEL(&record).
		ON_CONFLICT(table.Credentials.ID).
		DO_UPDATE(jet.SET(
			table.Credentials.Protocol.SET(table.Credentials.EXCLUDED.Protocol),
			table.Credentials.SecretCiphertext.SET(table.Credentials.EXCLUDED.SecretCiphertext),
			table.Credentials.Nonce.SET(table.Credentials.EXCLUDED.Nonce),
			table.Credentials.KeyID.SET(table.Credentials.EXCLUDED.KeyID),
			table.Credentials.KeyFingerprint.SET(table.Credentials.EXCLUDED.KeyFingerprint),
			table.Credentials.State.SET(table.Credentials.EXCLUDED.State),
			table.Credentials.RotatedAt.SET(table.Credentials.EXCLUDED.RotatedAt),
		))
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) GetActiveCredential(owner, volumeID string) (Credential, error) {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return Credential{}, err
	}
	var record model.Credentials
	err := jet.SELECT(table.Credentials.AllColumns).
		FROM(table.Credentials).
		WHERE(
			table.Credentials.Owner.EQ(jet.String(owner)).
				AND(table.Credentials.VolumeID.EQ(jet.String(volumeID))).
				AND(table.Credentials.State.EQ(jet.String("active"))),
		).
		ORDER_BY(table.Credentials.CreatedAt.DESC()).
		LIMIT(1).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Credential{}, mapError(err)
	}
	return credentialFromModel(record)
}

func (tx *sqlTx) DeleteCredential(owner, volumeID string) error {
	if err := validateOwnerVolume(owner, volumeID); err != nil {
		return err
	}
	result, err := table.Credentials.DELETE().
		WHERE(
			table.Credentials.Owner.EQ(jet.String(owner)).
				AND(table.Credentials.VolumeID.EQ(jet.String(volumeID))),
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

func (tx *sqlTx) PutAudit(audit Audit) error {
	if audit.Caller == "" || audit.OperationID == "" || audit.Action == "" || audit.Result == "" {
		return fmt.Errorf("%w: caller, operation_id, action, and result are required", ErrInvalid)
	}
	if audit.Timestamp.IsZero() {
		audit.Timestamp = nowUTC()
	}
	var (
		stmt jet.InsertStatement
		err  error
	)
	if audit.ID > 0 {
		stmt = table.Audit.INSERT(
			table.Audit.ID,
			table.Audit.Timestamp,
			table.Audit.Caller,
			table.Audit.OperationID,
			table.Audit.RequestID,
			table.Audit.VolumeID,
			table.Audit.Action,
			table.Audit.Protocol,
			table.Audit.Initiator,
			table.Audit.PreState,
			table.Audit.PostState,
			table.Audit.Result,
			table.Audit.ErrorCode,
			table.Audit.SourceIP,
		).VALUES(
			jet.Int64(audit.ID),
			jet.String(timeText(audit.Timestamp)),
			jet.String(audit.Caller),
			jet.String(audit.OperationID),
			nullableStringValue(audit.RequestID),
			nullableStringValue(audit.VolumeID),
			jet.String(audit.Action),
			nullableStringValue(audit.Protocol),
			nullableStringValue(audit.Initiator),
			nullableStringValue(audit.PreState),
			nullableStringValue(audit.PostState),
			jet.String(audit.Result),
			nullableStringValue(audit.ErrorCode),
			nullableStringValue(audit.SourceIP),
		)
	} else {
		stmt = table.Audit.INSERT(
			table.Audit.Timestamp,
			table.Audit.Caller,
			table.Audit.OperationID,
			table.Audit.RequestID,
			table.Audit.VolumeID,
			table.Audit.Action,
			table.Audit.Protocol,
			table.Audit.Initiator,
			table.Audit.PreState,
			table.Audit.PostState,
			table.Audit.Result,
			table.Audit.ErrorCode,
			table.Audit.SourceIP,
		).VALUES(
			jet.String(timeText(audit.Timestamp)),
			jet.String(audit.Caller),
			jet.String(audit.OperationID),
			nullableStringValue(audit.RequestID),
			nullableStringValue(audit.VolumeID),
			jet.String(audit.Action),
			nullableStringValue(audit.Protocol),
			nullableStringValue(audit.Initiator),
			nullableStringValue(audit.PreState),
			nullableStringValue(audit.PostState),
			jet.String(audit.Result),
			nullableStringValue(audit.ErrorCode),
			nullableStringValue(audit.SourceIP),
		)
	}
	_, err = stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) PutAuditEvent(event AuditEvent) error {
	if event.CallerOwner == "" || event.Action == "" || event.Result == "" {
		return fmt.Errorf("%w: caller, action, and result are required", ErrInvalid)
	}
	if event.OperationID == "" {
		event.OperationID = uuid.NewString()
	}
	stmt := table.Audit.INSERT(
		table.Audit.Timestamp,
		table.Audit.Caller,
		table.Audit.OperationID,
		table.Audit.RequestID,
		table.Audit.Action,
		table.Audit.Result,
		table.Audit.ErrorCode,
		table.Audit.SourceIP,
		table.Audit.ResourceType,
		table.Audit.ResourceID,
		table.Audit.Role,
		table.Audit.Name,
		table.Audit.Detail,
	).VALUES(
		jet.String(timeText(nowUTC())),
		jet.String(event.CallerOwner),
		jet.String(event.OperationID),
		nullableStringValue(event.RequestID),
		jet.String(event.Action),
		jet.String(event.Result),
		nullableStringValue(event.ErrorCode),
		nullableStringValue(event.RemoteAddr),
		nullableStringValue(event.ResourceType),
		nullableStringValue(event.ResourceID),
		nullableStringValue(event.Role),
		nullableStringValue(event.Name),
		nullableStringValue(event.Detail),
	)
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) DeleteAuditBefore(before time.Time) (int64, error) {
	subquery := table.Audit.SELECT(table.Audit.ID).
		WHERE(table.Audit.Timestamp.LT(jet.String(timeText(before)))).
		ORDER_BY(table.Audit.Timestamp.ASC()).
		LIMIT(100)
	result, err := table.Audit.DELETE().
		WHERE(table.Audit.ID.IN(subquery)).
		ExecContext(tx.ctx, tx.tx)
	if err != nil {
		return 0, mapError(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, mapError(err)
	}
	return affected, nil
}
