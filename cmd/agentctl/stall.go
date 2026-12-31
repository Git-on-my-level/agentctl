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

// executionLastProgress returns the last meaningful progress timestamp for
// stall detection. Runner lease heartbeats and unchanged status polls refresh
// Observation.ObservedAt without advancing ProgressAt, so ProgressAt takes
// precedence whenever recorded.
func executionLastProgress(execution model.Execution) time.Time {
	if execution.ProgressAt != nil && !execution.ProgressAt.IsZero() {
		return execution.ProgressAt.UTC()
	}
	if execution.StartedAt != nil && !execution.StartedAt.IsZero() {
		return execution.StartedAt.UTC()
	}
	if !execution.Observation.ObservedAt.IsZero() {
		return execution.Observation.ObservedAt.UTC()
	}
	if !execution.UpdatedAt.IsZero() {
		return execution.UpdatedAt.UTC()
	}
	return execution.CreatedAt.UTC()
}

func executionQuietAge(execution model.Execution, now time.Time) time.Duration {
	last := executionLastProgress(execution)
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
	lastActivity := executionLastProgress(execution)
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
	if runnerLeaseActive(execution, now) || observationAge(execution, now) < awaitDeadCheckGracePeriod {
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
	// Re-open writable journal, re-read execution, and recheck all orphan
	// eligibility predicates under the write lock so a concurrent terminal
	// write, recovery pause, or lease renewal always wins over orphan detection.
	journal, problem := a.openWrite(c)
	if problem != nil {
		return false, processProof{}, execution
	}
	defer journal.Close()
	latest, err := journal.GetExecution(ctx, physical)
	if err != nil {
		return false, processProof{}, execution
	}
	now = a.now().UTC()
	if latest.Authority != model.AuthorityNative || latest.RemoteForwarded() || latest.NativeRecoveryParked() || latest.State.Terminal() || runnerLeaseActive(latest, now) || latest.OriginHostID != host {
		return false, processProof{}, latest
	}
	latestID, ok := recordedLaunch(latest)
	if !ok {
		return false, processProof{}, latest
	}
	freshProof := a.proveProcess(latestID)
	if !freshProof.Gone {
		return false, freshProof, latest
	}
	orphaned, err := commitOwnerLost(ctx, journal, latest, freshProof, observationAge(latest, now), now)
	if err != nil {
		return false, freshProof, latest
	}
	return true, freshProof, orphaned
}

func (a *app) emitAwaitStall(ctx context.Context, c common, execution model.Execution, stallAfter, _ time.Duration) {
	journal, problem := a.openWrite(c)
	if problem != nil {
		return
	}
	defer journal.Close()
	latest, err := journal.GetExecution(ctx, execution.ID)
	if err != nil {
		return
	}
	now := a.now().UTC()
	freshAge := executionQuietAge(latest, now)
	if latest.State.Terminal() || latest.NativeRecoveryParked() || freshAge < stallAfter {
		return
	}
	_, _ = emitStallEvent(ctx, journal, latest, stallAfter, freshAge, now)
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
	if execution.ProviderQueued() && execution.Admission.HostLoad != nil {
		h := execution.Admission.HostLoad
		message := fmt.Sprintf("await deadline elapsed while queued for host load (load5 %g, waiting for load5 below %g, polling every %d ms)", h.Load5, h.ReleaseBelow, h.PollIntervalMS)
		return outcomeError(output.CodeTimeout, message, execution).WithDetail("diagnostic_code", "admission_wait").WithDetail("stalled", false), execution, false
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
