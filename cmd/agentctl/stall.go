package main

import (
	"context"
	"fmt"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const (
	defaultStallThreshold     = 30 * time.Minute
	awaitDeadCheckGracePeriod = 5 * time.Second
)

func executionLastActivity(execution model.Execution) time.Time {
	last := execution.Observation.ObservedAt
	if execution.ProgressAt != nil && execution.ProgressAt.After(last) {
		last = *execution.ProgressAt
	}
	if last.IsZero() && execution.StartedAt != nil {
		last = *execution.StartedAt
	}
	if last.IsZero() {
		last = execution.UpdatedAt
	}
	if last.IsZero() {
		last = execution.CreatedAt
	}
	return last.UTC()
}

func executionQuietAge(execution model.Execution, now time.Time) time.Duration {
	last := executionLastActivity(execution)
	if last.IsZero() {
		return 0
	}
	age := now.Sub(last)
	if age < 0 {
		return 0
	}
	return age
}

func emitStallEvent(ctx context.Context, journal *store.Journal, execution model.Execution, stallAfter, quietAge time.Duration, now time.Time) (bool, error) {
	if execution.State.Terminal() || execution.NativeRecoveryParked() {
		return false, nil
	}
	lastActivity := executionLastActivity(execution)
	state := execution.State
	payload := map[string]any{
		"reason":              "stalled",
		"quiet_seconds":       int(quietAge.Seconds()),
		"stall_after_seconds": int(stallAfter.Seconds()),
		"last_activity_at":    lastActivity.Format(time.RFC3339Nano),
	}
	projection := map[string]any{
		"authority_scope":       string(execution.Authority),
		"execution_fingerprint": execution.ID.String(),
		"kind":                  string(model.EventStall),
		"reason":                "stalled",
		"last_activity_at":      lastActivity.Format(time.RFC3339Nano),
	}
	key, canonical, err := callback.SemanticDedupeKey(execution.Adapter, 1, projection)
	if err != nil {
		return false, err
	}
	event := model.Event{
		SchemaVersion: model.SchemaVersion,
		OriginHostID:  execution.OriginHostID,
		ExecutionID:   execution.ID,
		Ordering:      model.OrderingObservation,
		Kind:          model.EventStall,
		State:         &state,
		Authority:     execution.Authority,
		Adapter:       execution.Adapter,
		ObservedAt:    now.UTC(),
		DedupeKey:     key,
		DedupeVersion: 1,
		Payload:       payload,
	}
	_, deduped, err := journal.AppendEvent(ctx, event, canonical)
	if err != nil {
		return false, err
	}
	return !deduped, nil
}

func (a *app) checkAwaitLocalDead(ctx context.Context, c common, execution model.Execution, physical ids.ExecutionID, host ids.HostID) (bool, processProof, model.Execution) {
	if execution.Authority != model.AuthorityNative || execution.RemoteForwarded() || execution.NativeRecoveryParked() || execution.State.Terminal() {
		return false, processProof{}, execution
	}
	now := a.now()
	if runnerLeaseActive(execution, now) || executionQuietAge(execution, now) < awaitDeadCheckGracePeriod {
		return false, processProof{}, execution
	}
	if host == "" || execution.OriginHostID != host {
		return false, processProof{}, execution
	}
	identity, ok := recordedLaunch(execution)
	if !ok {
		return false, processProof{}, execution
	}
	proof := a.proveProcess(identity)
	if !proof.Gone {
		return false, proof, execution
	}
	// Re-open writable journal, re-read execution, and re-prove under the write
	// lock so a concurrent terminal write always wins over orphan detection.
	journal, problem := a.openWrite(c)
	if problem != nil {
		return true, proof, execution
	}
	defer journal.Close()
	latest, err := journal.GetExecution(ctx, physical)
	if err != nil || latest.State.Terminal() || latest.OriginHostID != host {
		if err == nil && latest.State.Terminal() {
			return false, proof, latest
		}
		return true, proof, execution
	}
	latestID, ok := recordedLaunch(latest)
	if !ok {
		return false, processProof{}, latest
	}
	freshProof := a.proveProcess(latestID)
	if !freshProof.Gone {
		return false, freshProof, latest
	}
	now = a.now().UTC()
	orphaned, err := commitOwnerLost(ctx, journal, latest, freshProof, observationAge(latest, now), now)
	if err != nil {
		return true, freshProof, latest
	}
	return true, freshProof, orphaned
}

func (a *app) emitAwaitStall(ctx context.Context, c common, execution model.Execution, stallAfter, quietAge time.Duration) {
	journal, problem := a.openWrite(c)
	if problem != nil {
		return
	}
	defer journal.Close()
	_, _ = emitStallEvent(ctx, journal, execution, stallAfter, quietAge, a.now().UTC())
}

func (a *app) awaitTimeoutError(ctx context.Context, c common, execution model.Execution, physical ids.ExecutionID, host ids.HostID, stallTimeout time.Duration, stallTimeoutSet bool) (*output.Error, model.Execution, bool) {
	if dead, proof, orphaned := a.checkAwaitLocalDead(ctx, c, execution, physical, host); dead {
		age := int(observationAge(orphaned, a.now()).Seconds())
		err := outcomeError(output.CodeExecutionUnknown, fmt.Sprintf("await deadline elapsed: execution process is dead (%s); marked orphaned", proof.Proof), orphaned).
			WithDetail("diagnostic_code", "execution_process_dead").
			WithDetail("process_proof", proof).
			WithDetail("observation_age_seconds", age)
		return err, orphaned, true
	}
	age := executionQuietAge(execution, a.now())
	threshold := defaultStallThreshold
	if stallTimeoutSet && stallTimeout > 0 {
		threshold = stallTimeout
	}
	if age >= threshold {
		a.emitAwaitStall(ctx, c, execution, threshold, age)
		err := outcomeError(output.CodeTimeout, fmt.Sprintf("await deadline elapsed: execution stalled (no progress for %s)", age.Round(time.Second)), execution).
			WithDetail("diagnostic_code", "execution_stalled").
			WithDetail("stalled", true).
			WithDetail("observation_age_seconds", int(age.Seconds())).
			WithDetail("stall_threshold_seconds", int(threshold.Seconds()))
		return err, execution, false
	}
	err := outcomeError(output.CodeTimeout, fmt.Sprintf("await deadline elapsed: execution still running (last progress %s ago)", age.Round(time.Second)), execution).
		WithDetail("diagnostic_code", "await_timeout_running").
		WithDetail("stalled", false).
		WithDetail("observation_age_seconds", int(age.Seconds()))
	return err, execution, false
}
