package operations

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/voidstarit/kouja/internal/state"
)

// StaleOperation identifies an operation row that was recovered by the
// periodic consistency audit.
type StaleOperation struct {
	ID       string
	Owner    string
	VolumeID string
	Action   string
}

// StaleOperationAudit reports operations moved out of running by one audit
// pass. Recovery only marks the row needs_attention; it never retries the
// operation or deletes LV/target state.
type StaleOperationAudit struct {
	Recovered []StaleOperation
}

func (manager *Manager) trackOperation(id string) func() {
	if manager == nil || id == "" {
		return func() {}
	}
	manager.activeMu.Lock()
	if manager.active == nil {
		manager.active = make(map[string]int)
	}
	manager.active[id]++
	manager.activeMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			manager.activeMu.Lock()
			manager.active[id]--
			if manager.active[id] <= 0 {
				delete(manager.active, id)
			}
			manager.activeMu.Unlock()
		})
	}
}

// OperationActive reports whether this process is currently executing the
// operation ID. It is used by the consistency audit to avoid racing with a
// live operation whose deadline has been exceeded.
func (manager *Manager) OperationActive(id string) bool {
	if manager == nil || id == "" {
		return false
	}
	manager.activeMu.Lock()
	defer manager.activeMu.Unlock()
	return manager.active[id] > 0
}

// AuditStaleOperations finds expired running operation rows that are not
// owned by an active in-process operation and moves them to needs_attention.
// It is safe to call while the agent is serving; per-volume locking ensures it
// never mutates a row that a live operation is still writing.
func (manager *Manager) AuditStaleOperations(ctx context.Context) (StaleOperationAudit, error) {
	var result StaleOperationAudit
	if manager.store == nil {
		return result, fmt.Errorf("%w: store is required", ErrInvalidRequest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	operations, err := manager.listRunningOperations(ctx)
	if err != nil {
		return result, err
	}
	now := manager.now()
	for _, candidate := range operations {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if manager.OperationActive(candidate.ID) || now.Before(candidate.DeadlineAt) {
			continue
		}
		recovered, err := manager.recoverStaleOperation(ctx, candidate, now)
		if err != nil {
			return result, err
		}
		if recovered {
			result.Recovered = append(result.Recovered, StaleOperation{
				ID: candidate.ID, Owner: candidate.Owner, VolumeID: candidate.VolumeID, Action: candidate.Action,
			})
		}
	}
	if manager.opts.Metrics != nil {
		for range result.Recovered {
			manager.opts.Metrics.Inc("kouja_stale_operations_recovered_total")
		}
	}
	return result, nil
}

func (manager *Manager) listRunningOperations(ctx context.Context) ([]state.Operation, error) {
	var operations []state.Operation
	err := manager.store.Transact(ctx, func(tx state.Tx) error {
		values, err := tx.ListRunningOperations()
		operations = values
		return err
	})
	return operations, err
}

func (manager *Manager) recoverStaleOperation(ctx context.Context, candidate state.Operation, now time.Time) (bool, error) {
	unlock, err := manager.volumeLocks.Lock(ctx, candidate.Owner+"\x00"+candidate.VolumeID)
	if err != nil {
		return false, err
	}
	defer unlock()
	if manager.OperationActive(candidate.ID) {
		return false, nil
	}
	recovered := false
	persistCtx, cancel := durableContext(ctx)
	defer cancel()
	err = manager.store.Transact(persistCtx, func(tx state.Tx) error {
		operation, err := tx.GetOperationByID(candidate.ID)
		if errors.Is(err, state.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.State != "running" || now.Before(operation.DeadlineAt) {
			return nil
		}
		marked, err := markStaleOperation(tx, operation, now, true, true)
		if err != nil {
			return err
		}
		recovered = marked
		return nil
	})
	return recovered, err
}

// markStaleOperation records an interrupted or orphaned running operation for
// administrator review. When the operation is still the volume's latest op,
// the volume is moved to failed only if its state is transitional (or when
// ignoreVolumeState is set for startup recovery).
func markStaleOperation(tx state.Tx, operation state.Operation, now time.Time, requireExpired, onlyTransitional bool) (bool, error) {
	if operation.State != "running" {
		return false, nil
	}
	if requireExpired && now.Before(operation.DeadlineAt) {
		return false, nil
	}
	operation.State = "needs_attention"
	operation.LastErrorCode = "OPERATION_NEEDS_ATTENTION"
	operation.LastErrorRetryable = false
	operation.UpdatedAt = now
	if err := tx.PutOperation(operation); err != nil {
		return false, err
	}
	volume, volumeErr := tx.GetVolume(operation.Owner, operation.VolumeID)
	if volumeErr == nil {
		if volume.LastOperationID == operation.ID && (!onlyTransitional || isTransitionalVolumeState(volume.State)) {
			volume.State = "failed"
			volume.ErrorCode = "OPERATION_NEEDS_ATTENTION"
			volume.UpdatedAt = now
			if err := tx.PutVolume(volume); err != nil {
				return false, err
			}
		}
	} else if !errors.Is(volumeErr, state.ErrNotFound) {
		return false, volumeErr
	}
	if err := tx.PutAudit(state.Audit{
		Timestamp:   now,
		Caller:      operation.Owner,
		OperationID: operation.ID,
		RequestID:   operation.RequestID,
		VolumeID:    operation.VolumeID,
		Action:      operation.Action,
		Result:      "needs_attention",
		ErrorCode:   "OPERATION_NEEDS_ATTENTION",
	}); err != nil {
		return false, err
	}
	return true, nil
}

func isTransitionalVolumeState(value string) bool {
	switch value {
	case "creating", "exporting", "unexporting", "resizing", "deleting":
		return true
	default:
		return false
	}
}
