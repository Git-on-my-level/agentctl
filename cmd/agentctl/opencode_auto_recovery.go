package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const (
	openCodeRecoveryAdmissionBudget = time.Minute
	openCodeRecoveryMaxBackoff      = time.Hour
	openCodeRateLimitInstruction    = "Inspect the session history. If the task already finished, return its final answer. Otherwise reconcile any previous tool effects, then continue the task and return the required final answer."
	openCodeFinalAnswerInstruction  = "Your last turn ended without a final answer. Reply now with only your final answer in the required format."
	openCodeRecoveryClaimExpired    = "opencode_recovery_claim_expired"
)

var errOpenCodeRecoveryClaimExpired = fmt.Errorf("OpenCode recovery claim expired: %w", context.DeadlineExceeded)

func recoveryClaimContextError(ctx context.Context, claimDeadline time.Time) error {
	err := ctx.Err()
	if deadline, ok := ctx.Deadline(); err == context.DeadlineExceeded && ok && deadline.Equal(claimDeadline) {
		return errOpenCodeRecoveryClaimExpired
	}
	return err
}

func recoveryClaimLaunchExpired(ctx context.Context, claimDeadline time.Time, launchErr error, childStarted bool) bool {
	if claimDeadline.IsZero() || childStarted || !errors.Is(launchErr, context.DeadlineExceeded) {
		return false
	}
	// A shared execution/claim deadline can make the native adapter return
	// its normal launch timeout even if the pre-start hook identified expiry.
	return errors.Is(launchErr, errOpenCodeRecoveryClaimExpired) ||
		recoveryClaimContextError(ctx, claimDeadline) == errOpenCodeRecoveryClaimExpired
}

func expiredRecoveryBeforeLaunch(e model.Execution) bool {
	return e.State == model.StateCancelled && e.RetryOf != nil && e.Launch == nil && len(e.SourceBindings) == 0 &&
		e.SourceState != nil && *e.SourceState == openCodeRecoveryClaimExpired
}

// Let the native path return and reap the child before sleeping or admitting
// another turn. Any launch-scoped admission lease must be released here.
func (a *app) runNativeRecovering(ctx context.Context, renderer output.Renderer, c common, opts runOptions) *output.Error {
	var source model.Execution
	opts.scheduledRecovery = &source
	problem := a.runNativeOptions(ctx, renderer, c, nil, opts)
	if !source.ID.IsZero() {
		original := opts.originalReview
		if original == nil && opts.review && source.Delegation != nil && source.Delegation.Continuation == nil {
			original = &reviewInput{prompt: opts.preparedPrompt, requestSHA256: source.Delegation.RequestSHA256}
		}
		if recoveryProblem := a.runOpenCodeRecovery(ctx, c, source, original); recoveryProblem != nil {
			return recoveryProblem
		}
		if problem == nil && ctx.Err() != nil {
			return interruptedRunError(ctx.Err(), source)
		}
	}
	return problem
}

// planOpenCodeRecovery runs only for a reaped child and returns a schedule to
// commit atomically with the physical outcome. The second result selects the
// automatic path for a scheduled 429 or unknown review failure. Other
// eligible 429s park for recovery.
func (a *app) planOpenCodeRecovery(c common, journal *store.Journal, source model.Execution, result adapter.Result) (*model.OpenCodeRecovery, bool) {
	if source.ReviewLog != "" {
		if a.getenv("MULTICA_TASK_ID") != "" || c.contextFile != "" {
			return nil, false
		}
		if recovery := reviewRecovery(source, result, a.now().UTC()); recovery != nil && reviewRecoveryAttempt(journal, source, model.OpenCodeReview) == 1 {
			return recovery, true
		}
	}
	if source.Authority != model.AuthorityNative || source.Adapter != "opencode" || result.State != adapter.StateFailed ||
		source.Delegation == nil || source.Delegation.NativePlan == nil || !verifiedOpenCodeExecution(source) ||
		nativeSessionID(source) == "" || c.contextFile != "" || a.getenv("MULTICA_TASK_ID") != "" {
		return nil, false
	}
	kind := model.OpenCodeRateLimit
	if !openCodeCapacityFailure(result) {
		if stringData(result.Data, "diagnostic_code") != "empty_terminal_result" {
			return nil, false
		}
		kind = model.OpenCodeFinalAnswer
	}
	plan := source.Delegation.NativePlan
	if _, err := adapter.FailedContinuationArgv(source.Adapter, plan.Recipe(), plan.PromptDelivery, nativeSessionID(source)); err != nil {
		return nil, false
	}
	if !a.openCodeRecoveryEnabled(c, kind) {
		return nil, false
	}
	autoCapacity := kind == model.OpenCodeRateLimit
	attempt := 1
	if source.ReviewLog != "" {
		attempt = reviewRecoveryAttempt(journal, source, kind)
		if attempt == 0 {
			return nil, false
		}
	} else {
		all, err := journal.ListExecutions(context.Background(), false)
		if err != nil {
			return nil, false // preserve explicit parking when the lineage cannot be checked
		}
		root := continuationRoot(all, source)
		lineage := continuationSuccessors(all, root)
		for _, previous := range all {
			if previous.ID == root {
				lineage = append(lineage, previous)
				break
			}
		}
		admitted := make(map[ids.ExecutionID]ids.ExecutionID)
		for _, successor := range lineage {
			if successor.RetryOf != nil {
				admitted[*successor.RetryOf] = successor.ID
			}
		}
		for _, previous := range lineage {
			r := previous.OpenCodeRecovery
			if r == nil || r.Kind != kind || nativeSessionID(previous) != nativeSessionID(source) {
				continue
			}
			if autoCapacity && (previous.SupersededBy == nil || admitted[previous.ID] != *previous.SupersededBy) {
				continue
			}
			attempt++
		}
	}
	now := a.now().UTC()
	notBefore := now
	if autoCapacity {
		if attempt > model.OpenCodeRetryLimit {
			return nil, false
		}
		retryAfter, _ := nativeMetadataInt(result.Data["retry_after_ms"])
		retryAfter = openCodeRetryFloorMS(retryAfter, source.RateLimit, now)
		// A longer provider embargo is outside this short quota recovery
		// path. Never schedule an earlier retry by truncating the embargo.
		if retryAfter > openCodeRecoveryMaxBackoff.Milliseconds() {
			return nil, false
		}
		delay := a.openCodeRecoveryDelay
		if delay == nil {
			delay = func(attempt int, retryAfterMS int64) time.Duration {
				return openCodeBackoff(attempt, retryAfterMS, rand.N)
			}
		}
		wait := delay(attempt, retryAfter)
		if wait > openCodeRecoveryMaxBackoff {
			return nil, false
		}
		notBefore = now.Add(wait)
	} else if attempt > 1 {
		return nil, false
	}
	expires := notBefore.Add(openCodeRecoveryAdmissionBudget)
	if source.DeadlineAt != nil && source.DeadlineAt.Before(expires) {
		expires = *source.DeadlineAt
	}
	if !expires.After(notBefore) {
		return nil, false
	}
	return &model.OpenCodeRecovery{Kind: kind, Attempt: attempt, NotBefore: notBefore, ExpiresAt: expires}, autoCapacity
}

// A fresh review retry can change sessions. Follow only automatic edges,
// including continuations that reused the session, to enforce the shared cap.
func reviewRecoveryAttempt(journal *store.Journal, source model.Execution, kind model.OpenCodeRecoveryKind) int {
	attempt := 1
	for hops := 0; source.RetryOf != nil; hops++ {
		if hops >= model.OpenCodeRecoveryChainLimit-1 {
			return 0
		}
		parent, err := journal.GetExecution(context.Background(), *source.RetryOf)
		if err != nil || parent.OpenCodeRecovery == nil || parent.SupersededBy == nil || *parent.SupersededBy != source.ID {
			return 0
		}
		if parent.OpenCodeRecovery.Kind == kind {
			attempt++
		}
		source = parent
	}
	return attempt
}

func openCodeRetryFloorMS(terminalRetryAfter int64, retry *model.NativeRateLimit, now time.Time) int64 {
	if retry == nil {
		return terminalRetryAfter
	}
	floor := max(terminalRetryAfter, retry.RetryAfterMS)
	if retry.NextRetryAt != nil && retry.NextRetryAt.After(now) {
		remaining := retry.NextRetryAt.Sub(now)
		millis := remaining.Milliseconds()
		if remaining%time.Millisecond != 0 {
			millis++
		}
		floor = max(floor, millis)
	}
	return floor
}

func openCodeCapacityFailure(result adapter.Result) bool {
	status, _ := nativeMetadataInt(result.Data["http_status"])
	return result.State == adapter.StateFailed && status == 429 &&
		stringData(result.Data, "failure_category") == "capacity" &&
		!localCompletionDiagnostic(stringData(result.Data, "diagnostic_code"))
}

func openCodeBackoff(attempt int, retryAfterMS int64, jitter func(time.Duration) time.Duration) time.Duration {
	base := max(time.Minute, time.Duration(retryAfterMS)*time.Millisecond)
	return base*(1<<(attempt-1)) + jitter(base)
}

func (a *app) openCodeRecoveryEnabled(c common, kind model.OpenCodeRecoveryKind) bool {
	_, profile, problem := a.resolveProfile(c)
	if problem != nil {
		return false
	}
	if profile.Delegation == nil {
		return true
	}
	flag := profile.Delegation.OpenCodeRateLimitRetry
	if kind == model.OpenCodeFinalAnswer {
		flag = profile.Delegation.OpenCodeFinalAnswerFollowup
	}
	return flag == nil || *flag
}

func (a *app) runOpenCodeRecovery(ctx context.Context, c common, source model.Execution, original *reviewInput) *output.Error {
	schedule := source.OpenCodeRecovery
	if source.DeadlineAt != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, *source.DeadlineAt)
		defer cancel()
	}
	diagnostic := ""
	defer func() { a.closeOpenCodeRecovery(c, source.ID, diagnostic) }()
	if !a.waitOpenCodeRecovery(ctx, c, source) {
		return nil
	}
	if schedule.Kind == model.OpenCodeReview {
		if original == nil || original.prompt == nil {
			return nil
		}
	} else if !a.openCodeRecoveryEnabled(c, schedule.Kind) {
		return nil
	}
	if !a.claimOpenCodeRecovery(ctx, c, source.ID) {
		return nil
	}
	launched := false
	var problem *output.Error
	if schedule.Kind == model.OpenCodeReview {
		problem = a.retryReview(ctx, c, source, original, &launched)
	} else {
		key := "agentctl-final-answer/" + source.ID.String()
		instruction := openCodeFinalAnswerInstruction
		if schedule.Kind == model.OpenCodeRateLimit {
			key = fmt.Sprintf("agentctl-rate-limit/%s/%d", source.ID, schedule.Attempt)
			instruction = openCodeRateLimitInstruction
		}
		bytes := []byte(instruction)
		prompt := &promptPayload{Bytes: bytes, Digest: sha256Digest(bytes), Source: "opencode_recovery"}
		opts := delegateOptions{authority: "native", continuationMode: "native", automaticRecovery: true,
			originalReview: original, recoveryLaunched: &launched}
		problem = a.continuePrepared(ctx, output.Renderer{Mode: output.JSON, Writer: io.Discard}, c, source.ID, key, opts, prompt, nil)
	}
	if problem == nil {
		return nil
	}
	if !launched {
		diagnostic = openCodeRecoveryLaunchDiagnostic(problem)
		return nil
	}
	if problem.Code != output.CodeTimeout {
		return nil
	}
	// Each automatic edge prepends its source to the timed-out successor's
	// lineage. The outermost source is the caller's logical execution.
	chain, _ := problem.Details["recovery_chain"].([]ids.ExecutionID)
	if len(chain) == 0 {
		if id, ok := problem.Details["execution_id"].(string); ok {
			chain = []ids.ExecutionID{ids.ExecutionID(id)}
		}
	}
	return problem.WithDetail("execution_id", source.ID.String()).
		WithDetail("recovery_chain", append([]ids.ExecutionID{source.ID}, chain...))
}

func openCodeRecoveryLaunchDiagnostic(problem *output.Error) string {
	if problem.Details["diagnostic_code"] == "continue_opencode_session_unverified" {
		return model.OpenCodeRecoverySessionUnverified
	}
	switch problem.Code {
	case output.CodeTimeout:
		return model.OpenCodeRecoveryLaunchTimeout
	case output.CodeExecutionCancelled:
		return model.OpenCodeRecoveryLaunchCancelled
	default:
		return model.OpenCodeRecoveryLaunchFailed
	}
}

func (a *app) waitOpenCodeRecovery(ctx context.Context, c common, source model.Execution) bool {
	ctx, cancel := context.WithDeadline(ctx, source.OpenCodeRecovery.ExpiresAt)
	defer cancel()
	for {
		remaining := source.OpenCodeRecovery.NotBefore.Sub(a.now())
		if remaining <= 0 {
			return ctx.Err() == nil
		}
		timer := time.NewTimer(min(remaining, time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		journal, problem := a.openReadContext(ctx, c)
		if problem != nil {
			if problem.Retryable && ctx.Err() == nil {
				continue
			}
			return false
		}
		current, err := journal.GetExecution(ctx, source.ID)
		journal.Close()
		if err != nil || !current.OpenCodeRecoveryPending(a.now()) {
			return false
		}
	}
}

func (a *app) claimOpenCodeRecovery(ctx context.Context, c common, id ids.ExecutionID) bool {
	journal, current, problem := a.openExecutionWrite(ctx, c, id)
	if problem != nil {
		return false
	}
	defer journal.Close()
	r := current.OpenCodeRecovery
	now := a.now().UTC()
	if !current.OpenCodeRecoveryPending(now) || r.Claimed || now.Before(r.NotBefore) {
		return false
	}
	r.Claimed = true
	r.ExpiresAt = now.Add(openCodeRecoveryAdmissionBudget)
	if current.DeadlineAt != nil && current.DeadlineAt.Before(r.ExpiresAt) {
		r.ExpiresAt = *current.DeadlineAt
	}
	current.UpdatedAt = now
	_, err := journal.UpdateExecution(ctx, current, current.Revision)
	return err == nil
}

func (a *app) closeOpenCodeRecovery(c common, id ids.ExecutionID, diagnostic string) {
	// Expiry is the fallback when cleanup cannot reach the journal.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	journal, current, problem := a.openExecutionWrite(ctx, c, id)
	if problem != nil {
		return
	}
	defer journal.Close()
	now := a.now().UTC()
	if r := current.OpenCodeRecovery; diagnostic != "" && r != nil && r.Claimed && !r.Closed {
		// Keep the refusal on the claimed turn even when the admission expired
		// or a successor was journaled before the native launch failed.
		r.Closed, r.Diagnostic = true, diagnostic
		current.UpdatedAt = now
		_, _ = journal.UpdateExecution(ctx, current, current.Revision)
		return
	}
	_, _ = stopOpenCodeRecovery(ctx, journal, current, now)
}

func stopOpenCodeRecovery(ctx context.Context, journal *store.Journal, current model.Execution, now time.Time) (model.Execution, error) {
	if !current.OpenCodeRecoveryPending(now) {
		return current, nil
	}
	current.OpenCodeRecovery.Closed = true
	current.UpdatedAt = now
	return journal.UpdateExecution(ctx, current, current.Revision)
}

// followOpenCodeRecovery follows only owner-admitted edges, never a manual or
// child-collection continuation. Readers retain the original logical ID;
// outcome reads and acknowledgements target the physical terminal turn.
func (a *app) followOpenCodeRecovery(ctx context.Context, journal *store.Journal, original model.Execution) (model.Execution, ids.ExecutionID, error) {
	if original.OpenCodeRecovery == nil {
		return original, original.ID, nil
	}
	active := original
	chain := []ids.ExecutionID{original.ID}
	var prelaunchFailure *model.OpenCodeRecovery
	for active.OpenCodeRecovery != nil && active.SupersededBy != nil {
		next, err := journal.GetExecution(ctx, *active.SupersededBy)
		if err != nil {
			return model.Execution{}, "", err
		}
		if next.RetryOf == nil || *next.RetryOf != active.ID {
			break
		}
		if len(chain) >= model.OpenCodeRecoveryChainLimit {
			return model.Execution{}, "", fmt.Errorf("%w: OpenCode recovery chain exceeds its turn limit", store.ErrCorrupt)
		}
		if active.OpenCodeRecovery.Diagnostic != "" {
			prelaunchFailure = active.OpenCodeRecovery
		}
		active = next
		chain = append(chain, active.ID)
	}
	physical := active.ID
	if active.OpenCodeRecovery == nil && active.State.Terminal() {
		active.OpenCodeRecovery = prelaunchFailure
	}
	if active.RetryOf != nil && active.State == model.StateStarting && len(active.SourceBindings) == 0 && active.OwnerLaunch != nil {
		if active.Admission == nil {
			owner := active.OwnerLaunch
			if a.proveProcess(processIdentity{PID: owner.PID, StartedAt: owner.StartedAt, StartTicks: owner.StartTicks,
				PIDNamespaceIno: owner.PIDNamespaceIno, ProcfsPIDNamespaceIno: owner.ProcfsPIDNamespaceIno}).Gone {
				active.Liveness = model.LivenessUnreachable
			}
		} else if launch, ok := recordedLaunch(active); ok && a.proveProcess(launch).Gone {
			active.Liveness = model.LivenessUnreachable
		}
	}
	if active.OpenCodeRecoveryPending(a.now()) {
		state := "opencode_recovery_pending"
		active.State, active.Liveness = model.StateWaiting, model.LivenessUnknown
		active.TerminalAt, active.SourceState = nil, &state
		active.Observation.FreshForSeconds = nil
	}
	active.ID, active.Delegation = original.ID, original.Delegation
	if !active.ProviderQueued() {
		active.DeadlineAt = original.DeadlineAt
	}
	active.Supersedes, active.SupersededBy, active.RetryOf = original.Supersedes, original.SupersededBy, original.RetryOf
	active.RecoveryChain = chain
	return active, physical, nil
}

func withRecoveryChain(problem *output.Error, execution model.Execution) *output.Error {
	if execution.ReviewLog != "" && problem.Details["review_log"] == nil {
		problem.WithDetail("review_log", execution.ReviewLog)
	}
	if len(execution.RecoveryChain) != 0 {
		problem.WithDetail("recovery_chain", execution.RecoveryChain)
	}
	return problem
}

func collectionIDs(execution model.Execution, physical ids.ExecutionID) []ids.ExecutionID {
	if len(execution.RecoveryChain) > 1 && !execution.RemoteForwarded() {
		return execution.RecoveryChain
	}
	return []ids.ExecutionID{physical}
}

func parkedOpenCodeRateLimitFailure(e model.Execution) *nativeFailureView {
	if e.Adapter != "opencode" || !e.NativeRecoveryParked() || *e.SourceState != "paused_capacity" {
		return nil
	}
	return &nativeFailureView{Code: "provider_capacity", Kind: "capacity", Category: "capacity",
		Message: failureMessageOpenCodeRateLimit, Retryable: true}
}
