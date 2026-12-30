package state

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/voidstarit/kouja/internal/state/gen/model"
)

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func stringPtr(value string) *string {
	if value == "" {
		return nil
	}
	copied := value
	return &copied
}

func stringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func int64Value(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

func int32Value(value *int32) int32 {
	if value == nil {
		return 0
	}
	return *value
}

func boolFromInt(value int32) bool {
	return value != 0
}

func intFromBool(value bool) int32 {
	if value {
		return 1
	}
	return 0
}

func encodeStringsPtr(values []string) (*string, error) {
	if values == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("%w: encode string list: %v", ErrInvalid, err)
	}
	value := string(encoded)
	return &value, nil
}

func decodeStringsPtr(value *string) ([]string, error) {
	if value == nil || *value == "" {
		return nil, nil
	}
	var decoded []string
	if err := json.Unmarshal([]byte(*value), &decoded); err != nil {
		return nil, fmt.Errorf("%w: decode string list: %v", ErrInvalid, err)
	}
	return decoded, nil
}

func encodeMapPtr(values map[string]string) (*string, error) {
	if values == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("%w: encode string map: %v", ErrInvalid, err)
	}
	value := string(encoded)
	return &value, nil
}

func decodeMapPtr(value *string) (map[string]string, error) {
	if value == nil || *value == "" {
		return nil, nil
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(*value), &decoded); err != nil {
		return nil, fmt.Errorf("%w: decode string map: %v", ErrInvalid, err)
	}
	return decoded, nil
}

func timeFromText(value string) (time.Time, error) {
	parsed, err := time.Parse(dbTimeLayout, value)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, value)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid timestamp %q: %v", ErrInvalid, value, err)
	}
	return parsed.UTC(), nil
}

func timeFromPtr(value *string) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := timeFromText(*value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func timePtr(value *time.Time) *string {
	if value == nil {
		return nil
	}
	text := timeText(*value)
	return &text
}

func volumeFromModel(record model.Volumes) (Volume, error) {
	driftReasons, err := decodeStringsPtr(record.DriftReasons)
	if err != nil {
		return Volume{}, err
	}
	legacyIdentity, err := decodeMapPtr(record.LegacyIdentity)
	if err != nil {
		return Volume{}, err
	}
	createdAt, err := timeFromText(record.CreatedAt)
	if err != nil {
		return Volume{}, err
	}
	updatedAt, err := timeFromText(record.UpdatedAt)
	if err != nil {
		return Volume{}, err
	}
	return Volume{
		Owner:              record.Owner,
		VolumeID:           record.VolumeID,
		ResourceUUID:       record.ResourceUUID,
		LVName:             record.LvName,
		VGName:             record.VgName,
		RequestedSizeBytes: record.RequestedSizeBytes,
		ActualSizeBytes:    int64Value(record.ActualSizeBytes),
		State:              record.State,
		DriftReasons:       driftReasons,
		LastOperationID:    stringValue(record.LastOperationID),
		ErrorCode:          stringValue(record.ErrorCode),
		LegacyIdentity:     legacyIdentity,
		CreatedAt:          createdAt,
		UpdatedAt:          updatedAt,
	}, nil
}

func volumeToModel(volume Volume) (model.Volumes, error) {
	driftReasons, err := encodeStringsPtr(volume.DriftReasons)
	if err != nil {
		return model.Volumes{}, err
	}
	legacyIdentity, err := encodeMapPtr(volume.LegacyIdentity)
	if err != nil {
		return model.Volumes{}, err
	}
	actualSize := volume.ActualSizeBytes
	return model.Volumes{
		Owner:              volume.Owner,
		VolumeID:           volume.VolumeID,
		ResourceUUID:       volume.ResourceUUID,
		LvName:             volume.LVName,
		VgName:             volume.VGName,
		RequestedSizeBytes: volume.RequestedSizeBytes,
		ActualSizeBytes:    &actualSize,
		State:              volume.State,
		DriftReasons:       driftReasons,
		LastOperationID:    stringPtr(volume.LastOperationID),
		ErrorCode:          stringPtr(volume.ErrorCode),
		LegacyIdentity:     legacyIdentity,
		CreatedAt:          timeText(volume.CreatedAt),
		UpdatedAt:          timeText(volume.UpdatedAt),
	}, nil
}

func tombstoneFromModel(record model.VolumeTombstones) (Tombstone, error) {
	deletedAt, err := timeFromText(record.DeletedAt)
	if err != nil {
		return Tombstone{}, err
	}
	return Tombstone{
		Owner:           record.Owner,
		VolumeID:        record.VolumeID,
		ResourceUUID:    record.ResourceUUID,
		LVName:          record.LvName,
		VGName:          record.VgName,
		SizeBytes:       record.SizeBytes,
		DeletedAt:       deletedAt,
		LastOperationID: stringValue(record.LastOperationID),
		Reason:          stringValue(record.Reason),
	}, nil
}

func tombstoneToModel(tombstone Tombstone) model.VolumeTombstones {
	return model.VolumeTombstones{
		Owner:           tombstone.Owner,
		VolumeID:        tombstone.VolumeID,
		ResourceUUID:    tombstone.ResourceUUID,
		LvName:          tombstone.LVName,
		VgName:          tombstone.VGName,
		SizeBytes:       tombstone.SizeBytes,
		DeletedAt:       timeText(tombstone.DeletedAt),
		LastOperationID: stringPtr(tombstone.LastOperationID),
		Reason:          stringPtr(tombstone.Reason),
	}
}

func exportFromModel(record model.Exports) (Export, error) {
	createdAt, err := timeFromText(record.CreatedAt)
	if err != nil {
		return Export{}, err
	}
	updatedAt, err := timeFromText(record.UpdatedAt)
	if err != nil {
		return Export{}, err
	}
	return Export{
		Owner:      record.Owner,
		VolumeID:   record.VolumeID,
		Protocol:   record.Protocol,
		Initiator:  record.Initiator,
		TargetName: record.TargetName,
		LUN:        int32Value(record.Lun),
		NSID:       int32Value(record.Nsid),
		Portal:     record.Portal,
		State:      record.State,
		CreatedAt:  createdAt,
		UpdatedAt:  updatedAt,
	}, nil
}

func exportToModel(export Export) model.Exports {
	lun := export.LUN
	nsid := export.NSID
	return model.Exports{
		Owner:      export.Owner,
		VolumeID:   export.VolumeID,
		Protocol:   export.Protocol,
		Initiator:  export.Initiator,
		TargetName: export.TargetName,
		Lun:        &lun,
		Nsid:       &nsid,
		Portal:     export.Portal,
		State:      export.State,
		CreatedAt:  timeText(export.CreatedAt),
		UpdatedAt:  timeText(export.UpdatedAt),
	}
}

func observationFromModel(record model.VolumeObservations) (Observation, error) {
	observedAt, err := timeFromText(record.ObservedAt)
	if err != nil {
		return Observation{}, err
	}
	return Observation{
		Owner:             record.Owner,
		VolumeID:          record.VolumeID,
		LVPresent:         boolFromInt(record.LvPresent),
		ObservedSizeBytes: int64Value(record.ObservedSizeBytes),
		DevicePath:        stringValue(record.DevicePath),
		ObservedAt:        observedAt,
		Source:            record.Source,
	}, nil
}

func observationToModel(observation Observation) model.VolumeObservations {
	observedSize := observation.ObservedSizeBytes
	return model.VolumeObservations{
		Owner:             observation.Owner,
		VolumeID:          observation.VolumeID,
		LvPresent:         intFromBool(observation.LVPresent),
		ObservedSizeBytes: &observedSize,
		DevicePath:        stringPtr(observation.DevicePath),
		ObservedAt:        timeText(observation.ObservedAt),
		Source:            observation.Source,
	}
}

func exportObservationFromModel(record model.ExportObservations) (ExportObservation, error) {
	observedAt, err := timeFromText(record.ObservedAt)
	if err != nil {
		return ExportObservation{}, err
	}
	return ExportObservation{
		Owner:             record.Owner,
		VolumeID:          record.VolumeID,
		TargetPresent:     boolFromInt(record.TargetPresent),
		NamespacePresent:  boolFromInt(record.NamespacePresent),
		ACLPresent:        boolFromInt(record.ACLPresent),
		ActiveSessions:    record.ActiveSessions,
		SessionState:      record.SessionState,
		ObservedInitiator: stringValue(record.ObservedInitiator),
		ObservedAt:        observedAt,
		Source:            record.Source,
	}, nil
}

func exportObservationToModel(observation ExportObservation) model.ExportObservations {
	return model.ExportObservations{
		Owner:             observation.Owner,
		VolumeID:          observation.VolumeID,
		TargetPresent:     intFromBool(observation.TargetPresent),
		NamespacePresent:  intFromBool(observation.NamespacePresent),
		ACLPresent:        intFromBool(observation.ACLPresent),
		ActiveSessions:    observation.ActiveSessions,
		SessionState:      observation.SessionState,
		ObservedInitiator: stringPtr(observation.ObservedInitiator),
		ObservedAt:        timeText(observation.ObservedAt),
		Source:            observation.Source,
	}
}

func vgFromModel(record model.Vgs) (VG, error) {
	registeredAt, err := timeFromText(record.RegisteredAt)
	if err != nil {
		return VG{}, err
	}
	updatedAt, err := timeFromText(record.UpdatedAt)
	if err != nil {
		return VG{}, err
	}
	return VG{
		Name:         stringValue(record.Name),
		UUID:         record.UUID,
		State:        record.State,
		RegisteredAt: registeredAt,
		UpdatedAt:    updatedAt,
	}, nil
}

func vgToModel(vg VG) model.Vgs {
	name := vg.Name
	return model.Vgs{
		Name:         &name,
		UUID:         vg.UUID,
		State:        vg.State,
		RegisteredAt: timeText(vg.RegisteredAt),
		UpdatedAt:    timeText(vg.UpdatedAt),
	}
}

func grantFromModel(record model.Grants) (Grant, error) {
	expiresAt, err := timeFromText(record.ExpiresAt)
	if err != nil {
		return Grant{}, err
	}
	createdAt, err := timeFromText(record.CreatedAt)
	if err != nil {
		return Grant{}, err
	}
	return Grant{
		Owner:        record.Owner,
		VolumeID:     record.VolumeID,
		NodeID:       record.NodeID,
		NodeCallerID: record.NodeCallerID,
		ExpiresAt:    expiresAt,
		CreatedAt:    createdAt,
	}, nil
}

func grantToModel(grant Grant) model.Grants {
	return model.Grants{
		Owner:        grant.Owner,
		VolumeID:     grant.VolumeID,
		NodeID:       grant.NodeID,
		NodeCallerID: grant.NodeCallerID,
		ExpiresAt:    timeText(grant.ExpiresAt),
		CreatedAt:    timeText(grant.CreatedAt),
	}
}

func credentialFromModel(record model.Credentials) (Credential, error) {
	createdAt, err := timeFromText(record.CreatedAt)
	if err != nil {
		return Credential{}, err
	}
	rotatedAt, err := timeFromPtr(record.RotatedAt)
	if err != nil {
		return Credential{}, err
	}
	return Credential{
		ID:               stringValue(record.ID),
		Owner:            record.Owner,
		VolumeID:         record.VolumeID,
		Protocol:         record.Protocol,
		SecretCiphertext: record.SecretCiphertext,
		Nonce:            record.Nonce,
		KeyID:            record.KeyID,
		KeyFingerprint:   record.KeyFingerprint,
		State:            record.State,
		CreatedAt:        createdAt,
		RotatedAt:        rotatedAt,
	}, nil
}

func credentialToModel(credential Credential) model.Credentials {
	id := credential.ID
	return model.Credentials{
		ID:               &id,
		Owner:            credential.Owner,
		VolumeID:         credential.VolumeID,
		Protocol:         credential.Protocol,
		SecretCiphertext: credential.SecretCiphertext,
		Nonce:            credential.Nonce,
		KeyID:            credential.KeyID,
		KeyFingerprint:   credential.KeyFingerprint,
		State:            credential.State,
		CreatedAt:        timeText(credential.CreatedAt),
		RotatedAt:        timePtr(credential.RotatedAt),
	}
}

func operationFromModel(record model.Operations) (Operation, error) {
	deadlineAt, err := timeFromText(record.DeadlineAt)
	if err != nil {
		return Operation{}, err
	}
	createdAt, err := timeFromText(record.CreatedAt)
	if err != nil {
		return Operation{}, err
	}
	updatedAt, err := timeFromText(record.UpdatedAt)
	if err != nil {
		return Operation{}, err
	}
	return Operation{
		ID:                 stringValue(record.ID),
		Owner:              record.Owner,
		VolumeID:           record.VolumeID,
		ResourceUUID:       record.ResourceUUID,
		Action:             record.Action,
		RequestID:          stringValue(record.RequestID),
		RequestHash:        record.RequestHash,
		IntentJSON:         record.IntentJSON,
		State:              record.State,
		Attempt:            int(record.Attempt),
		MaxAttempts:        int(record.MaxAttempts),
		DeadlineAt:         deadlineAt,
		LastErrorCode:      stringValue(record.LastErrorCode),
		LastErrorRetryable: boolFromInt(record.LastErrorRetryable),
		CreatedAt:          createdAt,
		UpdatedAt:          updatedAt,
	}, nil
}

func operationToModel(operation Operation) model.Operations {
	id := operation.ID
	return model.Operations{
		ID:                 &id,
		Owner:              operation.Owner,
		VolumeID:           operation.VolumeID,
		ResourceUUID:       operation.ResourceUUID,
		Action:             operation.Action,
		RequestID:          stringPtr(operation.RequestID),
		RequestHash:        operation.RequestHash,
		IntentJSON:         operation.IntentJSON,
		State:              operation.State,
		Attempt:            int32(operation.Attempt),     //nolint:gosec // attempts are bounded by operation max attempts
		MaxAttempts:        int32(operation.MaxAttempts), //nolint:gosec // attempts are bounded by operation max attempts
		DeadlineAt:         timeText(operation.DeadlineAt),
		LastErrorCode:      stringPtr(operation.LastErrorCode),
		LastErrorRetryable: intFromBool(operation.LastErrorRetryable),
		CreatedAt:          timeText(operation.CreatedAt),
		UpdatedAt:          timeText(operation.UpdatedAt),
	}
}

func certificateFromModel(record model.Certificates) (Certificate, error) {
	notBefore, err := timeFromText(record.NotBefore)
	if err != nil {
		return Certificate{}, err
	}
	notAfter, err := timeFromText(record.NotAfter)
	if err != nil {
		return Certificate{}, err
	}
	createdAt, err := timeFromText(record.CreatedAt)
	if err != nil {
		return Certificate{}, err
	}
	revokedAt, err := timeFromPtr(record.RevokedAt)
	if err != nil {
		return Certificate{}, err
	}
	return Certificate{
		SerialNumber:   stringValue(record.SerialNumber),
		Role:           record.Role,
		Name:           record.Name,
		IssuedBy:       record.IssuedBy,
		IssuerSerial:   record.IssuerSerial,
		RequestID:      stringPointer(record.RequestID),
		CertificatePEM: record.CertificatePem,
		ClientCAPEM:    record.ClientCaPem,
		CertFile:       record.CertFile,
		KeyFile:        record.KeyFile,
		NotBefore:      notBefore,
		NotAfter:       notAfter,
		CreatedAt:      createdAt,
		RevokedAt:      revokedAt,
		RevokedReason:  stringValue(record.RevokedReason),
		Revoked:        revokedAt != nil,
	}, nil
}

func certificateToModel(certificate Certificate) model.Certificates {
	serial := certificate.SerialNumber
	return model.Certificates{
		SerialNumber:   &serial,
		Role:           certificate.Role,
		Name:           certificate.Name,
		IssuedBy:       certificate.IssuedBy,
		IssuerSerial:   certificate.IssuerSerial,
		RequestID:      stringPointer(certificate.RequestID),
		CertificatePem: certificate.CertificatePEM,
		ClientCaPem:    certificate.ClientCAPEM,
		CertFile:       certificate.CertFile,
		KeyFile:        certificate.KeyFile,
		NotBefore:      timeText(certificate.NotBefore),
		NotAfter:       timeText(certificate.NotAfter),
		CreatedAt:      timeText(certificate.CreatedAt),
		RevokedAt:      timePtr(certificate.RevokedAt),
		RevokedReason:  stringPtr(certificate.RevokedReason),
	}
}
