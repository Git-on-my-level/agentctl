package store

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"go.etcd.io/bbolt"
)

// Same-epoch readers validate the kinds in opencode_recovery. Keep fresh
// review retries in an optional field so those readers can scan the row
// without mistaking a fresh launch for a session continuation.
type executionRow struct {
	model.Execution
	ReviewRecovery *model.OpenCodeRecovery `json:"review_recovery,omitempty"`
}

const reviewRecoveryScope = "execution:review-recovery"
const reviewRecoveryDigest = "review-recovery:v1"

// Keep the schedule alongside the execution in the retention graph. Older
// writers can replace the execution projection without touching this record.
func encodeExecution(tx *bbolt.Tx, execution model.Execution) ([]byte, error) {
	row := executionRow{Execution: execution}
	id := execution.ID.String()
	key := []byte(reviewRecoveryScope + "\x00" + id)
	records := tx.Bucket(bIdempotency)
	if r := execution.OpenCodeRecovery; r != nil && r.Kind == model.OpenCodeReview {
		row.ReviewRecovery = r
		row.OpenCodeRecovery = nil
		record := mutationRecord{Scope: reviewRecoveryScope, Key: id, InputDigest: reviewRecoveryDigest,
			ObjectType: "execution", ObjectID: id, ReviewRecovery: r}
		raw, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		if err := records.Put(key, raw); err != nil {
			return nil, err
		}
	} else if records.Get(key) != nil {
		if err := records.Delete(key); err != nil {
			return nil, err
		}
	}
	return json.Marshal(row)
}

func hydrateReviewRecovery(raw []byte, row *executionRow) error {
	if raw != nil {
		var record mutationRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		id := row.ID.String()
		if record.Scope != reviewRecoveryScope || record.Key != id || record.ObjectID != id ||
			record.ObjectType != "execution" || record.InputDigest != reviewRecoveryDigest || record.ReviewRecovery == nil {
			return fmt.Errorf("%w: invalid review recovery binding", ErrCorrupt)
		}
		if row.ReviewRecovery != nil && *row.ReviewRecovery != *record.ReviewRecovery {
			return fmt.Errorf("%w: conflicting review recovery schedules", ErrCorrupt)
		}
		row.ReviewRecovery = record.ReviewRecovery
	}
	if row.ReviewRecovery != nil {
		if row.OpenCodeRecovery != nil || row.ReviewRecovery.Kind != model.OpenCodeReview {
			return fmt.Errorf("%w: invalid review recovery schedule", ErrCorrupt)
		}
		row.OpenCodeRecovery = row.ReviewRecovery
	}
	return nil
}

// Admission and the back-pointer commit together. An owner lost after this
// transaction leaves the exact admitted successor observable, even if the
// native prompt was never sent.
func (j *Journal) linkOpenCodeRecovery(tx *bbolt.Tx, successor model.Execution, now time.Time) error {
	bucket := tx.Bucket(bExecutions)
	key := []byte(successor.RetryOf.String())
	raw := bucket.Get(key)
	if raw == nil {
		return ErrNotFound
	}
	var source model.Execution
	if err := decodeExecution(tx, raw, &source); err != nil {
		return corrupt(err)
	}
	recovery := source.OpenCodeRecovery
	if !source.OpenCodeRecoveryPending(now) || !recovery.Claimed || now.Before(recovery.NotBefore) {
		return fmt.Errorf("%w: OpenCode recovery claim is no longer active", ErrConflict)
	}
	source.SupersededBy = &successor.ID
	source.Revision++
	source.UpdatedAt = now
	encoded, err := encodeExecution(tx, source)
	if err != nil {
		return err
	}
	if err := bucket.Put(key, encoded); err != nil {
		return err
	}
	projection := map[string]any{"authority_scope": source.Authority, "execution_fingerprint": source.ID.String(),
		"kind": model.EventSuperseded, "source": "opencode-recovery:" + successor.ID.String(), "state": source.State}
	dedupe, canonical, err := callback.SemanticDedupeKey(source.Adapter, 1, projection)
	if err != nil {
		return err
	}
	event := model.Event{ExecutionID: source.ID, OriginHostID: source.OriginHostID, Ordering: model.OrderingObservation,
		Kind: model.EventSuperseded, State: &source.State, Authority: source.Authority, Adapter: source.Adapter,
		ObservedAt: now, DedupeKey: dedupe, DedupeVersion: 1,
		Payload: map[string]any{"superseded_by": successor.ID.String(), "relation": "opencode_recovery", "reason": recovery.Kind, "attempt": recovery.Attempt}}
	_, _, err = j.appendEventTx(tx, event, canonical)
	return err
}
