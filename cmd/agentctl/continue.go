package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// A follow-up launches the frozen delegated recipe with native resume by
// default, or an explicit fresh session carrying the prior answer. Both modes
// share admission, idempotency and lineage; native CLIs own their conversations.

const continueUsage = "usage: agentctl continue <execution-id> --request-key key (--prompt-file path|--prompt-stdin) [--mode native|carry_forward] [--plan] [--detach] [--wait [--content] [--require-result-source source] [--min-result-bytes n]] [--timeout duration] [--label name ...]"

// admissionRefusedSource marks an execution journaled only to close a
// check-then-launch race. Nothing native was started, so its request key
// must remain reusable.
const admissionRefusedSource = "admission_refused"

func refusedAdmission(execution model.Execution) bool {
	return execution.State == model.StateCancelled && execution.SourceState != nil && *execution.SourceState == admissionRefusedSource
}

func parseContinue(args []string) (string, string, delegateOptions, *output.Error) {
	opts := delegateOptions{authority: "native", continuationMode: "native"}
	ref, key := "", ""
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if strings.HasPrefix(flag, "--") {
			if seen[flag] && flag != "--label" {
				return "", "", opts, delegateError(output.CodeUsage, "continue_duplicate_flag", "continue flag supplied more than once").WithDetail("flag", flag)
			}
			seen[flag] = true
		}
		switch flag {
		case "--detach":
			opts.detach = true
		case "--plan":
			opts.plan = true
		case "--wait":
			opts.wait = true
		case "--content":
			opts.contentOnly = true
		case "--prompt-stdin":
			opts.promptStdin = true
		case "--mode", "--request-key", "--prompt-file", "--timeout", "--label", "--require-result-source", "--min-result-bytes":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return "", "", opts, delegateError(output.CodeUsage, "continue_missing_flag_value", "continue flag requires a nonempty value").WithDetail("flag", flag)
			}
			i++
			value := args[i]
			switch flag {
			case "--mode":
				if value != "native" && value != "carry_forward" {
					return "", "", opts, delegateError(output.CodeUsage, "continue_invalid_mode", "mode must be native or carry_forward")
				}
				opts.continuationMode = value
			case "--request-key":
				if len(value) > 256 || strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
					return "", "", opts, delegateError(output.CodeUsage, "continue_invalid_request_key", "request key must be at most 256 printable bytes")
				}
				key = value
			case "--prompt-file":
				opts.promptFile = value
			case "--timeout":
				v, err := time.ParseDuration(value)
				if err != nil || v <= 0 {
					return "", "", opts, delegateError(output.CodeUsage, "continue_invalid_timeout", "timeout must be a positive Go duration")
				}
				opts.timeout = v
			case "--label":
				if problem := rejectExactLabel("continue", value, opts.labels); problem != nil {
					return "", "", opts, problem
				}
				opts.labels = append(opts.labels, value)
			case "--require-result-source":
				opts.requireSource = value
			case "--min-result-bytes":
				n, err := strconv.Atoi(value)
				if err != nil || n < 0 || n > 1<<20 {
					return "", "", opts, delegateError(output.CodeUsage, "continue_invalid_result_bound", "minimum result bytes must be between 0 and 1048576")
				}
				opts.minBytes = n
			}
		default:
			if strings.HasPrefix(flag, "-") || ref != "" {
				return "", "", opts, output.NewError(output.CodeUsage, continueUsage, false).WithDetail("argument", flag)
			}
			ref = flag
		}
	}
	if ref == "" || key == "" || boolCount(opts.promptFile != "", opts.promptStdin) != 1 {
		var missing []string
		if ref == "" {
			missing = append(missing, "<execution-id>")
		}
		if key == "" {
			missing = append(missing, "--request-key")
		}
		if boolCount(opts.promptFile != "", opts.promptStdin) != 1 {
			missing = append(missing, "exactly one of --prompt-file or --prompt-stdin")
		}
		problem := delegateError(output.CodeUsage, "continue_input_required", "continue requires "+strings.Join(missing, ", ")).
			WithDetail("missing", missing).WithDetail("usage", continueUsage)
		if ref != "" {
			example := ref + "-turn-2"
			problem.WithDetail("example_request_key", example).
				WithActions(output.NextAction{Label: "Retry with a request key for this turn", Argv: []string{"agentctl", "continue", ref, "--request-key", example, "--prompt-file", "<path>"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"example only: choose a key that is unique to this turn"}})
		}
		return "", "", opts, problem
	}
	if (opts.contentOnly || opts.requireSource != "" || opts.minBytes > 0) && !opts.wait {
		return "", "", opts, delegateError(output.CodeUsage, "continue_wait_required", "content and result assertions require --wait")
	}
	if opts.plan && (opts.contentOnly || opts.wait) {
		return "", "", opts, delegateError(output.CodeUsage, "continue_plan_content_conflict", "--plan cannot be combined with --wait or result collection options")
	}
	if opts.detach && opts.wait {
		return "", "", opts, delegateError(output.CodeUsage, "continue_detach_wait_conflict", "--detach cannot be combined with --wait")
	}
	sort.Strings(opts.labels)
	return ref, key, opts, nil
}

func continueError(code output.Code, diagnostic, message string, source model.Execution) *output.Error {
	return output.NewError(code, message, false).WithDetail("diagnostic_code", diagnostic).WithDetail("execution_id", source.ID.String()).WithDetail("state", source.State)
}

// continuationSuccessors returns the turns already launched from source.
func continuationSuccessors(all []model.Execution, source ids.ExecutionID) []model.Execution {
	var out []model.Execution
	seen := map[ids.ExecutionID]bool{source: true}
	for changed := true; changed; {
		changed = false
		for _, execution := range all {
			if seen[execution.ID] || refusedAdmission(execution) || execution.Acquisition != model.AcquisitionLaunched {
				continue
			}
			for _, id := range execution.Supersedes {
				if seen[id] {
					seen[execution.ID] = true
					out = append(out, execution)
					changed = true
					break
				}
			}
		}
	}
	return out
}

func continuationRoot(all []model.Execution, source model.Execution) ids.ExecutionID {
	seen := map[ids.ExecutionID]bool{}
	for !seen[source.ID] {
		seen[source.ID] = true
		found := false
		for _, parent := range all {
			for _, id := range source.Supersedes {
				if id == parent.ID && parent.Adapter == source.Adapter && nativeSessionID(parent) == nativeSessionID(source) {
					source, found = parent, true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			break
		}
	}
	return source.ID
}

// A failed Codex Cloud client can leave a live remote thread. Only an
// explicit follow-up may reuse its receipt. Older journals kept the precise
// diagnostic on the terminal event even when the outcome was generic.
func incompleteCodexCloudSession(ctx context.Context, journal *store.Journal, source model.Execution) (string, error) {
	receipt := source.CloudReceipt
	if receipt == nil || !adapter.IsCodexCloudThreadID(receipt.SessionID) {
		return "", nil
	}
	if bound := nativeSessionID(source); bound != "" && bound != receipt.SessionID {
		return "", nil
	}
	event, found, err := journal.LatestEventOfKind(ctx, source.ID, model.EventTerminal)
	if err != nil || !found {
		return "", err
	}
	switch event.Payload["diagnostic_code"] {
	case "cloud_turn_incomplete", "stream_disconnected":
	default:
		return "", nil
	}
	// Earlier launchers did not upgrade incomplete turns with auth stderr
	// or EX_CONFIG to codex_cloud_auth_required.
	outcome, err := journal.GetOutcome(ctx, source.ID)
	if err != nil {
		return "", err
	}
	if outcome.NativeExitCode != nil && *outcome.NativeExitCode == 78 ||
		outcome.Failure != nil && outcome.Failure.Kind == "authentication" {
		return "", nil
	}
	return receipt.SessionID, nil
}

func (a *app) continueCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	ref, requestKey, opts, problem := parseContinue(args)
	if problem != nil {
		return problem
	}
	if c.contextFile != "" {
		return delegateError(output.CodeCapabilityUnavailable, "continue_context_unpinned", "a follow-up turn does not pin external context handles; supply bounded context in the prompt")
	}
	id, problem := parseExecutionRef(ref, c)
	if problem != nil {
		return problem
	}
	prompt, problem := a.loadPromptForCommand("continue", runOptions{promptFile: opts.promptFile, promptStdin: opts.promptStdin, promptDelivery: "argv", plan: opts.plan,
		promptRepairArgv: nonPromptCommandArgv("continue", args)})
	if problem != nil {
		return problem
	}
	return a.continuePrepared(ctx, renderer, c, id, requestKey, opts, prompt, nil)
}

// continuePrepared shares exact keyed admission, frozen recipes and native route
// checks with the public command. Automatic turns carry immutable provenance.
func (a *app) continuePrepared(ctx context.Context, renderer output.Renderer, c common, id ids.ExecutionID, requestKey string, opts delegateOptions, prompt *promptPayload, automaticOf *ids.ExecutionID) *output.Error {
	if c.contextFile != "" {
		return delegateError(output.CodeCapabilityUnavailable, "continue_context_unpinned", "a follow-up turn does not pin external context handles; supply bounded context in the prompt")
	}
	var problem *output.Error
	if prompt == nil || len(bytes.TrimSpace(prompt.Bytes)) == 0 {
		return delegateError(output.CodeUsage, "continue_empty_prompt", "continue requires a nonempty prompt")
	}
	profileName, _, problem := a.resolveProfile(c)
	if problem != nil {
		return problem
	}
	inputs := map[string]any{"continues": id.String(), "prompt_sha256": prompt.Digest, "timeout": opts.timeout.String(), "labels": opts.labels}
	// Preserve pre-existing native request digests; explicit native is the default.
	if opts.continuationMode != "native" {
		inputs["mode"] = opts.continuationMode
	}
	inputDigest, err := digestJSON(inputs)
	if err != nil {
		return output.Wrap(output.CodeInternal, "digest continue inputs", false, err)
	}
	key, err := digestJSON(map[string]string{"profile": profileName, "key": requestKey})
	if err != nil {
		return output.Wrap(output.CodeInternal, "digest continue key", false, err)
	}
	mutation := contracts.MutationKey{Scope: "execution:continue", Key: key, InputDigest: inputDigest}
	if opts.automaticRecovery {
		mutation.Scope = "execution:opencode-recovery"
	}
	// A retry of the same key and inputs recovers the turn it already
	// started, whatever has happened to the session since.
	previous, found, problem := a.findDelegation(ctx, c, mutation)
	if problem != nil {
		return problem
	}
	if found && !refusedAdmission(previous) {
		if previous.Delegation == nil {
			return delegateError(output.CodeInternal, "delegate_binding_missing", "continued execution is missing its resolution binding").WithDetail("execution_id", previous.ID.String())
		}
		if len(previous.Supersedes) == 1 {
			id = previous.Supersedes[0]
		}
		if opts.plan {
			return writeContinuePlan(renderer, id, *previous.Delegation, nil, previous.ID.String(), previous)
		}
		return a.collectContinuation(ctx, renderer, c, id, previous, opts, true)
	}

	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	source, err := journal.GetExecution(ctx, id)
	if err == nil && !opts.automaticRecovery && automaticOf == nil {
		if source.OpenCodeRecovery != nil {
			_, physical, followErr := a.followOpenCodeRecovery(ctx, journal, source)
			if followErr != nil {
				err = followErr
			} else if physical != id {
				id = physical
				source, err = journal.GetExecution(ctx, id)
			}
		}
		if err == nil && expiredRecoveryBeforeLaunch(source) {
			// Keep the cancelled attempt in the reported chain. The native
			// session is still at the checkpoint of the preceding turn.
			id = *source.RetryOf
			source, err = journal.GetExecution(ctx, id)
		}
	}
	var cloudSession string
	if err == nil && source.Adapter == "codex-cloud" && source.Authority == model.AuthorityNative &&
		source.State == model.StateFailed && opts.continuationMode == "native" && automaticOf == nil && !opts.automaticRecovery {
		cloudSession, err = incompleteCodexCloudSession(ctx, journal, source)
	}
	var all []model.Execution
	if err == nil {
		all, err = journal.ListExecutions(ctx, false)
	}
	journal.Close()
	if err != nil {
		return mapStoreError("read execution to continue", err)
	}
	if source.RemoteForwarded() {
		return a.continueRemote(ctx, renderer, c, source, requestKey, prompt.Bytes, opts, mutation)
	}
	if source.Authority != model.AuthorityNative {
		return continueError(output.CodeCapabilityUnavailable, "continue_authority_unavailable", "only native executions can be continued; Multica owns issue and run continuation", source)
	}
	now := a.now()
	if opts.automaticRecovery {
		if !source.OpenCodeRecoveryPending(now) || !source.OpenCodeRecovery.Claimed {
			return continueError(output.CodeConflict, "continue_recovery_claim_inactive", "the automatic recovery claim is no longer active", source)
		}
	} else if source.OpenCodeRecoveryPending(now) {
		return continueError(output.CodeConflict, "continue_recovery_pending", "automatic OpenCode recovery already owns this turn; use await", source)
	}
	if !source.State.Terminal() && !source.NativeRecoveryParked() {
		return continueError(output.CodeInvalidState, "continue_source_running", "the execution is still running; wait for it, or redirect it with steer", source).
			WithActions(output.NextAction{Label: "Wait for the running turn", Argv: []string{"agentctl", "await", id.String()}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}},
				output.NextAction{Label: "Inspect steering", Argv: []string{"agentctl", "help", "steer"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	recovery := opts.continuationMode == "native" && (source.State == model.StateFailed || source.NativeRecoveryParked())
	if recovery && !opts.plan && parkedOpenCodeRateLimitFailure(source) != nil &&
		source.RateLimit != nil && source.RateLimit.NextRetryAt != nil && now.Before(*source.RateLimit.NextRetryAt) {
		problem := continueError(output.CodeAttentionRequired, "continue_opencode_retry_not_due", "the provider retry window has not opened", source)
		problem.Retryable = true
		return problem.WithDetail("rate_limit", source.RateLimit)
	}
	if source.State != model.StateCompleted && !recovery {
		return continueError(output.CodeInvalidState, "continue_source_not_completed", "only a completed turn can be continued; a failed or cancelled turn may not have kept its context", source)
	}
	if recovery && source.Observation.Integrity != model.IntegrityVerified {
		return continueError(output.CodeInvalidState, "continue_recovery_unverified", "failed-turn recovery requires verified execution evidence", source)
	}
	if source.Delegation == nil || source.Delegation.NativePlan == nil {
		return continueError(output.CodeCapabilityUnavailable, "continue_launch_plan_missing", "only delegated executions record the launch plan a follow-up turn needs; start the work with delegate", source).
			WithActions(output.NextAction{Label: "Start new work with delegate", Argv: []string{"agentctl", "help", "delegate"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	var latestParked *model.Execution
	for _, successor := range continuationSuccessors(all, id) {
		if successor.NativeRecoveryParked() && (latestParked == nil || successor.CreatedAt.After(latestParked.CreatedAt)) {
			candidate := successor
			latestParked = &candidate
		}
	}
	if latestParked != nil {
		return continueError(output.CodeConflict, "continue_not_latest", "this session has a later parked turn; recover that checkpoint", source).WithDetail("latest_execution_id", latestParked.ID.String())
	}
	for _, successor := range continuationSuccessors(all, id) {
		if !successor.State.Terminal() && !successor.NativeRecoveryParked() {
			return continueError(output.CodeConflict, "continue_in_progress", "a follow-up turn on this session is already running", source).WithDetail("running_execution_id", successor.ID.String()).
				WithActions(output.NextAction{Label: "Wait for the running turn", Argv: []string{"agentctl", "await", successor.ID.String()}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}})
		}
		if successor.State == model.StateCompleted {
			latest := successor
			for {
				next := continuationSuccessors(all, latest.ID)
				advanced := false
				for _, candidate := range next {
					if candidate.State == model.StateCompleted {
						latest, advanced = candidate, true
						break
					}
				}
				if !advanced {
					break
				}
			}
			return continueError(output.CodeConflict, "continue_not_latest", "this session already has a later completed turn; continue from that execution", source).WithDetail("latest_execution_id", latest.ID.String())
		}
	}
	root := continuationRoot(all, source)
	for _, relative := range continuationSuccessors(all, root) {
		if relative.ID != source.ID && relative.OpenCodeRecoveryPending(now) {
			return continueError(output.CodeConflict, "continue_recovery_pending", "automatic OpenCode recovery already owns this session; use await", source).
				WithDetail("running_execution_id", relative.ID.String())
		}
		if relative.ID != source.ID && !relative.State.Terminal() && !relative.NativeRecoveryParked() {
			return continueError(output.CodeConflict, "continue_in_progress", "a turn in this native session lineage is already running", source).WithDetail("running_execution_id", relative.ID.String())
		}
	}
	plan := source.Delegation.NativePlan
	recipe := plan.Recipe()
	session := firstNonEmptyString(cloudSession, nativeSessionID(source))
	var argv []string
	continuation := &model.FollowUpContinuation{Mode: opts.continuationMode, NativeSessionReused: opts.continuationMode == "native"}
	if opts.continuationMode == "carry_forward" {
		prompt, continuation.PriorResult, problem = a.carryForwardPrompt(ctx, c, source, prompt)
		if problem != nil {
			return problem
		}
		argv = append([]string(nil), recipe...)
	} else {
		// Report a missing route before a missing session id.
		route := adapter.ContinuationArgv
		if recovery && cloudSession == "" {
			route = adapter.FailedContinuationArgv
		}
		argv, err = route(source.Adapter, recipe, plan.PromptDelivery, firstNonEmptyString(session, "unrecorded"))
		if err != nil {
			return mapAdapterError("this execution's native session cannot be continued", err).WithDetail("diagnostic_code", "continue_route_unavailable").WithDetail("execution_id", id.String()).WithDetail("adapter", source.Adapter).
				WithActions(output.NextAction{Label: "Inspect explicit carry-forward rounds", Argv: []string{"agentctl", "help", "continue"}, SideEffectClass: output.ReadOnly, Preconditions: []string{"choose --mode carry_forward for a fresh session carrying the prior answer"}})
		}
		if session == "" {
			return continueError(output.CodeCapabilityUnavailable, "continue_session_unrecorded", "this execution recorded no native session id, so its exact session cannot be continued", source).WithDetail("adapter", source.Adapter)
		}
		if source.Adapter == "opencode" && !verifiedOpenCodeExecution(source) {
			return continueError(output.CodeCapabilityUnavailable, "continue_opencode_version_unverified", "OpenCode session continuation is verified only for CLI 2.2.6 and 2.3.2", source)
		}
	}
	if source.CWD == nil || *source.CWD == "" {
		return continueError(output.CodeInvalidState, "continue_cwd_unrecorded", "the execution recorded no working directory", source)
	}
	if info, statErr := os.Stat(*source.CWD); statErr != nil || !info.IsDir() {
		return continueError(output.CodeInvalidState, "continue_cwd_missing", "the execution's working directory no longer exists; follow-up turns run where the original ran", source)
	}
	clonedCloud := cloneCloudTarget(plan.Cloud)
	var reminder string
	if source.Adapter == "claude-cloud" && clonedCloud != nil {
		if clonedCloud.RunTag != "" && clonedCloud.HandoffContract != delegation.HandoffContractNone {
			// Replay identity above uses the caller's input. Preflight and delivery
			// describe the exact bytes sent to the native session.
			reminder = claudeCloudFollowUpReminder(clonedCloud.RunTag)
			if len(prompt.Bytes)+len(reminder) > maxPromptBytes {
				return continueError(output.CodeUsage, "continue_cloud_prompt_too_large", "prompt with follow-up reminder exceeds 8 MiB. Shorten the prompt", source).WithDetail("max_bytes", maxPromptBytes)
			}
			footed := *prompt
			footed.Bytes = append(bytes.Clone(prompt.Bytes), reminder...)
			footed.Digest = sha256Digest(footed.Bytes)
			prompt = &footed
		}
		if !opts.plan {
			// The prior turn's done/blocked commit cannot satisfy this watch.
			clonedCloud.Watch = snapshotCloudRefs(ctx, *source.CWD, clonedCloud.Repo, clonedCloud.RunTag, claudeCloudRefPrefix)
		}
	}
	binding := &model.DelegationBinding{Continuation: continuation, RequestSHA256: inputDigest, ConfigurationSHA256: source.Delegation.ConfigurationSHA256, Requested: append(json.RawMessage(nil), source.Delegation.Requested...), RequestKey: strings.TrimSpace(requestKey),
		Resolved: source.Delegation.Resolved, Defaulted: append([]string(nil), source.Delegation.Defaulted...), Capacity: source.Delegation.Capacity,
		NativePlan: &model.DelegationNativePlan{Cloud: clonedCloud, Env: append([]string(nil), plan.Env...), Argv: argv, PromptDelivery: plan.PromptDelivery, Permissions: plan.Permissions, RecipeArgv: append([]string(nil), recipe...)}}
	if binding.Resolved.Harness == "zcode" {
		var requested struct {
			Settings struct {
				Effort string `json:"effort"`
			} `json:"settings"`
		}
		_ = json.Unmarshal(binding.Requested, &requested)
		if requested.Settings.Effort == "" {
			for _, field := range binding.Defaulted {
				if field == "effort" || field == "settings.effort" {
					requested.Settings.Effort = source.Delegation.Resolved.Settings.Effort
				}
			}
		}
		if problem := resolveZCodeEffort(&binding.Resolved.Settings, plan.Env, strings.ToLower(strings.TrimSpace(requested.Settings.Effort)), *source.CWD); problem != nil {
			return problem
		}
	}
	prompt.Delivery = plan.PromptDelivery
	labels := opts.labels
	if len(labels) == 0 {
		labels = append([]string(nil), source.Labels...)
	}
	admissionReused, admissionRecorded := false, false
	run := runOptions{automaticContinuationOf: automaticOf, collectionWaiter: opts.wait, env: append([]string(nil), plan.Env...), adapter: source.Adapter, cwd: *source.CWD, argv: append([]string(nil), argv...), preparedPrompt: prompt, plan: opts.plan, timeout: opts.timeout, labels: labels,
		delegation: binding, supersedes: []ids.ExecutionID{id}, mutationOverride: &mutation, admissionReused: &admissionReused, admissionRecorded: &admissionRecorded}
	if opts.automaticRecovery {
		run.review = source.ReviewLog != ""
		run.originalReview = opts.originalReview
		run.retryOf = &id
		run.recoveryLaunched = opts.recoveryLaunched
		run.recoveryClaimDeadline = source.OpenCodeRecovery.ExpiresAt
	}
	if opts.continuationMode == "native" {
		run.resumeSession = session
	}
	// Two invocations can both pass the checks above. Each journals its turn
	// first and then looks again, so exactly one of them launches: the turn
	// that was created first, with the execution ID as the tie-break.
	run.admit = func(created model.Execution) *output.Error {
		journal, problem := a.openRead(c)
		if problem != nil {
			return problem
		}
		all, err := journal.ListExecutions(context.Background(), false)
		currentSource, sourceErr := journal.GetExecution(context.Background(), source.ID)
		journal.Close()
		if err != nil {
			return mapStoreError("recheck follow-up turns", err)
		}
		if sourceErr != nil {
			return mapStoreError("recheck continuation source", sourceErr)
		}
		if source.NativeRecoveryParked() && !currentSource.NativeRecoveryParked() {
			return continueError(output.CodeConflict, "continue_source_changed", "the parked source changed before admission", currentSource)
		}
		descendants := map[ids.ExecutionID]bool{}
		for _, descendant := range continuationSuccessors(all, id) {
			descendants[descendant.ID] = true
		}
		for _, other := range continuationSuccessors(all, root) {
			if other.ID == source.ID || other.ID == created.ID ||
				(other.State.Terminal() && (other.State != model.StateCompleted || (!descendants[other.ID] && !other.CreatedAt.After(source.CreatedAt)))) {
				continue
			}
			if other.NativeRecoveryParked() && !descendants[other.ID] {
				continue // a parked ancestor is settled when this recovery succeeds
			}
			if other.CreatedAt.Before(created.CreatedAt) || (other.CreatedAt.Equal(created.CreatedAt) && other.ID.String() < created.ID.String()) {
				return continueError(output.CodeConflict, "continue_in_progress", "another follow-up turn on this session was admitted first; this one was not launched", source).WithDetail("running_execution_id", other.ID.String())
			}
		}
		return nil
	}
	if !opts.plan {
		// A follow-up turn runs the same launcher: check its cloud login
		// before journaling the turn; plans stay offline.
		warnings, problem := a.cloudAuthPreflight(ctx, source.Adapter, *source.CWD, binding)
		if problem != nil {
			return problem.WithDetail("continues", id.String()).WithDetail("continuation", continuation)
		}
		renderer = renderer.WithWarnings(warnings...)
	}
	if opts.detach && !opts.plan {
		detachedCommon := c
		detachedCommon.profile = profileName
		return a.startDetachedNative(ctx, renderer, detachedCommon, run)
	}
	var captured bytes.Buffer
	problem = a.runNativeRecovering(ctx, output.Renderer{Mode: output.JSON, Writer: &captured}, c, run)
	if problem != nil {
		if problem.Details["recovery_chain"] == nil {
			if execution, ok, _ := a.findDelegation(context.Background(), c, mutation); ok {
				problem.WithDetail("execution_id", execution.ID.String())
			}
		}
		if opts.automaticRecovery {
			return problem
		}
		return problem.WithDetail("continues", id.String()).WithDetail("continuation", continuation)
	}
	if opts.plan {
		var document struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(captured.Bytes(), &document); err != nil {
			return output.Wrap(output.CodeInternal, "decode native preflight", false, err)
		}
		native := map[string]any{"env": plan.Env, "argv": continuationPlanArgv(argv, session, continuation.Mode), "prompt_delivery": plan.PromptDelivery, "permissions": plan.Permissions, "preflight": document.Result}
		if reminder != "" {
			native["handoff_reminder"] = reminder
		}
		return writeContinuePlan(renderer, id, *binding, native, "")
	}
	execution, found, problem := a.findDelegation(ctx, c, mutation)
	if problem != nil {
		return problem
	}
	if !found {
		return delegateError(output.CodeInternal, "continue_receipt_missing", "native launch returned without a continued execution receipt")
	}
	return a.collectContinuation(ctx, renderer, c, id, execution, opts, admissionReused)
}

// collectContinuation reports the new turn and, once it has completed, points
// the turn it continued at it.
func (a *app) collectContinuation(ctx context.Context, renderer output.Renderer, c common, source ids.ExecutionID, execution model.Execution, opts delegateOptions, reused bool) *output.Error {
	if execution.State == model.StateCompleted {
		a.markContinued(c, source, execution.ID)
	}
	return a.collectDelegation(ctx, renderer, c, execution, opts, reused)
}

// markContinued records the directed continuation on the superseded turn. The
// link on the new execution is authoritative; this back-pointer is a
// convenience for readers of the old record and is assigned at most once.
func (a *app) markContinued(c common, source, continuation ids.ExecutionID) {
	journal, problem := a.openRead(c)
	if problem != nil {
		return
	}
	all, err := journal.ListExecutions(context.Background(), false)
	journal.Close()
	if err != nil {
		return
	}
	a.markContinuedOne(c, source, continuation)
	seen := map[ids.ExecutionID]bool{source: true}
	for changed := true; changed; {
		changed = false
		for _, child := range all {
			if !seen[child.ID] {
				continue
			}
			for _, parentID := range child.Supersedes {
				if seen[parentID] {
					continue
				}
				for _, parent := range all {
					if parent.ID == parentID && nativeSessionID(parent) == nativeSessionID(child) {
						seen[parentID], changed = true, true
						if parent.NativeRecoveryParked() {
							a.markContinuedOne(c, parentID, continuation)
						}
					}
				}
			}
		}
	}
}

func (a *app) markContinuedOne(c common, source, continuation ids.ExecutionID) {
	journal, problem := a.openWrite(c)
	if problem != nil {
		return
	}
	defer journal.Close()
	current, err := journal.GetExecution(context.Background(), source)
	if err != nil || current.SupersededBy != nil {
		return
	}
	now := a.now().UTC()
	if current.NativeRecoveryParked() {
		current, err = a.finalizeResultConverging(context.Background(), c, journal, current,
			adapter.Result{State: adapter.StateCancelled, Error: "parked turn recovered by a native continuation"}, now, false)
		if err != nil {
			return
		}
		// The cancelled turn's run link registers after this write handle is
		// released; the deferred close above runs first only at return, so
		// close explicitly here and skip the later writes on failure.
		journal.Close()
		a.anxRegisterTerminal(c, current.ID)
		journal, problem = a.openWrite(c)
		if problem != nil {
			return
		}
		defer journal.Close()
		current, err = journal.GetExecution(context.Background(), source)
		if err != nil || current.SupersededBy != nil {
			return
		}
	}
	current.SupersededBy = &continuation
	current.UpdatedAt = now
	updated, err := journal.UpdateExecution(context.Background(), current, current.Revision)
	if err != nil {
		return
	}
	event, canonical, err := syntheticEvent(updated, model.EventSuperseded, updated.State, map[string]any{"superseded_by": continuation.String(), "relation": "follow_up_turn"}, "continue:"+continuation.String(), now)
	if err != nil {
		return
	}
	_, _, _ = journal.AppendEvent(context.Background(), event, canonical)
}

// redactSession keeps the operator-private native session id out of plans.
func redactSession(argv []string, session string) []string {
	out := make([]string, len(argv))
	for i, arg := range argv {
		if arg == session {
			arg = "<native-session>"
		}
		out[i] = arg
	}
	return out
}

func continuationPlanArgv(argv []string, session, mode string) []string {
	if mode == "carry_forward" {
		return append([]string(nil), argv...)
	}
	return redactSession(argv, session)
}

func continuationMetadata(binding model.DelegationBinding) *model.FollowUpContinuation {
	if binding.Continuation != nil {
		return binding.Continuation
	}
	// Retained turns admitted before mode metadata existed always used resume.
	return &model.FollowUpContinuation{Mode: "native", NativeSessionReused: true}
}

func writeContinuePlan(renderer output.Renderer, source ids.ExecutionID, binding model.DelegationBinding, native any, reusedID string, replay ...model.Execution) *output.Error {
	continuation := continuationMetadata(binding)
	sessionDescription := "same native session; the native CLI owns its history"
	if continuation.Mode == "carry_forward" {
		sessionDescription = "fresh native session with quoted prior answer; original conversation is not retained"
	}
	result := map[string]any{"plan": true, "continues": source, "continuation": continuation, "resolved": binding.Resolved,
		"lifecycle": map[string]any{"owner": "foreground_process", "restart_durable": false, "turn": "new execution that supersedes the continued one once it completes", "session": sessionDescription,
			"working_directory": "the continued execution's working directory", "collection": "--wait --content requires completed work and stored answer"},
		"request_sha256": binding.RequestSHA256, "side_effect_class": output.ReadOnly, "reused": reusedID != ""}
	switch binding.Resolved.Harness {
	case "claude-cloud":
		result["lifecycle"].(map[string]any)["collection"] = claudeCloudCollection
	case "codex-cloud":
		result["lifecycle"].(map[string]any)["collection"] = codexCloudCollection
	case "cursor-cloud":
		result["lifecycle"].(map[string]any)["collection"] = cursorCloudCollection
	}
	if native != nil {
		result["native"] = native
		projectAdmissionPlan(result, native)
	} else if binding.NativePlan != nil {
		result["native"] = map[string]any{"env": binding.NativePlan.Env, "prompt_delivery": binding.NativePlan.PromptDelivery, "permissions": binding.NativePlan.Permissions, "source": "frozen_admission", "preflight_repeated": false}
	}
	if reusedID != "" {
		result["id"] = reusedID
	}
	var actions []output.NextAction
	if len(replay) != 0 && replay[0].Admission != nil {
		result["admission"] = replay[0].Admission
	}
	if len(replay) != 0 && failedResultReplay(replay[0], true) {
		result["replayed"] = true
		actions = append(actions, retryWithNewKeyAction(replay[0]))
	}
	if err := renderer.Success(output.Success{Result: result, NextActions: actions, Lines: []output.Line{{Lead: "continue.plan", Fields: []output.Field{
		{Name: "continues", Value: source}, {Name: "harness", Value: binding.Resolved.Harness}, {Name: "model", Value: binding.Resolved.Model}}}}}); err != nil {
		return output.Wrap(output.CodeInternal, "write continue plan", false, err)
	}
	return nil
}
