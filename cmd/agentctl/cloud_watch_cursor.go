package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const (
	// correlationCursorAgent marks a watch read from the Cloud Agents API
	// for the agent this execution created.
	correlationCursorAgent = "cursor_agent_api"
	// baselineNotApplicable: cursor-cloud reads run state from the API, not
	// Git refs.
	baselineNotApplicable = "not_applicable"
	// cursorSnapshotTimeout bounds one snapshot helper.
	cursorSnapshotTimeout = 60 * time.Second
	cursorSnapshotLimit   = 64 << 10
)

// cursorSnapshot is one API reading of an agent's run.
type cursorSnapshot struct {
	AgentStatus string
	RunID       string
	RunStatus   string
	URL         string
	Branch      string
	PRURL       string
}

// cursorSnapshotFunc reads one snapshot through argv. Tests replace it.
type cursorSnapshotFunc func(ctx context.Context, argv []string, dir string) (cursorSnapshot, *cursorcloud.Event, error)

// runCursorSnapshot runs the account launcher's snapshot helper. A non-nil
// event is an API refusal the helper reported.
func runCursorSnapshot(ctx context.Context, argv []string, dir string) (cursorSnapshot, *cursorcloud.Event, error) {
	if len(argv) == 0 {
		return cursorSnapshot{}, nil, fmt.Errorf("snapshot helper requires argv")
	}
	ctx, cancel := context.WithTimeout(ctx, cursorSnapshotTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, adapter.CursorCloudExecutable(argv[0]), argv[1:]...)
	command.Dir = dir
	command.Env = append(adapter.WithoutCallerDeclaration(os.Environ()), adapter.CursorCloudEnv()...)
	command.WaitDelay = time.Second
	var stdout bytes.Buffer
	command.Stdout = &limitedBuffer{buffer: &stdout, limit: cursorSnapshotLimit}
	runErr := command.Run()
	var snapshot cursorSnapshot
	var failure *cursorcloud.Event
	found := false
	for line := range bytes.SplitSeq(bytes.TrimSpace(stdout.Bytes()), []byte("\n")) {
		var event cursorcloud.Event
		if json.Unmarshal(bytes.TrimSpace(line), &event) != nil {
			continue
		}
		switch event.Type {
		case "snapshot":
			found = true
			snapshot = cursorSnapshot{AgentStatus: cursorcloud.SafeStatus(event.AgentStatus), RunStatus: cursorcloud.SafeStatus(event.Status), URL: event.URL}
			if cursorcloud.ValidRunID(event.RunID) {
				snapshot.RunID = event.RunID
			}
			for _, branch := range event.Branches {
				if cursorcloud.SafeBranch(branch.Branch) != "" {
					snapshot.Branch = branch.Branch
					if strings.HasPrefix(branch.PRURL, "https://") {
						snapshot.PRURL = branch.PRURL
					}
					break
				}
			}
		case "error":
			copied := event
			failure = &copied
		}
	}
	if found {
		return snapshot, nil, nil
	}
	if failure == nil && command.ProcessState != nil && command.ProcessState.ExitCode() == cursorcloud.ExitAuthRequired {
		// The account launcher exits 78 without its key file.
		failure = &cursorcloud.Event{Type: "error", DiagnosticCode: cursorcloud.DiagnosticAuthRequired, Message: "launcher has no API key"}
	}
	if failure != nil {
		return snapshot, failure, nil
	}
	if runErr == nil {
		runErr = fmt.Errorf("snapshot helper printed no snapshot")
	}
	return snapshot, nil, runErr
}

type limitedBuffer struct {
	buffer *bytes.Buffer
	limit  int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buffer.Len(); room > 0 {
		b.buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// awaitWatchCursorCloud follows a cursor-cloud agent's run through the
// Cloud Agents API with the execution's own launcher, so the watch reads the
// account that owns the agent. It reads; it never cancels or prompts.
func (a *app) awaitWatchCursorCloud(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, opts remoteWatchOptions) int {
	id := execution.ID
	execution, agentID, problem := a.awaitCursorAgent(ctx, c, id)
	if problem != nil {
		return a.fail(renderer, problem)
	}
	plan := execution.Delegation.NativePlan
	runID := ""
	result := remoteWatchResult{ExecutionID: id.String(), Until: opts.until, SessionID: agentID, BaselineStatus: baselineNotApplicable, Correlation: correlationCursorAgent, Events: []remoteWatchEvent{}}
	if receipt := execution.CloudReceipt; receipt != nil {
		result.SessionURL, result.Repo, runID = receipt.SessionURL, receipt.Repo, receipt.RunID
	} else if plan.Cloud != nil {
		result.Repo = plan.Cloud.Repo
	}
	// Without this turn's run ID, the agent's latest run may be an earlier
	// turn's: an ended turn that never recorded one has nothing to watch.
	if runID == "" && execution.State.Terminal() {
		return a.fail(renderer, cursorRunUnrecordedError(execution, result))
	}
	argv := adapter.CursorCloudSnapshotArgv(plan.Recipe()[0], agentID, runID)
	dir := ""
	if execution.CWD != nil {
		if info, err := os.Stat(*execution.CWD); err == nil && info.IsDir() {
			dir = *execution.CWD
		}
	}
	read := a.cursorSnapshot
	if read == nil {
		read = runCursorSnapshot
	}
	snapshot := read
	if runID == "" {
		snapshot = a.pinCursorRun(c, id, read, plan.Recipe()[0], agentID)
	}
	started := time.Now()
	failure := watchCursorRun(ctx, snapshot, argv, dir, opts, &result)
	result.ElapsedSeconds = int64(time.Since(started).Seconds())
	if ctx.Err() != nil {
		return a.fail(renderer, output.Wrap(output.CodeExecutionCancelled, "remote watch cancelled", false, ctx.Err()).WithDetail("execution_id", id.String()))
	}
	if failure != nil {
		return a.fail(renderer, cursorWatchFailure(execution, *failure, result))
	}
	actions := cursorWatchActions(execution, result)
	if result.WatchState == watchStallTimeout {
		message := "the cursor agent pushed no branch within --first-push-timeout"
		if result.StallReason == "no_progress" {
			message = "the Cloud Agents API returned no run status within --stall-timeout"
		}
		return a.fail(renderer, output.NewError(output.CodeTimeout, message, true).WithDetail("execution_id", id.String()).WithDetail("diagnostic_code", "cloud_watch_stall_timeout").WithDetail("watch", result).WithActions(actions...))
	}
	fields := []output.Field{{Name: "watch_state", Value: result.WatchState}, {Name: "run_status", Value: result.RunStatus}, {Name: "branch", Value: result.Branch}}
	if result.PRURL != "" {
		fields = append(fields, output.Field{Name: "pr_url", Value: result.PRURL})
	}
	if err := renderer.Success(output.Success{Result: result, NextActions: actions, Lines: []output.Line{{Lead: id.String(), Fields: fields}}}); err != nil {
		return a.fail(renderer, output.Wrap(output.CodeInternal, "write remote watch", false, err))
	}
	if (result.WatchState == watchDone || result.WatchState == watchBlocked) && execution.State.Terminal() {
		if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, execution.ID, store.AcknowledgementAwait); problem != nil {
			_, _ = fmt.Fprintln(a.stderr, "agentctl: terminal state delivered but acknowledgement failed:", problem)
		}
	}
	return 0
}

// watchCursorRun polls snapshots until the --until condition. An active run
// is progress: --stall-timeout trips only when no snapshot succeeds for that
// long, and --first-push-timeout applies only to --until first-push.
func watchCursorRun(ctx context.Context, snapshot cursorSnapshotFunc, argv []string, dir string, opts remoteWatchOptions, result *remoteWatchResult) *cursorcloud.Event {
	stallDeadline := time.Now().Add(opts.stallTimeout)
	firstPushDeadline := time.Now().Add(opts.firstPushTimeout)
	var initial *cursorSnapshot
	lastBranch, lastPR := "", ""
	for {
		deadline := stallDeadline
		if opts.until == "first-push" && firstPushDeadline.Before(deadline) {
			deadline = firstPushDeadline
		}
		pollCtx, cancel := context.WithDeadline(ctx, deadline)
		current, failure, err := snapshot(pollCtx, argv, dir)
		cancel()
		result.Polls++
		if ctx.Err() != nil {
			return nil
		}
		now := time.Now()
		switch {
		case failure != nil && failure.DiagnosticCode != cursorcloud.DiagnosticUpstreamError && failure.DiagnosticCode != cursorcloud.DiagnosticRateLimited:
			return failure
		case failure != nil || err != nil:
			result.RemoteErrors++
		case now.After(deadline):
			// A result at or after the deadline is ignored.
		default:
			stallDeadline = now.Add(opts.stallTimeout)
			result.RunID, result.RunStatus, result.AgentStatus = current.RunID, current.RunStatus, current.AgentStatus
			if strings.HasPrefix(current.URL, "https://") {
				result.SessionURL = current.URL
			}
			state := ""
			switch {
			case current.RunStatus == cursorcloud.RunFinished:
				state = watchDone
			case cursorcloud.RunTerminal(current.RunStatus):
				state = watchBlocked
			case current.Branch != "" && lastBranch == "":
				state = watchFirstPush
			case current.Branch != lastBranch || current.PRURL != lastPR:
				state = watchCommitUpdate
			}
			changed := initial != nil && (current.Branch != initial.Branch || current.PRURL != initial.PRURL)
			if initial == nil {
				copied := current
				initial = &copied
			}
			lastBranch, lastPR = current.Branch, current.PRURL
			if current.Branch != "" {
				result.Branch, result.PRURL = current.Branch, current.PRURL
			}
			if state != "" {
				result.WatchState = state
				if len(result.Events) == maxWatchEvents {
					result.Events = append(result.Events[:0], result.Events[1:]...)
				}
				result.Events = append(result.Events, remoteWatchEvent{WatchState: state, Branch: current.Branch, RunStatus: current.RunStatus, PRURL: current.PRURL, ObservedAt: now.UTC()})
			}
			terminal := state == watchDone || state == watchBlocked
			switch {
			case terminal:
				return nil
			case opts.until == "first-push" && current.Branch != "":
				result.WatchState = firstNonEmptyString(result.WatchState, watchFirstPush)
				return nil
			case opts.until == "update" && changed:
				result.WatchState = firstNonEmptyString(state, watchCommitUpdate)
				return nil
			}
		}
		end := stallDeadline
		if opts.until == "first-push" && firstPushDeadline.Before(end) {
			end = firstPushDeadline
		}
		remaining := time.Until(end)
		if remaining <= 0 {
			result.WatchState, result.StallReason = watchStallTimeout, "no_progress"
			if opts.until == "first-push" && !firstPushDeadline.After(time.Now()) {
				result.StallReason = "no_first_push"
			}
			return nil
		}
		timer := time.NewTimer(min(opts.pollInterval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// pinCursorRun guards a watch on a turn that is still running with no run ID
// in its receipt. A continuation journals the reused agent before its
// follow-up POST lands, so the agent's latest run can still be the previous,
// ended one. Until the journal names this turn's run, a terminal snapshot
// carries no run status; afterwards snapshots read the pinned run. A turn that
// ends without naming one fails the watch with cursor_cloud_run_unrecorded.
func (a *app) pinCursorRun(c common, id ids.ExecutionID, read cursorSnapshotFunc, executable, agentID string) cursorSnapshotFunc {
	var pinned []string
	return func(ctx context.Context, argv []string, dir string) (cursorSnapshot, *cursorcloud.Event, error) {
		if pinned == nil {
			if journal, problem := a.openReadContext(ctx, c); problem == nil {
				execution, err := journal.GetExecution(ctx, id)
				_ = journal.Close()
				if err == nil {
					if receipt := execution.CloudReceipt; receipt != nil && cursorcloud.ValidRunID(receipt.RunID) {
						pinned = adapter.CursorCloudSnapshotArgv(executable, agentID, receipt.RunID)
					} else if execution.State.Terminal() {
						return cursorSnapshot{}, &cursorcloud.Event{Type: "error", DiagnosticCode: diagnosticCursorRunUnrecorded}, nil
					}
				}
			}
		}
		if pinned != nil {
			argv = pinned
		}
		current, failure, err := read(ctx, argv, dir)
		if pinned == nil && failure == nil && err == nil && cursorcloud.RunTerminal(current.RunStatus) {
			// The branch and PR belong to the agent; the run's status may not.
			current.RunID, current.RunStatus = "", ""
			return current, nil, nil
		}
		return current, failure, err
	}
}

// awaitCursorAgent waits until the execution names its agent: the receipt
// of an ended run, or the agent ID journaled while the run works.
func (a *app) awaitCursorAgent(ctx context.Context, c common, id ids.ExecutionID) (model.Execution, string, *output.Error) {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		journal, problem := a.openReadContext(ctx, c)
		if problem != nil {
			return model.Execution{}, "", problem
		}
		execution, err := journal.GetExecution(ctx, id)
		_ = journal.Close()
		if err != nil {
			return model.Execution{}, "", mapStoreError("read awaited execution", err)
		}
		if execution.RemoteForwarded() || execution.Delegation == nil || execution.Delegation.NativePlan == nil || len(execution.Delegation.NativePlan.Recipe()) == 0 {
			return execution, "", output.NewError(output.CodeCapabilityUnavailable, "--watch-remote needs a local delegated cursor-cloud execution with its launch recipe; watch an SSH-forwarded run on its host", false).WithDetail("execution_id", id.String()).WithDetail("diagnostic_code", "watch_remote_unavailable")
		}
		agentID := nativeSessionID(execution)
		if execution.CloudReceipt != nil {
			agentID = execution.CloudReceipt.SessionID
		}
		if cursorcloud.ValidAgentID(agentID) {
			return execution, agentID, nil
		}
		if execution.State.Terminal() {
			return execution, "", outcomeError(output.CodeExecutionFailed, "cursor-cloud launch ended without creating an agent", execution)
		}
		if time.Now().After(deadline) {
			return execution, "", outcomeError(output.CodeTimeout, "cursor-cloud launch has not created an agent", execution)
		}
		select {
		case <-ctx.Done():
			return execution, "", output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", id.String())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// cursorWatchFailure reports an API refusal; an auth failure carries the
// launcher-scoped key replacement guidance.
// diagnosticCursorRunUnrecorded: the turn ended without a run of its own (a
// follow-up refused or cancelled before Cursor created one).
const diagnosticCursorRunUnrecorded = "cursor_cloud_run_unrecorded"

func cursorRunUnrecordedError(execution model.Execution, result remoteWatchResult) *output.Error {
	return output.NewError(output.CodeInvalidState, "this turn ended without recording a run on the cursor agent, so there is no run of its own to watch; the agent's latest run may belong to another turn", false).
		WithDetail("execution_id", execution.ID.String()).WithDetail("diagnostic_code", diagnosticCursorRunUnrecorded).WithDetail("watch", result).
		WithActions(output.NextAction{Label: "Inspect the execution", Argv: []string{"agentctl", "status", execution.ID.String()}, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
}

func cursorWatchFailure(execution model.Execution, failure cursorcloud.Event, result remoteWatchResult) *output.Error {
	if failure.DiagnosticCode == diagnosticCursorRunUnrecorded {
		return cursorRunUnrecordedError(execution, result)
	}
	if failure.DiagnosticCode == cursorcloud.DiagnosticAuthRequired {
		if target, ok := cloudAuthTargetFor(cloudauth.CursorCloud, execution.Delegation); ok {
			guidance := cloudauth.RefreshGuidance(target.harness, target.executable)
			return cloudAuthRequiredError(target, cloudauth.Check{Status: cloudauth.StatusAuthRequired, Reason: cloudauth.ReasonInvalidAPIKey}, guidance).WithDetail("execution_id", execution.ID.String()).WithDetail("watch", result)
		}
	}
	code := output.CodeDependencyUnavailable
	if failure.DiagnosticCode == cursorcloud.DiagnosticAgentUnavailable {
		code = output.CodeNotFound
	}
	message := "the Cloud Agents API refused the watch"
	if failure.Message != "" {
		message += ": " + failure.Message
	}
	return output.NewError(code, message, false).WithDetail("execution_id", execution.ID.String()).WithDetail("diagnostic_code", failure.DiagnosticCode).WithDetail("watch", result)
}

func cursorWatchActions(execution model.Execution, result remoteWatchResult) []output.NextAction {
	id := execution.ID.String()
	follow := output.NextAction{Label: "Send the cursor agent a follow-up run", Argv: []string{"agentctl", "continue", id, "--request-key", "<key>", "--prompt-file", "<path>"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"choose a new request key for this turn", "the agent's run has ended"}}
	rewatch := output.NextAction{Label: "Keep watching until the run ends", Argv: []string{"agentctl", "await", id, "--watch-remote", "--until", "done"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}
	collect := output.NextAction{Label: "Collect the run's final reply", Argv: []string{"agentctl", "await", id, "--content"}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}}
	switch result.WatchState {
	case watchDone:
		return []output.NextAction{collect, follow}
	case watchBlocked:
		return []output.NextAction{follow, {Label: "Inspect the execution", Argv: []string{"agentctl", "status", id}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}}
	case watchStallTimeout:
		return []output.NextAction{{Label: "Inspect the execution", Argv: []string{"agentctl", "status", id}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}, rewatch}
	default:
		return []output.NextAction{rewatch, {Label: "Cancel the cursor agent's run", Argv: []string{"agentctl", "cancel", id}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"the run is no longer wanted"}}}
	}
}
