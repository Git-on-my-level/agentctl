package store

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/Git-on-my-level/agentctl/internal/model"
	"go.etcd.io/bbolt"
)

const delegationBindingScope = "execution:delegation-binding"

// Keep a second immutable copy in the existing idempotency graph. Older
// supervisors can rewrite execution projections without knowing new fields;
// they do not rewrite immutable idempotency records. Existing retention removes
// this record with its execution, including on older binaries.
func putDelegationBinding(tx *bbolt.Tx, execution model.Execution) error {
	if execution.Delegation == nil {
		return nil
	}
	record := mutationRecord{Scope: delegationBindingScope, Key: execution.ID.String(), InputDigest: execution.Delegation.RequestSHA256, ObjectType: "execution", ObjectID: execution.ID.String(), Delegation: execution.Delegation, NativePlan: execution.Delegation.NativePlan}
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return tx.Bucket(bIdempotency).Put([]byte(delegationBindingScope+"\x00"+execution.ID.String()), body)
}

func decodeExecution(tx *bbolt.Tx, raw []byte, execution *model.Execution) error {
	var row executionRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	if row.ReviewRecovery != nil {
		if row.OpenCodeRecovery != nil || row.ReviewRecovery.Kind != model.OpenCodeReview {
			return fmt.Errorf("%w: invalid review recovery schedule", ErrCorrupt)
		}
		row.OpenCodeRecovery = row.ReviewRecovery
	}
	*execution = row.Execution
	if err := hydrateChildExitRecheck(tx.Bucket(bIdempotency).Get([]byte(childExitRecheckScope+"\x00"+execution.ID.String())), execution); err != nil {
		return err
	}
	if err := hydrateAutomaticContinuationBinding(tx, execution); err != nil {
		return err
	}
	if err := hydrateAttributionBinding(tx, execution); err != nil {
		return err
	}
	if err := hydrateCallerBinding(tx, execution); err != nil {
		return err
	}
	return hydrateDelegationRecord(tx.Bucket(bIdempotency).Get([]byte(delegationBindingScope+"\x00"+execution.ID.String())), execution)
}

func hydrateDelegationRecord(data []byte, execution *model.Execution) error {
	if data == nil {
		return nil
	} // Legacy non-delegated records have no snapshot.
	var record mutationRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	if record.Scope != delegationBindingScope || record.Key != execution.ID.String() || record.ObjectType != "execution" || record.ObjectID != execution.ID.String() || record.Delegation == nil || record.InputDigest != record.Delegation.RequestSHA256 {
		return fmt.Errorf("%w: invalid delegation idempotency binding", ErrCorrupt)
	}
	if err := record.Delegation.Validate(); err != nil {
		return fmt.Errorf("%w: invalid delegation metadata", ErrCorrupt)
	}
	if execution.Delegation != nil && !projectionAgreesWithSnapshot(execution.Delegation, record.Delegation) {
		return fmt.Errorf("%w: conflicting delegation bindings", ErrCorrupt)
	}
	record.Delegation.NativePlan = record.NativePlan
	if err := record.Delegation.Validate(); err != nil {
		return fmt.Errorf("%w: invalid delegation native plan", ErrCorrupt)
	}
	execution.Delegation = record.Delegation
	return nil
}

// Older supervisors rewrite execution projections without fields added after
// they shipped. Recover those from the immutable snapshot unless the
// projection contradicts it.
func projectionAgreesWithSnapshot(projection, snapshot *model.DelegationBinding) bool {
	comparable := *snapshot
	if projection.RemotePlan == nil {
		comparable.RemotePlan = nil
	} else if comparable.RemotePlan != nil {
		remote := *comparable.RemotePlan
		if projection.RemotePlan.HandoffContract == "" {
			remote.HandoffContract = ""
		}
		if !projection.RemotePlan.ProgressReminder {
			remote.ProgressReminder = false
		}
		comparable.RemotePlan = &remote
	}
	if projection.Continuation == nil {
		comparable.Continuation = nil
	}
	if projection.Capacity == nil {
		comparable.Capacity = nil
	}
	if projection.Resolved.Settings.Access == "" {
		comparable.Resolved.Settings.Access = ""
	}
	if projection.Resolved.Settings.AutoCompactWindow == "" {
		comparable.Resolved.Settings.AutoCompactWindow = ""
	}
	return reflect.DeepEqual(projection, &comparable)
}
