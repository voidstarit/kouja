package state

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-jet/jet/v2/qrm"
)

const dbTimeLayout = time.RFC3339Nano

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, qrm.ErrNoRows) || errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "constraint failed") ||
		strings.Contains(message, "unique constraint") ||
		strings.Contains(message, "foreign key") ||
		strings.Contains(message, "database is locked") ||
		strings.Contains(message, "database is busy") {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return err
}

func nowUTC() time.Time {
	return time.Now().UTC()
}

func timeText(value time.Time) string {
	return value.UTC().Format(dbTimeLayout)
}

func nullableStringValue(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func validateOwnerVolume(owner, volumeID string) error {
	if owner == "" || volumeID == "" {
		return fmt.Errorf("%w: owner and volume_id are required", ErrInvalid)
	}
	return nil
}

func validateVolume(volume Volume) error {
	if err := validateOwnerVolume(volume.Owner, volume.VolumeID); err != nil {
		return err
	}
	if volume.ResourceUUID == "" || volume.LVName == "" || volume.VGName == "" || volume.State == "" {
		return fmt.Errorf("%w: resource_uuid, lv_name, vg_name, and state are required", ErrInvalid)
	}
	if volume.RequestedSizeBytes < 0 {
		return fmt.Errorf("%w: requested_size_bytes must not be negative", ErrInvalid)
	}
	if volume.ActualSizeBytes < 0 {
		return fmt.Errorf("%w: actual_size_bytes must not be negative", ErrInvalid)
	}
	return nil
}

func validateExport(export Export) error {
	if err := validateOwnerVolume(export.Owner, export.VolumeID); err != nil {
		return err
	}
	if export.Protocol == "" || export.Initiator == "" || export.TargetName == "" || export.Portal == "" || export.State == "" {
		return fmt.Errorf("%w: protocol, initiator, target_name, portal, and state are required", ErrInvalid)
	}
	return nil
}

func validateTombstone(tombstone Tombstone) error {
	if err := validateOwnerVolume(tombstone.Owner, tombstone.VolumeID); err != nil {
		return err
	}
	if tombstone.ResourceUUID == "" || tombstone.LVName == "" || tombstone.VGName == "" {
		return fmt.Errorf("%w: resource_uuid, lv_name, and vg_name are required", ErrInvalid)
	}
	if tombstone.SizeBytes < 0 {
		return fmt.Errorf("%w: size_bytes must not be negative", ErrInvalid)
	}
	return nil
}

func validateOperation(operation Operation) error {
	if err := validateOwnerVolume(operation.Owner, operation.VolumeID); err != nil {
		return err
	}
	if operation.ID == "" || operation.ResourceUUID == "" || operation.Action == "" ||
		operation.RequestHash == "" || operation.IntentJSON == "" || operation.State == "" {
		return fmt.Errorf("%w: operation id, resource_uuid, action, request_hash, intent_json, and state are required", ErrInvalid)
	}
	if operation.Attempt < 0 || operation.MaxAttempts < 0 {
		return fmt.Errorf("%w: operation attempts must not be negative", ErrInvalid)
	}
	return nil
}

func validateCredential(credential Credential) error {
	if err := validateOwnerVolume(credential.Owner, credential.VolumeID); err != nil {
		return err
	}
	if credential.ID == "" || credential.Protocol == "" || credential.KeyID == "" ||
		credential.KeyFingerprint == "" || credential.State == "" {
		return fmt.Errorf("%w: credential id, protocol, key_id, key_fingerprint, and state are required", ErrInvalid)
	}
	if len(credential.SecretCiphertext) == 0 || len(credential.Nonce) == 0 {
		return fmt.Errorf("%w: credential ciphertext and nonce are required", ErrInvalid)
	}
	return nil
}
