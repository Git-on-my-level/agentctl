package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/anxrun"
	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

type runOptions struct {
	review                  bool
	originalReview          *reviewInput
	work, state, keepLocal  string
	automaticContinuationOf *ids.ExecutionID
	retryOf                 *ids.ExecutionID
	recoveryLaunched        *bool
	recoveryClaimDeadline   time.Time
	scheduledRecovery       *model.Execution
	collectionWaiter        bool
	detachNative            bool
	reservedExecution       ids.ExecutionID
	env                     []string
	delegation              *model.DelegationBinding
	supersedes              []ids.ExecutionID
	// admit runs after the execution is journaled and before anything is
	// launched. A refusal terminalizes the execution without starting a
	// native process; it closes check-then-launch races between invocations.
	admit                                    func(model.Execution) *output.Error
	mutationOverride                         *contracts.MutationKey
	preparedPrompt                           *promptPayload
	resumeSession                            string
	admissionReused                          *bool
	admissionRecorded                        *bool
	started                                  func(model.Execution, bool)
	adapter, cwd, idempotencyKey, issue, run string
	promptFile, promptDelivery               string
	taskContractFile                         string
	executionID                              ids.ExecutionID
	labels                                   []string
	plan                                     bool
	adapterExplicit                          bool
	noStoreResult                            bool
	allowMissingResult                       bool
	allowUnreliableResult                    bool
	timeout                                  time.Duration
	timeoutSet, noTimeoutSet, promptStdin    bool
	argv                                     []string
	// promptRepairArgv is the command's full non-prompt argv, used to emit a
	// copy-pasteable --prompt-stdin repair without guessing flags. It keeps
	// caller flags such as --plan, --wait, --authority, and labels.
	promptRepairArgv []string
}

type promptPayload struct {
	Bytes    []byte
	Digest   string
	Delivery string
	Source   string
	Path     string
}

type taskContractPayload struct {
	Contract model.TaskContract
	Digest   string
}

const (
	nativeRunnerLeaseSeconds   = 30
	nativeRunnerHeartbeatEvery = 10 * time.Second
	nativeEventFreshness       = 30 * time.Second
	maxPromptBytes             = 8 << 20
	maxTaskContractBytes       = 64 << 10
)

func (a *app) runNative(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	opts, problem := parseRunWithConfig(args, c)
	if problem != nil {
		return problem
	}
	return a.runNativeOptions(ctx, renderer, c, args, opts)
}

func (a *app) runNativeOptions(ctx context.Context, renderer output.Renderer, c common, args []string, opts runOptions) (runProblem *output.Error) {
	caller, callerProblem := a.executionCaller()
	if callerProblem != nil {
		return callerProblem
	}
	if warning := offPolicyRunWarning(c, opts.adapter, opts.argv); warning != nil {
		renderer = renderer.WithWarnings(*warning)
	}
	launchCWD, repository, workspace, workspaceErr := captureLaunchWorkspace(ctx, opts.cwd)
	if workspaceErr != nil {
		return output.Wrap(output.CodeUsage, "resolve run working directory", false, workspaceErr).WithDetail("cwd", opts.cwd)
	}
	prompt := opts.preparedPrompt
	if prompt == nil {
		var problem *output.Error
		prompt, problem = a.loadPrompt(opts)
		if problem != nil {
			return problem
		}
	}
	taskContract, problem := loadTaskContract(opts.taskContractFile)
	if problem != nil {
		return problem
	}
	if taskContract != nil && opts.adapter == "multica" {
		return output.NewError(output.CodeCapabilityUnavailable, "--task-contract is a direct/native launch contract; Multica issues remain authoritative for Multica work", false).
			WithDetail("adapter", "multica").
			WithActions(output.NextAction{Label: "Review promotion into Multica authority", Argv: []string{"agentctl", "help", "promote"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	if opts.idempotencyKey != "" && (opts.state != "" || opts.work != "" || opts.keepLocal != "") {
		opts.mutationOverride, problem = loadRunMutation(opts, prompt, taskContract)
		if problem != nil {
			return problem
		}
		if !opts.plan {
			previous, found, problem := a.findDelegation(ctx, c, *opts.mutationOverride)
			if problem != nil {
				return problem
			}
			if found {
				return writeExecution(renderer, previous, "run")
			}
		}
	}
	local := opts.adapter != "multica" && !cloudAdapter(opts.adapter)
	if cloudAdapter(opts.adapter) && opts.state != "" && !portableWork(opts.work, opts.state) {
		return delegateError(output.CodeCapabilityUnavailable, "load_state_requires_host", "this state cannot run on a cloud adapter")
	}
	if !local && opts.keepLocal != "" {
		return output.NewError(output.CodeUsage, "--keep-local requires a local native adapter", false)
	}
	var hostWait *model.HostLoadWait
	if local && opts.keepLocal == "" {
		hostWait = a.hostLoadWait()
	}
	busy := hostWait != nil
	if busy && rawLoadEligible(opts) {
		return a.spillRun(ctx, renderer, c, opts, *launchCWD, prompt)
	}
	// promptDelivery and promptArgs record how agentctl attached the prompt,
	// which is what lets a later steering message use the same channel.
	promptDelivery, promptArgs, inlinePromptFlag := "", 0, ""
	if prompt != nil {
		promptDelivery = prompt.Delivery
		if prompt.Delivery == "argv" {
			if !utf8.Valid(prompt.Bytes) || strings.IndexByte(string(prompt.Bytes), 0) >= 0 {
				return output.NewError(output.CodeUsage, "argv prompt must be valid UTF-8 without NUL bytes", false)
			}
			// Grok and Antigravity take the prompt as the value of -p,
			// and claude-cloud as the value of --cloud. When a prompt starts with '-',
			// inserting '--' would consume the option value slot, so bind it inline as
			// <flag>=<prompt>.
			if len(prompt.Bytes) != 0 && prompt.Bytes[0] == '-' && trailingAntigravityPrintFlag(opts.adapter, opts.argv) {
				inlinePromptFlag = opts.argv[len(opts.argv)-1]
				opts.argv[len(opts.argv)-1] = inlinePromptFlag + "=" + string(prompt.Bytes)
				promptArgs = 1
			} else {
				promptArgs = 1
				// OpenClaw requires the appended prompt as an -m/--message value.
				// Inserting a positional delimiter would consume that value slot.
				if len(prompt.Bytes) != 0 && prompt.Bytes[0] == '-' && !strings.EqualFold(opts.adapter, "openclaw") && !containsArg(opts.argv, "--") {
					opts.argv = append(opts.argv, "--")
					promptArgs = 2
				}
				opts.argv = append(opts.argv, string(prompt.Bytes))
			}
		}
	}
	runtime, profileName, problem := a.runtimeAdapter(c, opts.adapter, opts.issue, opts.run)
	if problem != nil {
		return problem
	}
	var promptBytes []byte
	if prompt != nil {
		promptBytes = prompt.Bytes
	}
	if err := adapter.ValidateInvocationPrompt(runtime.Name(), opts.argv, promptDelivery, promptBytes); err != nil {
		return mapAdapterError("invalid native prompt", err)
	}
	if runtime.Name() == "cursor" && cursorPlanMode(opts.argv) && !opts.allowUnreliableResult {
		return output.NewError(output.CodeCapabilityUnavailable, "Cursor plan mode does not provide reliable one-shot terminal result semantics", false).
			WithDetail("adapter", "cursor").
			WithDetail("mode", "plan").
			WithDetail("diagnostic_code", "cursor_plan_result_unreliable").
			WithActions(output.NextAction{Label: "Use default Cursor agent mode", Argv: []string{"agentctl", "help", "run"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"omit Cursor --plan and --mode plan"}})
	}
	if !opts.allowMissingResult && !opts.noStoreResult && !launchrecipe.CloudLaunch(runtime.Name()) {
		invocation := adapter.NegotiateInvocation(runtime.Manifest(), opts.argv, adapter.CapabilityResultContent, adapter.InvocationPrompt{Delivery: promptDelivery, Bytes: len(promptBytes)})
		if problem := requireRunCapability(adapter.ProbeResult{Capabilities: []adapter.Capability{invocation}}, adapter.CapabilityResultContent); problem != nil {
			problem.Message = "exact invocation cannot reliably return result content"
			return problem.WithDetail("adapter", runtime.Name())
		}
	}
	meta, bucket, admissionProblem := a.nativeAdmission(c, runtime.Name(), opts.argv)
	if admissionProblem != nil {
		return admissionProblem
	}
	if busy {
		if meta == nil {
			meta = hostAdmission()
		}
		meta.HostLoad = hostWait
	}
	operationCtx := ctx
	var operationCancel context.CancelFunc
	if opts.timeout > 0 && meta == nil {
		operationCtx, operationCancel = context.WithTimeout(ctx, opts.timeout)
		defer operationCancel()
	}
	managedOpenCodePlan := runtime.Name() == "opencode" && opts.delegation != nil && opts.delegation.NativePlan != nil
	probe, err := probeVersion(operationCtx, runtime, adapter.ProbeRequest{Executable: opts.argv[0], Argv: opts.argv, ManagedOpenCodePlan: managedOpenCodePlan, PromptDelivery: promptDelivery, PromptArgs: promptArgs, PromptBytes: len(promptBytes), Profile: profileName})
	if err != nil {
		return mapAdapterError("adapter probe failed", err)
	}
	if managedOpenCodePlan && probe.EffectiveArgv != nil {
		opts.argv = probe.EffectiveArgv
		binding := *opts.delegation
		plan := *binding.NativePlan
		if argv := adapter.OpenCodeLegacyRecipeArgv(plan.Argv, probe.BackendVersion); argv != nil {
			plan.Argv = argv
		}
		if argv := adapter.OpenCodeLegacyRecipeArgv(plan.RecipeArgv, probe.BackendVersion); argv != nil {
			plan.RecipeArgv = argv
		}
		if opts.plan {
			// The caller renders the same prompt-free binding after preflight.
			opts.delegation.NativePlan = &plan
		} else {
			binding.NativePlan = &plan
			opts.delegation = &binding
		}
	}
	if runtime.Name() == "opencode" && opts.resumeSession != "" && opts.delegation != nil && opts.delegation.NativePlan != nil {
		if !adapter.OpenCodeResumeVersionSupported(probe.BackendVersion) {
			return output.NewError(output.CodeCapabilityUnavailable, "OpenCode session continuation is verified only for CLI 2.2.6 and 2.3.2", false).WithDetail("diagnostic_code", "continue_opencode_version_unverified")
		}
		// An admitted continuation selects its recorded session in argv. Future
		// turns use the frozen, selection-free recipe, so negotiate resume from
		// that recipe rather than treating our own --session as caller selection.
		plan := opts.delegation.NativePlan
		recipe := append(append([]string(nil), plan.Recipe()...), "prompt")
		for i := range probe.Capabilities {
			if probe.Capabilities[i].Name == adapter.CapabilityResume {
				probe.Capabilities[i] = adapter.NegotiateResume(runtime.Manifest(), recipe, plan.PromptDelivery, 1)
			}
		}
	}
	if runtime.Name() == "zcode" && containsArg(opts.argv, "--resume") && probe.BackendVersion != "0.17.0" {
		return output.NewError(output.CodeCapabilityUnavailable, "ZCode session continuation is verified only for CLI 0.17.0", false).WithDetail("diagnostic_code", "continue_zcode_version_unverified")
	}
	if problem := requireRunCapability(probe, adapter.CapabilityLaunch); problem != nil {
		return problem.WithDetail("adapter", runtime.Name())
	}
	if !opts.allowMissingResult && !opts.noStoreResult && !launchrecipe.CloudLaunch(runtime.Name()) {
		if problem := requireRunCapability(probe, adapter.CapabilityResultContent); problem != nil {
			problem.Message = "adapter cannot reliably return result content"
			problem.NextActions = append(problem.NextActions, output.NextAction{Label: "Inspect adapter viability", Argv: []string{"agentctl", "capabilities", runtime.Name(), "--require", "launch,result_content"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
			return problem.WithDetail("adapter", runtime.Name())
		}
	}
	if promptDelivery == adapter.PromptDeliveryStream {
		// Stream delivery is the adapter's live input protocol. It is only
		// meaningful when the exact argv selects that protocol.
		for _, capability := range probe.Capabilities {
			if capability.Name == adapter.CapabilitySteer && capability.Status != adapter.CapabilitySupported {
				problem := output.NewError(output.CodeCapabilityUnavailable, "--prompt-delivery stream requires the adapter's live input argv", false).
					WithDetail("adapter", runtime.Name()).WithDetail("diagnostic_code", "stream_delivery_unavailable").WithDetail("reason", capability.Reason)
				if required, ok := capability.Constraints["required_argv"]; ok {
					problem.WithDetail("required_argv", required)
				}
				return problem
			}
		}
	}
	if opts.plan {
		result := map[string]any{"adapter": runtime.Name(), "executable": opts.argv[0], "argument_count": len(opts.argv) - 1, "profile": profileName, "side_effect_class": output.ExternalSideEffect, "probe": probe, "writes_local_state": true, "stores_result": !opts.noStoreResult, "timeout": timeoutDescription(opts), "labels": opts.labels}
		if opts.keepLocal != "" {
			result["keep_local_reason"] = opts.keepLocal
		}
		if meta != nil {
			result["admission"] = meta
		}
		if prompt != nil {
			result["prompt"] = map[string]any{"source": prompt.Source, "delivery": prompt.Delivery, "bytes": len(prompt.Bytes), "sha256": prompt.Digest}
		}
		if constraint, constraintErr := adapter.InspectZCodeReadOnly(planConstraintDir(opts.cwd), opts.argv, append(append([]string{}, os.Environ()...), opts.env...)); constraint.Applies {
			result["launch_constraints"] = constraint
			if constraintErr != nil {
				problem := mapAdapterError("ZCode read_only launch constraints", constraintErr)
				problem.WithDetail("launch_constraints", constraint)
				return problem
			}
		}
		if !opts.executionID.IsZero() {
			result["execution_id"] = opts.executionID.String()
		}
		if taskContract != nil {
			result["task_contract"] = taskContract.Contract
			result["task_contract_digest"] = taskContract.Digest
			result["acceptance"] = "external_required"
		}
		if err := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: "plan", Fields: []output.Field{{Name: "command", Value: "run"}, {Name: "adapter", Value: runtime.Name()}, {Name: "executable", Value: opts.argv[0]}, {Name: "arguments", Value: len(opts.argv) - 1}, {Name: "side_effect_class", Value: output.ExternalSideEffect}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	}
	if runtime.Name() == "opencode" && opts.resumeSession != "" {
		if problem := verifyOpenCodeSession(operationCtx, opts); problem != nil {
			return problem
		}
	}
	// Do not create a durable execution when the operation was already
	// interrupted before launch preparation began. Once an execution is
	// created below, all later interruptions are terminalized durably.
	if err := operationCtx.Err(); err != nil {
		return interruptedRunError(err, model.Execution{})
	}
	// A busy journal must not hold run past its --timeout or a signal.
	journal, problem := a.openWriteContext(operationCtx, c)
	if problem != nil {
		if err := operationCtx.Err(); err != nil {
			return interruptedRunError(err, model.Execution{})
		}
		return problem
	}
	now := a.now().UTC()
	fresh := int(probe.FreshFor / time.Second)
	var deadlineAt *time.Time
	if deadline, ok := operationCtx.Deadline(); ok {
		deadline = deadline.UTC()
		deadlineAt = &deadline
	}
	if runtime.Manifest().Placement == adapter.PlacementCloud {
		// The session works on the provider's machines; only the local relay
		// runs here, so the execution must never own this worktree.
		workspace = nil
	}
	execution := model.Execution{KeepLocalReason: opts.keepLocal, ID: opts.executionID, Authority: model.AuthorityNative, Adapter: runtime.Name(), Mode: model.ModeDirect, Acquisition: model.AcquisitionLaunched, State: model.StateStarting, Liveness: model.LivenessUnknown, SourceBindings: []model.SourceBinding{}, Capabilities: capabilitySnapshot(probe), Labels: append([]string(nil), opts.labels...), CWD: launchCWD, Repository: repository, Workspace: workspace, Supersedes: append([]ids.ExecutionID{}, opts.supersedes...), TaskContract: taskContractValue(taskContract), DeadlineAt: deadlineAt, Observation: model.Observation{Source: model.ObservationUnknown, Integrity: model.IntegrityUnknown, ObservedAt: now, FreshForSeconds: &fresh}}
	if meta != nil {
		meta.Phase = "queued"
		execution.Admission, execution.DeadlineAt = meta, nil
		if !opts.detachNative {
			execution.SourceState = stringPointer("admission_wait")
			retainNativeOwner(&execution)
		}
		lease := nativeRunnerLeaseSeconds
		execution.Observation.FreshForSeconds = &lease
	}
	mutation := contracts.MutationKey{}
	execution.Caller = caller
	execution.AutoContinuationOf = opts.automaticContinuationOf
	execution.RetryOf = opts.retryOf
	if opts.retryOf != nil || (!opts.detachNative && meta == nil) {
		retainNativeOwner(&execution)
	}
	if opts.idempotencyKey != "" && opts.mutationOverride == nil {
		digest, dErr := mutationDigest(runtime.Name(), opts.cwd, opts.argv, opts.labels, opts.noStoreResult, prompt, taskContract)
		if dErr != nil {
			journal.Close()
			return output.Wrap(output.CodeInternal, "canonicalize run idempotency inputs", false, dErr)
		}
		mutation = contracts.MutationKey{Scope: "execution:run", Key: opts.idempotencyKey, InputDigest: digest}
	}
	if opts.mutationOverride != nil {
		mutation = *opts.mutationOverride
	}
	execution.Delegation = opts.delegation
	if opts.review && opts.reservedExecution.IsZero() {
		execution.ReviewLog, err = reviewLogPath(journal.Path())
		if err != nil {
			journal.Close()
			return output.NewError(output.CodeInternal, "cannot resolve review log path", false)
		}
	}
	adapter.RecordUsageIdentity(&execution, opts.argv, opts.env, opts.cwd)
	if opts.reservedExecution.IsZero() {
		// Recover metadata from a keyed replay before resolving this invocation's
		// caller. Admission holds the flock, so ownership cannot be lost to a
		// best-effort identity read racing another writer.
		existing := false
		if mutation.Enabled() {
			_, existing, err = journal.GetExecutionByMutation(operationCtx, mutation)
			if err != nil {
				journal.Close()
				return mapStoreError("recover admission attribution", err)
			}
		}
		if !existing {
			parentID, callerIdentity, attributionProblem := a.launchAttribution(operationCtx, c, journal)
			if attributionProblem != nil {
				journal.Close()
				return attributionProblem
			}
			execution.ParentExecutionID, execution.CallerIdentity = parentID, callerIdentity
		}
	}
	// The operation context can be cancelled concurrently with this small local
	// commit. Complete it under a live context so every created execution either
	// launches or reaches one durable terminal state.
	var reused bool
	if opts.reservedExecution.IsZero() {
		execution, reused, err = journal.CreateExecution(context.Background(), execution, mutation)
	} else {
		// A detached worker may claim only its parent's exact admission. It
		// cannot create a replacement if that admission is absent or changed.
		execution, reused, err = journal.GetExecutionByMutation(context.Background(), mutation)
		if err == nil && (!reused || execution.ID != opts.reservedExecution || execution.State != model.StateStarting || len(execution.SourceBindings) != 0 || execution.SourceState != nil) {
			err = store.ErrConflict
		}
		if err == nil {
			claim := "detached_worker_claimed"
			retainNativeOwner(&execution)
			execution.SourceState = &claim
			// The parent's recorded decision survives a kill-switch/config change.
			// If the bucket no longer matches, the worker starts the run budget now.
			if execution.ProviderQueued() {
				execution.SourceState = stringPointer("admission_wait")
				retainNativeOwner(&execution)
				execution.Observation.ObservedAt = now
				if execution.Admission.Bucket == hostLoadBucket && meta == nil {
					meta = hostAdmission()
				}
				if busy && meta != nil && meta.Bucket != execution.Admission.Bucket {
					// A provider configuration change must not clear the host load gate.
					meta.Phase = "queued"
					execution.Admission = meta
				}
				if meta == nil || meta.Bucket != execution.Admission.Bucket {
					changed := *execution.Admission
					changed.Phase, changed.GrantedAt, changed.HostLoad = "disabled", &now, nil
					execution.Admission = &changed
					if opts.timeout > 0 {
						deadline := now.Add(opts.timeout)
						execution.DeadlineAt = &deadline
					}
					execution.SourceState = &claim
					meta = nil
				}
			} else if busy && meta != nil {
				// Pressure can rise between reservation and detached worker startup.
				meta.Phase = "queued"
				execution.Admission = meta
				execution.SourceState = stringPointer("admission_wait")
				retainNativeOwner(&execution)
				execution.Observation.ObservedAt = now
			} else {
				// A previous-release parent already fixed its deadline and
				// did not advertise a provider queue.
				meta = nil
			}
			execution, err = journal.UpdateExecution(context.Background(), execution, execution.Revision)
		}
	}
	if err != nil {
		journal.Close()
		return mapStoreError("create execution", err)
	}
	if opts.admissionRecorded != nil {
		*opts.admissionRecorded = true
	}
	if opts.admissionReused != nil {
		*opts.admissionReused = reused
	}
	if reused && opts.reservedExecution.IsZero() {
		journal.Close()
		if opts.detachNative {
			return a.collectDelegation(ctx, renderer, c, execution, delegateOptions{detachedReceipt: true}, true)
		}
		if opts.started != nil {
			opts.started(execution, true)
		}
		return writeExecution(renderer, execution, "run")
	}
	// bbolt takes a process-wide writer lock. Do not hold it for the lifetime of
	// a native child: status/subscription commands and the callback supervisor
	// must be able to observe the execution while it is running.
	leasePath := launchLeasePath(journal.Path(), execution.ID)
	journal.Close()
	if opts.admit != nil {
		if refusal := opts.admit(execution); refusal != nil {
			writeJournal, current, openProblem := a.openExecutionWrite(context.Background(), c, execution.ID)
			if openProblem != nil {
				return openProblem
			}
			_, finalizeErr := a.finalizeResult(context.Background(), c, writeJournal, current, adapter.Result{Success: false, State: adapter.StateCancelled, Error: refusal.Message, Data: map[string]any{"diagnostic_code": admissionRefusedSource, "terminal_source_state": admissionRefusedSource}}, a.now().UTC(), opts.noStoreResult)
			if finalizeErr == nil && mutation.Enabled() {
				finalizeErr = writeJournal.ClearMutation(context.Background(), mutation)
			}
			writeJournal.Close()
			if finalizeErr != nil {
				return mapStoreError("record refused admission", finalizeErr)
			}
			a.anxRegisterTerminal(c, execution.ID)
			return refusal.WithDetail("execution_id", execution.ID.String())
		}
	}
	if opts.detachNative {
		// Parent preflight used the complete invocation. The private payload
		// carries the prompt separately, so the worker must attach it once.
		if inlinePromptFlag != "" && len(opts.argv) > 0 {
			opts.argv[len(opts.argv)-1] = inlinePromptFlag
		} else if promptArgs > 0 {
			opts.argv = opts.argv[:len(opts.argv)-promptArgs]
		}
		return a.startReservedDetachedNative(ctx, renderer, c, opts, execution)
	}
	// The same cancel spool covers queueing and the native child.
	cancels := a.openCancelInbox(c, execution.ID)
	defer closeCancelInbox(cancels)
	ownerCtx, interruptOwner := context.WithCancel(ctx)
	defer interruptOwner()
	var slots *admission.Store
	var slot *admission.Queue
	if meta != nil {
		if opts.collectionWaiter {
			closeWaiter := a.registerWaiter(ownerCtx, c, execution.ID)
			defer closeWaiter()
			opts.collectionWaiter = false
		}
		if opts.started != nil && cancels != nil {
			opts.started(execution, false)
			opts.started = nil
		}
		waited, queue, problem := a.waitProviderAdmission(ownerCtx, c, execution, bucket, cancels, interruptOwner, opts.timeout, opts.recoveryClaimDeadline, opts.noStoreResult)
		if problem != nil {
			return problem
		}
		execution, slot = waited, queue
		defer slot.Close()
		warnings := admissionWarnings(execution.Admission)
		defer func() {
			if runProblem != nil {
				runProblem.Warnings = append(runProblem.Warnings, warnings...)
			}
		}()
		if slot != nil {
			slots, _ = a.admissionStore(c)
		}
	}
	if execution.Admission != nil {
		operationCtx = ownerCtx
		if execution.DeadlineAt != nil {
			var cancel context.CancelFunc
			operationCtx, cancel = context.WithDeadline(ownerCtx, *execution.DeadlineAt)
			defer cancel()
		}
	}
	if opts.collectionWaiter {
		closeWaiter := a.registerWaiter(operationCtx, c, execution.ID)
		defer closeWaiter()
	}

	launchCtx, interruptLaunch := context.WithCancel(operationCtx)
	defer interruptLaunch()
	launchRequest := adapter.LaunchRequest{Env: opts.env, Argv: opts.argv, Cwd: opts.cwd, Context: contextInput(c), DiscoveryWindow: 250 * time.Millisecond, StartOnly: true,
		ExecutionContext: &adapter.ExecutionContext{ExecutionID: execution.ID.String(), Adapter: execution.Adapter, HostID: execution.OriginHostID.String(), Labels: append([]string(nil), execution.Labels...), Authority: string(execution.Authority), Delegated: execution.Delegation != nil}}
	if execution.Adapter == "generic-process" && !opts.noStoreResult {
		launchRequest.OutputDir, _ = filepath.Abs(filepath.Dir(c.journalPath))
	}
	launchRequest.PromptDelivery, launchRequest.PromptArgs = promptDelivery, promptArgs
	if prompt != nil && (prompt.Delivery == "stdin" || prompt.Delivery == adapter.PromptDeliveryStream) {
		launchRequest.Stdin = prompt.Bytes
	}
	var childStarted, childBound bool
	if slot != nil {
		launchRequest.BeforeStart = slot.PrepareLaunch
	}
	if slot != nil || !opts.recoveryClaimDeadline.IsZero() {
		launchRequest.OnStarted = func(pid int) error {
			childStarted = true
			if slot == nil {
				return nil
			}
			err := slot.BindChild(pid)
			childBound = err == nil
			return err
		}
	}
	if !opts.recoveryClaimDeadline.IsZero() {
		launchRequest.BeforeStart = func(ctx context.Context) error {
			prelaunch, cancel := context.WithDeadline(ctx, opts.recoveryClaimDeadline)
			defer cancel()
			if err := recoveryClaimContextError(prelaunch, opts.recoveryClaimDeadline); err != nil {
				return err
			}
			if slot != nil {
				err := slot.PrepareLaunch(prelaunch)
				if cause := recoveryClaimContextError(prelaunch, opts.recoveryClaimDeadline); cause != nil {
					return cause
				}
				return err
			}
			return recoveryClaimContextError(prelaunch, opts.recoveryClaimDeadline)
		}
	}
	guardNativeStart(&launchRequest, leasePath)
	defer os.Remove(leasePath)
	var launch adapter.LaunchResult
	var launchErr error
	if execution.ReviewLog != "" {
		logPath := execution.ReviewLog
		launchErr = startReviewLog(launchCtx, execution, &launchRequest)
		if launchErr != nil {
			launchErr = errors.New("cannot create private review log")
		}
		defer func() {
			if runProblem != nil {
				runProblem.WithDetail("review_log", logPath)
			}
		}()
	}
	if launchErr == nil {
		launch, launchErr = runtime.Launch(launchCtx, launchRequest)
	}
	err = launchErr
	if err != nil && launchRequest.ReviewExit != nil {
		launchRequest.ReviewExit(adapter.ReviewDiagnostics{State: adapter.StateFailed})
	}
	if err != nil {
		if !childBound {
			// Start failed, or the native adapter reaped the child after a
			// failed OnStarted callback.
			slot.ChildReaped()
		}
		writeJournal, current, openProblem := a.openExecutionWrite(context.Background(), c, execution.ID)
		if openProblem != nil {
			return openProblem
		}
		failureState := adapter.StateFailed
		if launchInterrupted(err) {
			failureState = adapter.StateCancelled
		}
		if recoveryClaimLaunchExpired(launchCtx, opts.recoveryClaimDeadline, err, childStarted) {
			current.SourceState = stringPointer(openCodeRecoveryClaimExpired)
		}
		failed, finalizeErr := a.finalizeResult(context.Background(), c, writeJournal, current, nativeLaunchFailure(err, failureState), a.now().UTC(), opts.noStoreResult)
		writeJournal.Close()
		if finalizeErr != nil {
			return mapStoreError("record launch failure outcome", finalizeErr)
		}
		a.anxRegisterTerminal(c, failed.ID)
		if !opts.recoveryClaimDeadline.IsZero() && errors.Is(err, context.DeadlineExceeded) {
			return interruptedRunError(err, failed)
		}
		return mapAdapterError("launch failed", err).WithDetail("execution_id", failed.ID.String())
	}
	if opts.recoveryLaunched != nil {
		*opts.recoveryLaunched = true
	}
	// Native launches are same-process owned. Any return path must reap the
	// child, including journal or renderer failures, so foreground fan-out and
	// lock contention cannot leak a process group.
	ownedID := execution.ID // later failed journal assignments may return a zero execution
	defer func() {
		cancelErr := runtime.Cancel(context.Background(), adapter.CancelRequest{Ref: launch.Session.Ref, Signal: "term", Grace: nativeOwnerCancelGrace})
		if cancelErr == nil {
			slot.ChildReaped()
		}
		if runProblem != nil {
			runProblem = a.settleNativeOwnerError(c, runtime, launch.Session.Ref, ownedID, opts.noStoreResult, runProblem, cancelErr)
		}
	}()
	// This process owns the native child, so it is the only place a steering
	// request from another agentctl invocation can be applied. The inbox opens
	// before the execution is journaled as running, so a caller that sees a
	// running execution can already queue a request.
	inbox := a.openSteerInbox(c, execution)
	defer func() { a.closeSteerInbox(c, execution.ID, inbox) }()
	writeJournal, current, openProblem := a.openExecutionWriteOwnedContext(launchCtx, c, execution.ID)
	if openProblem != nil {
		return openProblem
	}
	execution, err = applySession(writeJournal, current, launch.Session, a.now().UTC())
	if err != nil {
		writeJournal.Close()
		return mapStoreError("record launched execution", err)
	}
	_ = os.Remove(leasePath)
	if opts.resumeSession != "" && nativeSessionID(execution) == "" {
		recordNativeSession(&execution, adapter.SourceRef{OpaqueID: opts.resumeSession})
		execution, err = writeJournal.UpdateExecution(context.Background(), execution, execution.Revision)
		if err != nil {
			writeJournal.Close()
			return mapStoreError("record resumed native session", err)
		}
	}
	startedPayload := map[string]any{"accepted": true}
	if execution.Admission != nil && execution.Admission.Warning != "" {
		startedPayload["admission_warning"] = execution.Admission.Warning
	}
	if err := appendSynthetic(context.Background(), writeJournal, execution, model.EventStarted, execution.State, startedPayload, "launch"); err != nil {
		writeJournal.Close()
		return mapStoreError("record started event", err)
	}
	writeJournal.Close()
	// ANX run-link start registration spools only — launch never waits on
	// ANX — and defers its flush to the terminal hook or an explicit flush.
	a.anxRegisterStart(c, execution)
	if opts.started != nil {
		opts.started(execution, false)
	}
	cursor := ""
	var approvalWaitSince *time.Time
	if nativeApprovalAttention(execution) {
		observed := execution.Observation.ObservedAt
		if observed.IsZero() {
			observed = a.now().UTC()
		}
		approvalWaitSince = &observed
	}
	nextRunnerHeartbeat := a.now().Add(nativeRunnerHeartbeatEvery)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !a.now().Before(nextRunnerHeartbeat) {
			writeJournal, current, openProblem = a.openExecutionWriteOwned(c, execution.ID)
			if openProblem != nil {
				return openProblem
			}
			execution, err = refreshRunnerLease(writeJournal, current, a.now().UTC())
			writeJournal.Close()
			if err != nil {
				return mapStoreError("refresh native runner lease", err)
			}
			nextRunnerHeartbeat = a.now().Add(nativeRunnerHeartbeatEvery)
		}
		nativeEvents, eventErr := runtime.Events(launchCtx, adapter.EventsRequest{Ref: launch.Session.Ref, Cursor: cursor})
		if eventErr == nil && len(nativeEvents) != 0 {
			approvalWaitSince = updateNativeApprovalWait(approvalWaitSince, nativeEvents, a.now().UTC())
			var terminal bool
			execution, terminal, openProblem = a.recordNativeEvents(c, execution, nativeEvents, &cursor, inbox, slots, bucket)
			if openProblem != nil {
				return openProblem
			}
			if terminal {
				return writeExecution(renderer, execution, "run")
			}
			nextRunnerHeartbeat = a.now().Add(nativeRunnerHeartbeatEvery)
		}
		result, resultErr := runtime.Result(launchCtx, adapter.ResultRequest{Ref: launch.Session.Ref})
		// Result exposes the current native reference even before completion.
		// Persist only a changed valid ID, before waiting for process cleanup.
		if resultErr == nil {
			execution, openProblem = a.observeNativeSession(c, execution, result.SessionRef)
			if openProblem != nil {
				return openProblem
			}
		}
		if resultErr == nil && terminalAdapterState(result.State) {
			// Codex exec runs headlessly with approvals disabled. A declined
			// command is terminal for agentctl even if the model could continue
			// with an explanation; stop and reap that process before returning.
			if nativeCommandDeclined(result) {
				if cancelErr := runtime.Cancel(context.Background(), adapter.CancelRequest{Ref: launch.Session.Ref, Signal: "term", Grace: nativeOwnerCancelGrace}); cancelErr != nil {
					_ = runtime.Cancel(context.Background(), adapter.CancelRequest{Ref: launch.Session.Ref, Signal: "kill"})
				}
			}
			// The structured stream may announce terminal state just before the
			// process exits. Reap the child before returning so a foreground run
			// never leaves an orphan behind. Keep renewing the runner lease while
			// waiting because some native CLIs perform lengthy exit cleanup after
			// emitting their terminal result.
			var waitProblem *output.Error
			execution, waited, waitErr, waitProblem := a.waitForNativeExitWithLease(launchCtx, c, runtime, launch.Session.Ref, execution)
			if waitProblem != nil {
				return waitProblem
			}
			if waitErr == nil {
				result = waited
			} else if !errors.Is(waitErr, context.Canceled) && !errors.Is(waitErr, context.DeadlineExceeded) {
				return mapAdapterError("wait for native process exit", waitErr).WithDetail("execution_id", execution.ID.String())
			}
			// Drain records that arrived between the last poll and terminal
			// result observation. The normalized terminal event remains owned by
			// CommitTerminalOutcome below, so native terminal records are skipped.
			if pending, pendingErr := runtime.Events(context.Background(), adapter.EventsRequest{Ref: launch.Session.Ref, Cursor: cursor}); pendingErr == nil && len(pending) != 0 {
				var terminal bool
				execution, terminal, openProblem = a.recordNativeEvents(c, execution, pending, &cursor, inbox, slots, bucket)
				if openProblem != nil {
					return openProblem
				}
				if terminal {
					return writeExecution(renderer, execution, "run")
				}
			}
			a.settleSteerInbox(c, execution.ID, inbox)
			writeJournal, current, openProblem = a.openExecutionWriteOwned(c, execution.ID)
			if openProblem != nil {
				return openProblem
			}
			if launchCtx.Err() == nil {
				scheduled := false
				if opts.scheduledRecovery != nil && waitErr == nil {
					current.OpenCodeRecovery, scheduled = a.planOpenCodeRecovery(c, writeJournal, current, result)
				}
				if !scheduled {
					parked, didPark, parkErr := a.parkNativeFailure(c, writeJournal, current, result)
					if parkErr != nil || didPark {
						writeJournal.Close()
						if parkErr != nil {
							return mapStoreError("park native transient failure", parkErr)
						}
						return writeExecution(renderer, parked, "run")
					}
				}
			}
			execution, err = a.finalizeResultConverging(context.Background(), c, writeJournal, current, result, a.now().UTC(), opts.noStoreResult)
			writeJournal.Close()
			if err != nil {
				return mapStoreError("record terminal result", err)
			}
			if opts.scheduledRecovery != nil && current.OpenCodeRecovery != nil && execution.OpenCodeRecoveryPending(a.now()) {
				*opts.scheduledRecovery = execution
			}
			a.anxRegisterTerminal(c, execution.ID)
			if launchCtx.Err() != nil && execution.State != model.StateCompleted {
				return interruptedRunError(launchCtx.Err(), execution)
			}
			// The native turn is reaped and terminal. A follow-up launched
			// by finishNativeTurn must acquire its own slot.
			settleNativeAdmissionAfterWait(slot, waitErr)
			return a.finishNativeTurn(launchCtx, renderer, c, execution)
		}
		if launchCtx.Err() == nil && nativeApprovalWaitExpired(approvalWaitSince, a.now()) {
			if cancelErr := runtime.Cancel(context.Background(), adapter.CancelRequest{Ref: launch.Session.Ref, Signal: "term", Grace: nativeOwnerCancelGrace}); cancelErr != nil {
				_ = runtime.Cancel(context.Background(), adapter.CancelRequest{Ref: launch.Session.Ref, Signal: "kill"})
			}
			// Wait out process-group exit before releasing admission or
			// collecting nested children.
			execution, _, waitErr, waitProblem := a.waitForNativeExitWithLease(launchCtx, c, runtime, launch.Session.Ref, execution)
			if waitProblem != nil {
				return waitProblem
			}
			settleNativeAdmissionAfterWait(slot, waitErr)
			if waitErr != nil && !errors.Is(waitErr, context.Canceled) && !errors.Is(waitErr, context.DeadlineExceeded) {
				return mapAdapterError("wait for native process exit", waitErr).WithDetail("execution_id", execution.ID.String())
			}
			a.settleSteerInbox(c, execution.ID, inbox)
			writeJournal, current, openProblem := a.openExecutionWriteOwned(c, execution.ID)
			if openProblem != nil {
				return openProblem
			}
			if current.State.Terminal() {
				writeJournal.Close()
				execution = current
			} else {
				timedOut := nativeApprovalWaitFailure(launch.Session.Ref, waitErr == nil)
				execution, err = a.finalizeResultConverging(context.Background(), c, writeJournal, current, timedOut, a.now().UTC(), opts.noStoreResult)
				writeJournal.Close()
				if err != nil {
					return mapStoreError("record native approval timeout", err)
				}
				a.anxRegisterTerminal(c, execution.ID)
			}
			return a.finishNativeTurn(launchCtx, renderer, c, execution)
		}
		// Apply steering only after this tick's observation. A late message
		// must not run on the loop before a completed result is recorded, and
		// a live-input write is serviced off this goroutine so a full pipe
		// cannot freeze heartbeats or cancellation.
		a.serviceSteerInbox(launchCtx, c, runtime, launch.Session.Ref, execution, inbox)
		a.serviceCancelInbox(cancels, interruptLaunch)
		select {
		case <-launchCtx.Done():
			last, _ := runtime.Result(context.Background(), adapter.ResultRequest{Ref: launch.Session.Ref})
			if !terminalAdapterState(last.State) {
				_ = runtime.Cancel(context.Background(), adapter.CancelRequest{Ref: launch.Session.Ref, Signal: "term", Grace: 5 * time.Second})
				last, _ = runtime.Result(context.Background(), adapter.ResultRequest{Ref: launch.Session.Ref})
			}
			// Cancellation or a deadline can race with the final structured
			// records. Preserve any assistant/diagnostic events already parsed
			// before committing the normalized terminal outcome.
			if pending, pendingErr := runtime.Events(context.Background(), adapter.EventsRequest{Ref: launch.Session.Ref, Cursor: cursor}); pendingErr == nil && len(pending) != 0 {
				var terminal bool
				execution, terminal, openProblem = a.recordNativeEvents(c, execution, pending, &cursor, inbox, slots, bucket)
				if openProblem != nil {
					return openProblem
				}
				if terminal {
					return writeExecution(renderer, execution, "run")
				}
			}
			if last.State != adapter.StateCompleted {
				message := "agentctl run cancelled"
				if errors.Is(launchCtx.Err(), context.DeadlineExceeded) {
					message = "agentctl run deadline elapsed"
				}
				cancelled := adapter.Result{Success: false, State: adapter.StateCancelled, Error: message, SessionRef: launch.Session.Ref}
				// An interrupted cloud turn keeps its thread ID: the thread can still hold work.
				if id := stringData(last.Data, "session_id"); id != "" && launchrecipe.CloudLaunch(execution.Adapter) {
					cancelled.Data = map[string]any{"session_id": id}
					// A cursor-cloud run keeps its run and what Cursor said to
					// the cancel, so an unconfirmed remote cancel stays visible.
					for _, key := range []string{"session_url", "run_id", "run_status", "remote_cancel", "branch", "pr_url"} {
						if value := stringData(last.Data, key); value != "" && execution.Adapter == "cursor-cloud" {
							cancelled.Data[key] = value
						}
					}
				}
				last = cancelled
			}
			a.settleSteerInbox(c, execution.ID, inbox)
			writeJournal, current, openProblem := a.openExecutionWriteOwned(c, execution.ID)
			if openProblem != nil {
				return openProblem
			}
			execution, err = a.finalizeResultConverging(context.Background(), c, writeJournal, current, last, a.now().UTC(), opts.noStoreResult)
			writeJournal.Close()
			if err != nil {
				return mapStoreError("record timed out execution", err)
			}
			a.anxRegisterTerminal(c, execution.ID)
			if execution.State == model.StateCompleted {
				return a.finishNativeTurn(launchCtx, renderer, c, execution)
			}
			return interruptedRunError(launchCtx.Err(), execution)
		case <-ticker.C:
		}
	}
}

func (a *app) recordNativeEvents(c common, execution model.Execution, nativeEvents []adapter.Event, cursor *string, inbox *steerInbox, slots *admission.Store, bucket admission.Bucket) (model.Execution, bool, *output.Error) {
	defer a.acknowledgeSteer(c, execution.ID, inbox, nativeEvents)
	// Bound a stream burst's exclusive file-lock tenure. Each event remains
	// atomic; a competing command may observe any committed prefix.
	const batchSize = 16
	for len(nativeEvents) > 0 {
		n := min(batchSize, len(nativeEvents))
		var terminal bool
		var problem *output.Error
		var sample admission.Sample
		execution, terminal, problem = a.recordNativeEventBatch(c, execution, nativeEvents[:n], cursor, &sample)
		if slots != nil && sample.Attempts > 0 && execution.Admission != nil {
			sample.At = a.now().UTC()
			adjustment, _, err := slots.Observe(context.Background(), execution.Admission.Bucket, bucket, sample)
			if err == nil {
				a.journalAdmissionAdjustment(context.Background(), c, execution, adjustment)
			}
		}
		if problem != nil || terminal {
			return execution, terminal, problem
		}
		nativeEvents = nativeEvents[n:]
		if len(nativeEvents) > 0 {
			time.Sleep(time.Millisecond)
		}
	}
	return execution, false, nil
}

func (a *app) recordNativeEventBatch(c common, execution model.Execution, nativeEvents []adapter.Event, cursor *string, sample *admission.Sample) (model.Execution, bool, *output.Error) {
	journal, current, problem := a.openExecutionWriteOwned(c, execution.ID)
	if problem != nil {
		return execution, false, problem
	}
	defer journal.Close()
	execution = current
	if execution.State.Terminal() {
		return execution, true, nil
	}
	for _, nativeEvent := range nativeEvents {
		if nativeEvent.Cursor != "" {
			*cursor = nativeEvent.Cursor
		}
		if nativeEvent.Kind == "terminal" {
			continue
		}
		writeEvent := a.nativeEventWriter
		if writeEvent == nil {
			writeEvent = appendNativeEvent
		}
		updated, appendErr := writeEvent(context.Background(), journal, execution, nativeEvent)
		if errors.Is(appendErr, store.ErrConflict) {
			latest, reloadErr := journal.GetExecution(context.Background(), execution.ID)
			if reloadErr != nil {
				return execution, false, mapStoreError("reload execution after native event conflict", reloadErr)
			}
			if latest.State.Terminal() {
				return latest, true, nil
			}
			execution = latest
			updated, appendErr = writeEvent(context.Background(), journal, execution, nativeEvent)
		}
		if errors.Is(appendErr, store.ErrTerminalConflict) {
			latest, reloadErr := journal.GetExecution(context.Background(), execution.ID)
			if reloadErr != nil {
				return execution, false, mapStoreError("reload terminal execution", reloadErr)
			}
			return latest, true, nil
		}
		if appendErr != nil {
			return execution, false, output.Wrap(output.CodeExecutionUnknown, "native event could not be recorded", false, appendErr).
				WithDetail("diagnostic_code", "native_event_write_failed").WithDetail("execution_id", execution.ID.String()).
				WithDetail("event_kind", nativeEvent.Kind).WithDetail("event_sequence", nativeEvent.Sequence).
				WithDetail("journal_error_class", nativeJournalErrorClass(appendErr)).WithDetail("journal_operation", nativeEventWriteStage(appendErr))
		}
		if execution.Admission != nil && updated.Revision != execution.Revision {
			countAdmissionAttempt(nativeEvent, sample)
		}
		execution = updated
	}
	return execution, false, nil
}

type nativeWaitOutcome struct {
	result adapter.Result
	err    error
}

func settleNativeAdmissionAfterWait(slot *admission.Queue, waitErr error) {
	if slot == nil || waitErr != nil {
		return
	}
	slot.ChildReaped()
	slot.Close()
}

func (a *app) waitForNativeExitWithLease(ctx context.Context, c common, runtime adapter.Adapter, ref adapter.SourceRef, execution model.Execution) (model.Execution, adapter.Result, error, *output.Error) {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan nativeWaitOutcome, 1)
	go func() {
		result, err := runtime.Wait(waitCtx, ref)
		done <- nativeWaitOutcome{result: result, err: err}
	}()
	heartbeat := time.NewTicker(nativeRunnerHeartbeatEvery)
	defer heartbeat.Stop()
	for {
		select {
		case outcome := <-done:
			return execution, outcome.result, outcome.err, nil
		case <-heartbeat.C:
			journal, current, problem := a.openExecutionWriteOwned(c, execution.ID)
			if problem != nil {
				return execution, adapter.Result{}, nil, problem
			}
			refreshed, err := refreshRunnerLease(journal, current, a.now().UTC())
			journal.Close()
			if err != nil {
				return execution, adapter.Result{}, nil, mapStoreError("refresh native runner lease while waiting for exit", err)
			}
			execution = refreshed
		}
	}
}

func interruptedRunError(err error, execution model.Execution) *output.Error {
	withExecution := func(problem *output.Error) *output.Error {
		if execution.ID.IsZero() {
			return problem
		}
		return withRecoveryChain(problem, execution).WithDetail("execution_id", execution.ID.String()).WithDetail("state", execution.State)
	}
	if errors.Is(err, context.Canceled) {
		problem := withExecution(output.Wrap(output.CodeExecutionCancelled, "run interrupted", false, err))
		if receipt := execution.CloudReceipt; receipt != nil && receipt.RemoteCancel != "" {
			problem = problem.WithDetail("remote_cancel", receipt.RemoteCancel)
		}
		return problem
	}
	return withExecution(output.Wrap(output.CodeTimeout, "run deadline elapsed", true, err))
}

func launchInterrupted(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var adapterErr *adapter.AdapterError
	return errors.As(err, &adapterErr) && (adapterErr.Code == adapter.ErrExecutionCancelled || adapterErr.Code == adapter.ErrTimeout)
}

func parseRun(args []string) (runOptions, *output.Error) {
	o := runOptions{}
	delimiter := -1
	for i, arg := range args {
		if arg == "--" {
			delimiter = i
			break
		}
	}
	if delimiter < 0 || delimiter == len(args)-1 {
		return o, output.NewError(output.CodeUsage, "run requires native argv after --", false)
	}
	for i := 0; i < delimiter; i++ {
		switch args[i] {
		case "--keep-local", "--work", "--state":
			flag := args[i]
			if i+1 >= delimiter || strings.TrimSpace(args[i+1]) == "" {
				return o, output.NewError(output.CodeUsage, flag+" requires a value", false)
			}
			i++
			value := strings.TrimSpace(args[i])
			switch flag {
			case "--keep-local":
				reason, problem := keepReason(value)
				if problem != nil {
					return o, problem
				}
				o.keepLocal = reason
			case "--state":
				o.state = value
			case "--work":
				o.work = value
			}
		case "--adapter":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--adapter requires a value", false)
			}
			i++
			o.adapter = args[i]
			o.adapterExplicit = true
		case "--cwd":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--cwd requires a value", false)
			}
			i++
			o.cwd = args[i]
		case "--idempotency-key":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--idempotency-key requires a value", false)
			}
			i++
			o.idempotencyKey = args[i]
		case "--execution-id":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--execution-id requires a value", false)
			}
			i++
			parsed, err := ids.ParseExecutionID(args[i])
			if err != nil {
				return o, output.Wrap(output.CodeUsage, "--execution-id must be a valid exec ID", false, err)
			}
			o.executionID = parsed
		case "--timeout":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--timeout requires a value", false)
			}
			i++
			duration, err := time.ParseDuration(args[i])
			if err != nil || duration <= 0 {
				return o, output.NewError(output.CodeUsage, "--timeout must be a positive duration", false)
			}
			o.timeout = duration
			o.timeoutSet = true
		case "--no-timeout":
			o.timeout = 0
			o.noTimeoutSet = true
		case "--prompt-file":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--prompt-file requires a value", false)
			}
			i++
			o.promptFile = args[i]
		case "--prompt-stdin":
			o.promptStdin = true
		case "--prompt-delivery":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--prompt-delivery requires argv or stdin", false)
			}
			i++
			o.promptDelivery = args[i]
		case "--task-contract":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--task-contract requires a JSON file", false)
			}
			i++
			o.taskContractFile = strings.TrimSpace(args[i])
			if o.taskContractFile == "" || o.taskContractFile == "-" {
				return o, output.NewError(output.CodeUsage, "--task-contract requires a file path; stdin is reserved for prompt delivery", false)
			}
		case "--label":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--label requires a value", false)
			}
			i++
			label := strings.TrimSpace(args[i])
			if problem := rejectExactLabel("run", label, o.labels); problem != nil {
				return o, problem
			}
			o.labels = append(o.labels, label)
		case "--anx-card":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--anx-card requires a value", false)
			}
			i++
			label, err := anxrun.ParseCardOverride(args[i])
			if err != nil {
				return o, output.NewError(output.CodeUsage, "--anx-card must be card:<slug> or <slug>; the anx.card.<slug> label is the recorded contract", false).WithDetail("flag", "--anx-card")
			}
			if problem := rejectExactLabel("run", label, o.labels); problem != nil {
				return o, problem
			}
			o.labels = append(o.labels, label)
		case "--background":
			return o, output.NewError(output.CodeUsage, "run --background is not supported; use delegate --detach for parent-independent structured native work, or dispatch for Multica-owned durable work", false).WithDetail("flag", "--background")
		case "--plan":
			o.plan = true
		case "--no-store-result":
			o.noStoreResult = true
		case "--allow-missing-result":
			o.allowMissingResult = true
		case "--allow-unreliable-result":
			o.allowUnreliableResult = true
		case "--issue":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--issue requires a value", false)
			}
			i++
			o.issue = args[i]
		case "--run":
			if i+1 >= delimiter {
				return o, output.NewError(output.CodeUsage, "--run requires a value", false)
			}
			i++
			o.run = args[i]
		default:
			return o, output.NewError(output.CodeUsage, "unknown run flag", false).WithDetail("flag", args[i])
		}
	}
	o.argv = append([]string(nil), args[delimiter+1:]...)
	if o.timeoutSet && o.noTimeoutSet {
		return o, output.NewError(output.CodeUsage, "--timeout and --no-timeout are mutually exclusive", false)
	}
	if o.promptFile != "" && o.promptStdin {
		return o, output.NewError(output.CodeUsage, "--prompt-file and --prompt-stdin are mutually exclusive", false)
	}
	if o.promptFile == "" && !o.promptStdin && o.promptDelivery != "" {
		return o, output.NewError(output.CodeUsage, "--prompt-delivery requires --prompt-file or --prompt-stdin", false)
	}
	if o.promptDelivery != "" && o.promptDelivery != "argv" && o.promptDelivery != "stdin" && o.promptDelivery != adapter.PromptDeliveryStream {
		return o, output.NewError(output.CodeUsage, "--prompt-delivery must be argv, stdin, or stream", false)
	}
	if (o.promptFile != "" || o.promptStdin) && o.promptDelivery == "" {
		o.promptDelivery = "argv"
	}
	if o.adapter == "" {
		o.adapter = inferAdapter(o.argv[0])
	}
	return o, nil
}

const (
	runLabelPatternText = "^[a-z][a-z0-9_.-]{0,127}$"
	maxExactLabels      = 16
)

func rejectExactLabel(command, value string, existing []string) *output.Error {
	index := len(existing)
	diagnostic := command + "_invalid_label"
	switch {
	case !validRunLabel(value):
		return delegateError(output.CodeUsage, diagnostic, fmt.Sprintf("%s label index %d must match %s", command, index, runLabelPatternText)).
			WithDetail("index", index).WithDetail("rule", "pattern").WithDetail("label", value)
	case containsArg(existing, value):
		return delegateError(output.CodeUsage, diagnostic, fmt.Sprintf("%s label index %d duplicates an earlier label", command, index)).
			WithDetail("index", index).WithDetail("rule", "duplicate").WithDetail("label", value)
	case len(existing) >= maxExactLabels:
		return delegateError(output.CodeUsage, diagnostic, fmt.Sprintf("%s label index %d exceeds the limit of %d distinct exact labels", command, index, maxExactLabels)).
			WithDetail("index", index).WithDetail("rule", "limit").WithDetail("label", value)
	default:
		return nil
	}
}

func validRunLabel(label string) bool {
	if label == "" || len(label) > 128 || label[0] < 'a' || label[0] > 'z' {
		return false
	}
	for _, ch := range label[1:] {
		if ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '.' || ch == '-' {
			continue
		}
		return false
	}
	return true
}

func (a *app) loadPrompt(opts runOptions) (*promptPayload, *output.Error) {
	return a.loadPromptForCommand("run", opts)
}

// Prompt source repairs must use the originating command's parser. Native
// delivery is caller-selected only for expert run; other commands resolve it.
func (a *app) loadPromptForCommand(command string, opts runOptions) (*promptPayload, *output.Error) {
	if opts.promptFile == "" && !opts.promptStdin {
		return nil, nil
	}
	var reader io.Reader
	payload := &promptPayload{Delivery: opts.promptDelivery}
	if len(opts.promptRepairArgv) == 0 && command == "run" {
		opts.promptRepairArgv = runPromptRepairArgv(opts)
	}
	if opts.promptStdin {
		if a.stdinIsTerminal != nil && a.stdinIsTerminal() {
			return nil, output.NewError(output.CodeUsage, "--prompt-stdin requires piped input", false)
		}
		if a.stdin == nil {
			return nil, output.NewError(output.CodeUsage, "--prompt-stdin has no input stream", false)
		}
		reader = a.stdin
		payload.Source = "stdin"
	} else {
		root := opts.cwd
		if root == "" {
			var err error
			root, err = os.Getwd()
			if err != nil {
				return nil, output.Wrap(output.CodeInternal, "resolve working directory", false, err)
			}
		}
		root, err := filepath.Abs(root)
		if err != nil {
			return nil, output.Wrap(output.CodeAuthorizationDenied, "resolve prompt working root", false, err)
		}
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, output.Wrap(output.CodeAuthorizationDenied, "resolve prompt working root", false, err).WithDetail("root", root)
		}
		path := opts.promptFile
		tilde := strings.HasPrefix(path, "~")
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		path, err = filepath.Abs(filepath.Clean(path))
		if err != nil {
			return nil, output.Wrap(output.CodeAuthorizationDenied, "resolve prompt file", false, err)
		}
		// The working root may already be canonical (delegate), while an
		// absolute prompt still names a system alias such as /var on macOS.
		// Compare canonical paths, then open below the resolved root without
		// following any path components that changed after resolution.
		originalPath := path
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, promptNotFoundError(command, opts, originalPath, opts.promptFile, tilde)
			}
			return nil, promptResolveError(command, opts, originalPath, err)
		}
		rel, err := filepath.Rel(resolvedRoot, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil, promptOutsideRootError(command, opts, originalPath, resolvedRoot)
		}
		// Root aliases are allowed; a prompt file itself must still be a
		// regular non-symlink, including when it would share a cache key.
		info, err := os.Lstat(originalPath)
		if err != nil || !info.Mode().IsRegular() {
			return nil, output.Wrap(output.CodeAuthorizationDenied, "prompt file must be regular and not a symlink", false, err).WithDetail("path", originalPath)
		}
		file, err := openRegularBelow(resolvedRoot, path)
		if err != nil {
			return nil, output.Wrap(output.CodeAuthorizationDenied, "open prompt file", false, err).WithDetail("path", path)
		}
		defer file.Close()
		reader = file
		payload.Source = "file"
		payload.Path = path
	}
	content, err := io.ReadAll(io.LimitReader(reader, maxPromptBytes+1))
	if err != nil {
		return nil, output.Wrap(output.CodeUsage, "read prompt", false, err)
	}
	if len(content) == 0 {
		return nil, output.NewError(output.CodeUsage, "prompt must not be empty", false)
	}
	if len(content) > maxPromptBytes {
		return nil, output.NewError(output.CodeUsage, "prompt exceeds 8 MiB limit", false).WithDetail("max_bytes", maxPromptBytes)
	}
	payload.Bytes = content
	sum := sha256.Sum256(content)
	payload.Digest = "sha256:" + hex.EncodeToString(sum[:])
	return payload, nil
}

// promptNotFoundError distinguishes a missing prompt file from a boundary
// refusal. A literal "~" is reported as an unexpanded shell path instead of a
// misleading permission failure.
func promptNotFoundError(command string, opts runOptions, path, requested string, tilde bool) *output.Error {
	message := "prompt file not found"
	details := map[string]any{"path": path, "requested_path": requested}
	stdinPath := path
	if tilde {
		message = "prompt file not found: the shell did not expand ~ in the path; pass an absolute path or $HOME/..."
		details["tilde_unexpanded"] = true
		if requested == "~" || strings.HasPrefix(requested, "~/") {
			// stdin_from is read by non-shell consumers, so it must be a concrete
			// path, never a "$HOME" placeholder.
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				stdinPath = filepath.Join(home, strings.TrimPrefix(requested, "~"))
				details["suggested_path"] = stdinPath
			}
		}
	}
	problem := output.NewError(output.CodeNotFound, message, false)
	for key, value := range details {
		problem.WithDetail(key, value)
	}
	if command == "fanout" {
		return withFanoutPromptRepair(problem)
	}
	problem.WithDetail("recommended_prompt_source", "stdin")
	// Only advertise a pipe-from-file repair whose source can actually be
	// opened (for example the resolved home path of a literal ~/ prompt). A
	// missing file has no executable repair; the caller must supply the prompt.
	if !readableRegularFile(stdinPath) {
		return problem.WithActions(promptHelpAction(command))
	}
	repair, action := promptStdinRepair(command, opts, stdinPath)
	problem.WithDetail("repair", repair)
	return problem.WithActions(action, promptHelpAction(command))
}

func promptResolveError(command string, opts runOptions, path string, cause error) *output.Error {
	problem := output.Wrap(output.CodeAuthorizationDenied, "resolve prompt file", false, cause).WithDetail("path", path)
	if command == "fanout" {
		return withFanoutPromptRepair(problem)
	}
	repair, action := promptStdinRepair(command, opts, path)
	return problem.WithDetail("recommended_prompt_source", "stdin").WithDetail("repair", repair).WithActions(action, promptHelpAction(command))
}

func promptHelpAction(command string) output.NextAction {
	return output.NextAction{Label: "Review " + command + " prompt sources", Argv: []string{"agentctl", "help", command}, Mutates: false, SideEffectClass: output.ReadOnly}
}

// promptStdinRepair returns the documented repair object and a copy-pasteable
// argv that reads the same file through --prompt-stdin. Argv stays a pure argv:
// the file to pipe in is a separate stdin_from field, never a shell redirect.
// For run, --prompt-stdin is inserted before the native "--" delimiter so it
// remains an agentctl flag. Mutation follows the parsed plan flag: an explicit
// plan stays read-only, and any other repair can launch work.
func promptStdinRepair(command string, opts runOptions, path string) (map[string]any, output.NextAction) {
	setFlags := map[string]string{"--prompt-stdin": ""}
	explanation := "prompt source selects how agentctl reads bytes; this command resolves native prompt delivery"
	preconditions := []string{"replace --prompt-file with --prompt-stdin and pipe the file into agentctl stdin"}
	if command == "run" {
		setFlags["--prompt-delivery"] = firstNonEmptyString(opts.promptDelivery, "argv")
		explanation = "prompt source selects how agentctl reads bytes; delivery selects how the native CLI receives them"
		preconditions = append(preconditions, "preserve --prompt-delivery and the native argv")
	}
	repair := map[string]any{
		"remove_flags":             []string{"--prompt-file"},
		"set_flags":                setFlags,
		"stdin_file":               path,
		"preserve_other_arguments": true,
		"explanation":              explanation,
	}
	argv := appendPromptStdinArgv(opts.promptRepairArgv, command)
	mutates, class := promptRepairEffect(command, opts.plan)
	action := output.NextAction{
		Label:           "Pipe the prompt from its current path",
		Argv:            argv,
		StdinFrom:       path,
		Mutates:         mutates,
		SideEffectClass: class,
		Preconditions:   append(preconditions, "stdin_from is not part of argv; pipe that file into the action's stdin"),
	}
	return repair, action
}

// runPromptRepairArgv rebuilds an expert run invocation from the parsed
// options, excluding the prompt source. Caller flags stay in front of "--"
// so a later stdin repair cannot fall into the native argv.
func runPromptRepairArgv(opts runOptions) []string {
	argv := []string{"agentctl", "run"}
	if !opts.executionID.IsZero() {
		argv = append(argv, "--execution-id", opts.executionID.String())
	}
	for _, label := range opts.labels {
		argv = append(argv, "--label", label)
	}
	if opts.taskContractFile != "" {
		argv = append(argv, "--task-contract", opts.taskContractFile)
	}
	if opts.adapter != "" {
		argv = append(argv, "--adapter", opts.adapter)
	}
	if opts.timeoutSet {
		argv = append(argv, "--timeout", opts.timeout.String())
	}
	if opts.noTimeoutSet {
		argv = append(argv, "--no-timeout")
	}
	if opts.cwd != "" {
		argv = append(argv, "--cwd", opts.cwd)
	}
	if opts.idempotencyKey != "" {
		argv = append(argv, "--idempotency-key", opts.idempotencyKey)
	}
	if opts.issue != "" {
		argv = append(argv, "--issue", opts.issue)
	}
	if opts.run != "" {
		argv = append(argv, "--run", opts.run)
	}
	if opts.plan {
		argv = append(argv, "--plan")
	}
	if opts.noStoreResult {
		argv = append(argv, "--no-store-result")
	}
	if opts.allowMissingResult {
		argv = append(argv, "--allow-missing-result")
	}
	if opts.allowUnreliableResult {
		argv = append(argv, "--allow-unreliable-result")
	}
	if opts.promptDelivery != "" {
		argv = append(argv, "--prompt-delivery", opts.promptDelivery)
	}
	argv = append(argv, "--")
	return append(argv, opts.argv...)
}

// nonPromptCommandArgv copies a parsed command argv with the prompt source
// removed. The caller's other flags stay in order. Values of value-taking
// flags are copied verbatim even when they look like prompt flags or "--".
func nonPromptCommandArgv(command string, args []string) []string {
	argv := []string{"agentctl", command}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		// Prompt-source flags are removed before value-flag handling so the
		// real prompt source is dropped while an identically named flag value
		// was already consumed by the previous iteration.
		switch arg {
		case "--prompt-file":
			if i+1 < len(args) {
				i++
			}
			continue
		case "--prompt-stdin":
			// Prompt source is replaced by the repair's own --prompt-stdin.
			continue
		}
		argv = append(argv, arg)
		if commandFlagTakesValue(command, arg) && i+1 < len(args) {
			i++
			argv = append(argv, args[i])
		}
	}
	return argv
}

// withResolvedCWD records the cwd delegate already resolved. A relative flag
// would otherwise depend on the shell that later runs the repair.
func withResolvedCWD(argv []string, cwd string) []string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if argv[i] == "--cwd" {
			argv[i+1] = cwd
			return argv
		}
	}
	return append(argv, "--cwd", cwd)
}

// appendPromptStdinArgv adds --prompt-stdin as an agentctl flag. Only run has
// a native "--" delimiter, so only run inserts before it; other commands append
// after their parsed flags so a flag-shaped value such as "--" stays a value.
func appendPromptStdinArgv(argv []string, command string) []string {
	if len(argv) == 0 {
		argv = []string{"agentctl", command}
	} else {
		argv = append([]string{}, argv...)
	}
	stdin := []string{"--prompt-stdin"}
	if command != "run" {
		return append(argv, stdin...)
	}
	for i, arg := range argv {
		if arg == "--" {
			out := append([]string(nil), argv[:i]...)
			out = append(out, stdin...)
			return append(out, argv[i:]...)
		}
	}
	return append(argv, stdin...)
}

// promptRepairEffect classifies the repaired command itself from the parsed
// plan flag, not from token shapes: a title or request key may literally be
// "--plan". Dispatch creates remote coordination work; other live repairs
// launch or steer native work.
func promptRepairEffect(command string, plan bool) (bool, output.SideEffectClass) {
	if plan {
		return false, output.ReadOnly
	}
	if command == "dispatch" {
		return true, output.RemoteCoordinationWrite
	}
	return true, output.ExternalSideEffect
}

// withFanoutPromptRepair points a fanout prompt failure at the manifest.
// Fanout has no --prompt-stdin flag; the path is a manifest field.
func withFanoutPromptRepair(problem *output.Error) *output.Error {
	problem.WithDetail("recommended_prompt_source", "file").WithDetail("repair", map[string]any{
		"manual_action":            "place the prompt file within the manifest directory and update the manifest's shared or child prompt_file field to that path",
		"preserve_other_arguments": true,
		"explanation":              "fanout reads prompt files from its manifest and does not accept --prompt-stdin",
	})
	action := promptHelpAction("fanout")
	action.Label = "Review fanout manifest prompt paths"
	action.Preconditions = []string{"keep every shared and child prompt_file within the manifest directory"}
	return problem.WithActions(action)
}

func promptOutsideRootError(command string, opts runOptions, path, root string) *output.Error {
	problem := output.NewError(output.CodeAuthorizationDenied, "prompt file must be within the "+command+" working root", false).
		WithDetail("path", path).
		WithDetail("root", root)
	if command == "fanout" {
		// Fanout's prompt paths are manifest fields, not command-line flags.
		return withFanoutPromptRepair(problem)
	}
	repair, action := promptStdinRepair(command, opts, path)
	problem.WithDetail("recommended_prompt_source", "stdin").WithDetail("repair", repair)
	return problem.WithActions(action, promptHelpAction(command))
}

func loadTaskContract(path string) (*taskContractPayload, *output.Error) {
	if path == "" {
		return nil, nil
	}
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, output.Wrap(output.CodeUsage, "resolve task contract", false, err)
	}
	file, err := openRegularNoFollow(absolute)
	if err != nil {
		return nil, output.Wrap(output.CodeAuthorizationDenied, "open task contract", false, err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxTaskContractBytes+1))
	if err != nil {
		return nil, output.Wrap(output.CodeUsage, "read task contract", false, err)
	}
	if len(body) > maxTaskContractBytes {
		return nil, output.NewError(output.CodeUsage, "task contract exceeds 64 KiB limit", false).WithDetail("max_bytes", maxTaskContractBytes)
	}
	if !utf8.Valid(body) {
		return nil, output.NewError(output.CodeUsage, "task contract must be valid UTF-8", false)
	}
	var contract model.TaskContract
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&contract); err != nil {
		return nil, output.Wrap(output.CodeUsage, "decode task contract", false, err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return nil, output.Wrap(output.CodeUsage, "decode task contract", false, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, output.Wrap(output.CodeUsage, "decode task contract fields", false, err)
	}
	var rawValue any
	if err := json.Unmarshal(body, &rawValue); err != nil {
		return nil, output.Wrap(output.CodeUsage, "decode task contract value", false, err)
	}
	if path, found := jsonNullPath(rawValue, ""); found {
		return nil, output.NewError(output.CodeUsage, "task contract fields must not be null", false).WithDetail("field", path)
	}
	if _, present := fields["objective_summary"]; present && contract.ObjectiveSummary == "" {
		return nil, output.NewError(output.CodeUsage, "objective_summary must not be empty when present", false)
	}
	if _, present := fields["side_effect_boundary"]; present && contract.SideEffectBoundary == "" {
		return nil, output.NewError(output.CodeUsage, "side_effect_boundary must not be empty when present", false)
	}
	if raw, present := fields["continuation"]; present {
		var continuationFields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &continuationFields); err != nil {
			return nil, output.Wrap(output.CodeUsage, "decode task contract continuation", false, err)
		}
		if _, present := continuationFields["same_session_required"]; !present {
			return nil, output.NewError(output.CodeUsage, "continuation requires same_session_required", false)
		}
	}
	if err := contract.ValidateInput(); err != nil {
		return nil, output.Wrap(output.CodeUsage, "invalid task contract", false, err)
	}
	canonical, err := callback.CanonicalJSON(contract)
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "canonicalize task contract", false, err)
	}
	sum := sha256.Sum256(canonical)
	return &taskContractPayload{Contract: contract, Digest: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

func jsonNullPath(value any, path string) (string, bool) {
	switch typed := value.(type) {
	case nil:
		if path == "" {
			path = "$"
		}
		return path, true
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			if foundPath, found := jsonNullPath(typed[key], childPath); found {
				return foundPath, true
			}
		}
	case []any:
		for i, item := range typed {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			if foundPath, found := jsonNullPath(item, childPath); found {
				return foundPath, true
			}
		}
	}
	return "", false
}

func taskContractValue(payload *taskContractPayload) *model.TaskContract {
	if payload == nil {
		return nil
	}
	value := payload.Contract
	value.ExpectedArtifactKinds = append([]string(nil), value.ExpectedArtifactKinds...)
	return &value
}

func taskContractDigest(payload *taskContractPayload) string {
	if payload == nil {
		return ""
	}
	return payload.Digest
}

func trailingAntigravityPrintFlag(adapterName string, argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	last := argv[len(argv)-1]
	// claude --cloud [description] takes the new session's prompt as the
	// option's value, so a leading '-' binds inline as --cloud=<prompt>.
	if (adapterName == "grok" && last == "-p") || (adapterName == "claude-cloud" && last == "--cloud") || (adapterName == "antigravity-cloud" && last == "-i") {
		return true
	}
	if last != "-p" && last != "--print" && last != "--prompt" {
		return false
	}
	if strings.EqualFold(adapterName, "antigravity") || strings.EqualFold(adapterName, "agy") {
		return true
	}
	return adapterName == "" && strings.EqualFold(filepath.Base(argv[0]), "agy")
}

func containsArg(argv []string, value string) bool {
	for _, arg := range argv {
		if arg == value {
			return true
		}
	}
	return false
}

func planConstraintDir(cwd string) string {
	if cwd != "" {
		return cwd
	}
	dir, err := os.Getwd()
	if err != nil {
		return cwd
	}
	return dir
}

func timeoutDescription(opts runOptions) any {
	if opts.timeout <= 0 {
		return "none"
	}
	return opts.timeout.String()
}

func cursorPlanMode(argv []string) bool {
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "--plan", "--mode=plan":
			return true
		case "--mode":
			if i+1 < len(argv) && strings.EqualFold(argv[i+1], "plan") {
				return true
			}
		}
	}
	return false
}

func inferAdapter(executable string) string {
	name := strings.ToLower(filepath.Base(executable))
	name = strings.TrimSuffix(name, ".exe")
	switch name {
	case "agy", "antigravity":
		return "antigravity"
	case "codex":
		return "codex"
	case "cursor", "cursor-agent":
		return "cursor"
	case "claude", "claude-code":
		return "claude"
	case "omp":
		return "omp"
	case "openclaw":
		return "openclaw"
	case "hermes":
		return "hermes"
	case "opencode":
		return "opencode"
	case "grok":
		return "grok"
	case "zcode":
		return "zcode"
	case "devin":
		return "devin"
	case "devin-cloud":
		return name
	default:
		return "generic-process"
	}
}

func parseRunWithConfig(args []string, c common) (runOptions, *output.Error) {
	opts, problem := parseRun(args)
	if problem != nil || opts.adapterExplicit {
		return opts, problem
	}
	resolution, err := configResolution(c)
	if err != nil {
		if errors.Is(err, config.ErrNotFound) && c.configPath == "" && c.configBundle == "" && c.profile == "" {
			return opts, nil
		}
		return opts, mapConfigError("read run adapter config", err)
	}
	_, profile, err := resolution.Config.ResolveProfile(c.profile)
	if err != nil {
		if c.profile == "" && errors.Is(err, config.ErrProfileMissing) {
			// Native runs do not require bootstrap/skills-only configs to
			// select a profile. Preserve the built-in inference from parseRun.
			return opts, nil
		}
		return opts, mapConfigError("resolve run adapter profile", err)
	}
	opts.adapter, problem = inferConfiguredAdapter(opts.argv[0], profile.Adapters)
	return opts, problem
}

// Exact/resolved paths outrank basename matches. Equal-strength matches across
// harnesses fail closed; aliases for the same harness are deduplicated.
func inferConfiguredAdapter(executable string, configured map[string]config.Adapter) (string, *output.Error) {
	resolved := resolvedRunExecutable(executable)
	best := 0
	matches := map[string]bool{}
	for name, entry := range configured {
		if entry.Executable == "" {
			continue
		}
		harness := strings.ToLower(strings.TrimSpace(name))
		switch harness {
		case "process", "generic", "generic-process":
			harness = "generic-process"
		default:
			var err error
			harness, err = launchrecipe.CanonicalHarness(name)
			if err != nil {
				continue
			}
		}
		if launchrecipe.CloudLaunch(harness) {
			continue
		}
		if harness == "claude-code" {
			harness = "claude"
		}
		rank := 0
		if executable == entry.Executable || resolved != "" && resolved == resolvedRunExecutable(entry.Executable) {
			rank = 2
		} else if filepath.Base(executable) == filepath.Base(entry.Executable) {
			rank = 1
		}
		if rank == 0 || rank < best {
			continue
		}
		if rank > best {
			matches = map[string]bool{}
			best = rank
		}
		matches[harness] = true
	}
	if len(matches) == 0 {
		return inferAdapter(executable), nil
	}
	candidates := make([]string, 0, len(matches))
	for name := range matches {
		candidates = append(candidates, name)
	}
	sort.Strings(candidates)
	if len(candidates) > 1 {
		return "", output.NewError(output.CodeAmbiguousReference, "configured executable matches multiple adapters; pass --adapter explicitly", false).
			WithDetail("diagnostic_code", "run_adapter_ambiguous").WithDetail("candidates", candidates)
	}
	return candidates[0], nil
}

func resolvedRunExecutable(executable string) string {
	path, err := exec.LookPath(executable)
	if err != nil {
		return ""
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func requireRunCapability(probe adapter.ProbeResult, required adapter.CapabilityName) *output.Error {
	for _, capability := range probe.Capabilities {
		if capability.Name != required {
			continue
		}
		if capability.Status != adapter.CapabilityUnavailable {
			return nil
		}
		problem := output.NewError(output.CodeCapabilityUnavailable, "required adapter capability is unavailable", false).WithDetail("capability", required)
		if capability.Reason != "" {
			problem = problem.WithDetail("reason", capability.Reason)
		}
		if mode, ok := capability.Constraints["required_output_mode"].(string); ok && mode != "" {
			problem = problem.WithDetail("required_output_mode", mode).
				WithDetail("diagnostic_code", "invocation_output_mode_required").
				WithActions(output.NextAction{Label: "Use the adapter's structured output mode", Argv: []string{"agentctl", "help", "run"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"pass the required structured-output flag in the exact native argv"}})
		}
		if requiredArgv, ok := capability.Constraints["required_argv"]; ok {
			problem = problem.WithDetail("required_argv", requiredArgv)
		}
		return problem
	}
	return output.NewError(output.CodeCapabilityUnavailable, "required adapter capability is unavailable", false).WithDetail("capability", required)
}

func (a *app) attachNative(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) != 1 {
		return output.NewError(output.CodeUsage, "usage: agentctl attach <portable-uri>", false)
	}
	uri, err := ids.ParseURI(args[0])
	if err != nil {
		return output.Wrap(output.CodeUsage, "invalid portable URI", false, err)
	}
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	defer journal.Close()
	host, err := journal.HostID(ctx)
	if err != nil {
		return mapStoreError("read origin host", err)
	}
	if host != uri.Host {
		return output.NewError(output.CodeDependencyUnavailable, "portable URI names another origin host", true).WithDetail("origin_host_id", uri.Host.String())
	}
	executions, err := journal.ListExecutions(ctx, false)
	if err != nil {
		return mapStoreError("resolve attached source", err)
	}
	wanted := uri.Segments[len(uri.Segments)-1].String()
	var matches []model.Execution
	for _, execution := range executions {
		if uri.Scheme == "agentctl" && execution.ID.String() == wanted {
			matches = append(matches, execution)
			continue
		}
		for _, binding := range execution.SourceBindings {
			if binding.AliasID.String() == wanted {
				matches = append(matches, execution)
				break
			}
		}
	}
	if len(matches) == 1 {
		return writeExecution(renderer, matches[0], "attach")
	}
	if len(matches) > 1 {
		return output.NewError(output.CodeAmbiguousReference, "portable URI matches multiple local executions", false).WithDetail("ref", args[0])
	}
	return output.NewError(output.CodeCapabilityUnavailable, "authority resolver for this portable URI is unavailable", false).WithDetail("scheme", uri.Scheme).WithDetail("ref", args[0])
}

func (a *app) cancelNative(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	ref, orphanIfGone, timeout, problem := parseCancel(args)
	if problem != nil {
		return problem
	}
	id, problem := parseExecutionRef(ref, c)
	if problem != nil {
		return problem
	}
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	execution, err := journal.GetExecution(ctx, id)
	_ = journal.Close()
	if err != nil {
		return mapStoreError("read execution", err)
	}
	if execution.RemoteForwarded() {
		return delegateError(output.CodeCapabilityUnavailable, "remote_cancel_unavailable", "remote-forwarded cancellation is not supported; use agentctl on the recorded remote host").WithDetail("execution_id", execution.ID.String()).WithDetail("remote", execution.Delegation.RemotePlan)
	}
	if orphanIfGone {
		return a.orphanNativeIfGone(ctx, renderer, c, execution.ID)
	}
	if execution.OpenCodeRecovery != nil {
		journal, problem = a.openWriteContext(ctx, c)
		if problem != nil {
			return problem
		}
		var physical ids.ExecutionID
		execution, err = journal.GetExecution(ctx, id)
		if err == nil {
			execution, physical, err = a.followOpenCodeRecovery(ctx, journal, execution)
		}
		if err == nil {
			execution, err = journal.GetExecution(ctx, physical)
		}
		stopped := err == nil && execution.OpenCodeRecoveryPending(a.now())
		if stopped {
			execution, err = stopOpenCodeRecovery(ctx, journal, execution, a.now().UTC())
		}
		journal.Close()
		if err != nil {
			return mapStoreError("cancel automatic recovery", err)
		}
		if stopped {
			return writeExecution(renderer, execution, "cancel", output.Warning{Code: "opencode_recovery_cancelled", Message: "Stopped the pending automatic OpenCode recovery"})
		}
		id = physical
	}
	if execution.State == model.StateCancelled && execution.Authority != model.AuthorityMultica {
		return writeExecution(renderer, execution, "cancel")
	}
	if execution.State.Terminal() {
		return output.NewError(output.CodeInvalidState, "terminal execution cannot be cancelled", false).WithDetail("execution_id", id.String()).WithDetail("state", execution.State)
	}
	if execution.NativeRecoveryParked() {
		cancelled, parkProblem := func() (model.Execution, *output.Error) {
			journal, problem = a.openWrite(c)
			if problem != nil {
				return model.Execution{}, problem
			}
			defer journal.Close()
			current, err := journal.GetExecution(ctx, id)
			if err != nil {
				return model.Execution{}, mapStoreError("reread parked execution", err)
			}
			all, err := journal.ListExecutions(ctx, false)
			if err != nil {
				return model.Execution{}, mapStoreError("read parked lineage", err)
			}
			if !current.NativeRecoveryParked() {
				return model.Execution{}, output.NewError(output.CodeConflict, "parked execution changed before cancellation", false)
			}
			for _, relative := range continuationSuccessors(all, continuationRoot(all, current)) {
				if relative.ID != id && !relative.State.Terminal() && !relative.NativeRecoveryParked() && !refusedAdmission(relative) {
					return model.Execution{}, output.NewError(output.CodeConflict, "a native recovery turn is active; cancel that turn instead", false).WithDetail("running_execution_id", relative.ID.String())
				}
			}
			cancelled, err := commitCancellation(ctx, journal, current, a.now().UTC(), func(next model.Execution) model.Execution {
				return a.checkChildExit(context.Background(), c, journal, next, a.now().UTC())
			})
			if err != nil {
				return model.Execution{}, mapStoreError("cancel parked execution", err)
			}
			return cancelled, nil
		}()
		if parkProblem != nil {
			return parkProblem
		}
		a.anxRegisterTerminal(c, cancelled.ID)
		return writeExecution(renderer, cancelled, "cancel")
	}
	if execution.Authority == model.AuthorityMultica {
		return a.cancelMulticaForward(ctx, renderer, c, execution, id)
	}
	if handled, problem := a.cancelThroughOwner(ctx, renderer, c, execution, timeout); handled {
		return problem
	}
	runtime, _, problem := a.runtimeAdapter(c, execution.Adapter, bindingOpaque(execution, "issue"), bindingOpaque(execution, "run"))
	if problem != nil {
		return problem
	}
	source := sourceRef(execution)
	if source.Empty() {
		return output.NewError(output.CodeCapabilityUnavailable, "execution has no exact native source binding", false).WithDetail("execution_id", id.String())
	}
	c.noteWrite()
	if err := runtime.Cancel(ctx, adapter.CancelRequest{Ref: source, Signal: "term", Grace: 5 * time.Second}); err != nil {
		// No owner is servicing a spool: it is gone, or predates this route.
		return mapAdapterError("native cancellation failed", err).WithDetail("execution_id", id.String()).WithActions(orphanIfGoneAction(id))
	}
	cancelled, cancelProblem := func() (model.Execution, *output.Error) {
		journal, problem = a.openWrite(c)
		if problem != nil {
			return model.Execution{}, problem
		}
		defer journal.Close()
		now := a.now().UTC()
		execution, err = commitCancellation(ctx, journal, execution, now, func(next model.Execution) model.Execution {
			return a.checkChildExit(context.Background(), c, journal, next, now)
		})
		if err != nil {
			return model.Execution{}, mapStoreError("record cancellation outcome", err)
		}
		return execution, nil
	}()
	if cancelProblem != nil {
		return cancelProblem
	}
	a.anxRegisterTerminal(c, cancelled.ID)
	return writeExecution(renderer, cancelled, "cancel")
}

func (a *app) cancelMulticaForward(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, id ids.ExecutionID) *output.Error {
	issue, issueBound := dispatchBindingOpaque(execution.SourceBindings, "multica_issue")
	run, runBound := dispatchBindingOpaque(execution.SourceBindings, "multica_run")
	if !issueBound || !runBound {
		message := "Multica cancel requires a journaled execution with bound issue and task"
		if !issueBound && !runBound {
			message = "there is no tracked Multica execution; raw Multica issues created outside agentctl are not journaled here"
		} else if !runBound {
			message = "Multica cancel requires a bound task (multica_run); the issue exists but no Multica task is bound yet"
		}
		return output.NewError(output.CodeCapabilityUnavailable, message, false).
			WithDetail("execution_id", id.String()).
			WithDetail("multica_issue_bound", issueBound).
			WithDetail("multica_run_bound", runBound)
	}
	runtime, _, problem := a.runtimeAdapter(c, execution.Adapter, issue, run)
	if problem != nil {
		return problem
	}
	profile, _ := dispatchBindingOpaque(execution.SourceBindings, "multica_profile")
	endpoint, _ := dispatchBindingOpaque(execution.SourceBindings, "multica_endpoint")
	workspace, _ := dispatchBindingOpaque(execution.SourceBindings, "multica_workspace")
	ref := adapter.SourceRef{
		Adapter: execution.Adapter, Kind: "multica_run", OpaqueID: run, Issue: issue, Run: run,
		Profile: profile, Endpoint: endpoint, Workspace: workspace,
	}
	c.noteWrite()
	if err := runtime.Cancel(ctx, adapter.CancelRequest{Ref: ref}); err != nil {
		return mapAdapterError("Multica cancel request failed", err).WithDetail("execution_id", id.String())
	}
	warnings := []output.Warning{{Code: "cancel_request_accepted", Message: "Multica accepted the cancel request; the remote run may still be stopping—use await or status to observe terminal state"}}
	return writeExecution(renderer, execution, "cancel", warnings...)
}

func commitCancellation(ctx context.Context, journal *store.Journal, execution model.Execution, now time.Time, childCheck ...func(model.Execution) model.Execution) (model.Execution, error) {
	for attempt := 0; attempt < 8; attempt++ {
		current, err := journal.GetExecution(ctx, execution.ID)
		if err != nil {
			return model.Execution{}, err
		}
		if current.State.Terminal() {
			return current, nil
		}
		next := current
		next.RecordProgress(now)
		next.State = model.StateCancelled
		next.Liveness = model.LivenessExited
		next.TerminalAt = &now
		next.UpdatedAt = now
		next.Observation = model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: now}
		if len(childCheck) > 0 {
			next = childCheck[0](next)
		}
		outcome := model.Outcome{SchemaVersion: model.SchemaVersion, ExecutionID: next.ID, Revision: 1, State: model.StateCancelled, Availability: model.OutcomeStored, RecordedAt: now, Source: next.Adapter, ResultRef: fmt.Sprintf("agentctl://%s/%s", next.OriginHostID, next.ID), Failure: &model.OutcomeFailure{Code: "execution_cancelled", Kind: "cancelled", Source: next.Adapter, Retryable: false, Message: "native execution cancelled"}}
		outcome.ChildExitRecheck = next.ChildExitRecheck
		outcome.UncollectedChildren = next.UncollectedChildren
		if next.ChildExitGuard != nil {
			outcome.ChildExitCheckError = next.ChildExitGuard.CheckError
		}
		payload := map[string]any{"result_available": true, "outcome_execution_id": next.ID.String(), "availability": outcome.Availability, "failure_code": outcome.Failure.Code}
		event, canonical, err := syntheticEvent(next, model.EventTerminal, model.StateCancelled, payload, "cancel", now)
		if err != nil {
			return model.Execution{}, err
		}
		stored, _, _, _, err := journal.CommitTerminalOutcome(ctx, next, current.Revision, outcome, event, canonical)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		return stored, err
	}
	return model.Execution{}, fmt.Errorf("%w: cancellation could not converge", store.ErrConflict)
}

func probeVersion(ctx context.Context, runtime adapter.Adapter, request adapter.ProbeRequest) (adapter.ProbeResult, error) {
	return probeVersionWithTimeout(ctx, runtime, request, runtime.Manifest().VersionProbeTimeout())
}

func probeVersionWithTimeout(ctx context.Context, runtime adapter.Adapter, request adapter.ProbeRequest, timeout time.Duration) (adapter.ProbeResult, error) {
	request.Timeout = timeout
	request.Fresh = true
	return runtime.Probe(ctx, request)
}

func (a *app) runtimeAdapter(c common, name, issue, run string) (adapter.Adapter, string, *output.Error) {
	switch name {
	case "agy", "antigravity":
		return adapter.NewAntigravity(), "", nil
	case "codex":
		return adapter.NewCodex(), "", nil
	case "cursor":
		return adapter.NewCursor(), "", nil
	case "claude", "claude-code":
		return adapter.NewClaudeCode(), "", nil
	case "omp":
		return adapter.NewOMP(), "", nil
	case "openclaw":
		return adapter.NewOpenClaw(), "", nil
	case "hermes":
		return adapter.NewHermes(), "", nil
	case "opencode":
		return adapter.NewOpenCode(), "", nil
	case "grok":
		return adapter.NewGrok(), "", nil
	case "zcode":
		return adapter.NewZCode(), "", nil
	case "devin":
		return adapter.NewDevin(), "", nil
	case "codex-cloud":
		return adapter.NewCodexCloud(), "", nil
	case "claude-cloud":
		return adapter.NewClaudeCloud(), "", nil
	case "antigravity-cloud":
		return adapter.NewAntigravityCloud(), "", nil
	case "cursor-cloud":
		return adapter.NewCursorCloud(), "", nil
	case "devin-cloud":
		return adapter.NewDevinCloud(), "", nil
	case "process", "generic", "generic-process":
		return adapter.NewGenericProcess(), "", nil
	case "multica":
		profileName, profile, problem := a.resolveProfile(c)
		if problem != nil {
			return nil, "", problem
		}
		if profile.Multica == nil {
			return nil, "", output.NewError(output.CodeNotFound, "selected profile has no Multica authority", false).WithDetail("profile", profileName)
		}
		m := profile.Multica
		return adapter.NewMultica(adapter.MulticaConfig{Binary: m.Executable, Profile: m.Profile, Endpoint: m.ServerURL, Workspace: m.WorkspaceID, Issue: issue, Run: run}), profileName, nil
	default:
		return nil, "", output.NewError(output.CodeUsage, "unknown adapter", false).WithDetail("adapter", name)
	}
}
func (a *app) resolveProfile(c common) (string, config.Profile, *output.Error) {
	resolution, err := configResolution(c)
	if err != nil {
		return "", config.Profile{}, output.Wrap(output.CodeNotFound, "load profile config", false, err).WithDetail("cause", err.Error())
	}
	name, profile, err := resolution.Config.ResolveProfile(c.profile)
	if err != nil {
		return "", config.Profile{}, output.Wrap(output.CodeNotFound, "resolve profile", false, err)
	}
	return name, profile, nil
}
func (a *app) openWrite(c common) (*store.Journal, *output.Error) {
	return a.openWriteContext(context.Background(), c)
}

// openWriteContext is openWrite with busy retries bounded by ctx.
func (a *app) openWriteContext(ctx context.Context, c common) (*store.Journal, *output.Error) {
	path, err := a.journalPath(c)
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "resolve journal path", false, err)
	}
	journal, err := openJournalWithBusyBudget(ctx, path, store.Options{OnCommit: c.noteWrite}, false, c.journalBusyBudget)
	if err != nil {
		return nil, mapStoreError("open journal", err)
	}
	return journal, nil
}

func (a *app) openExecutionWrite(ctx context.Context, c common, id ids.ExecutionID) (*store.Journal, model.Execution, *output.Error) {
	journal, problem := a.openWrite(c)
	if problem != nil {
		return nil, model.Execution{}, problem
	}
	execution, err := journal.GetExecution(ctx, id)
	if err != nil {
		journal.Close()
		return nil, model.Execution{}, mapStoreError("read live execution", err)
	}
	return journal, execution, nil
}

// openExecutionWriteOwned waits through transient process-lock contention. The
// caller owns a live native child, so returning ErrBusy would trigger cleanup
// and destroy useful work merely because another agentctl command briefly had
// the journal open.
func (a *app) openExecutionWriteOwned(c common, id ids.ExecutionID) (*store.Journal, model.Execution, *output.Error) {
	return a.openExecutionWriteOwnedContext(context.Background(), c, id)
}

func (a *app) openExecutionWriteOwnedContext(ctx context.Context, c common, id ids.ExecutionID) (*store.Journal, model.Execution, *output.Error) {
	path, err := a.journalPath(c)
	if err != nil {
		return nil, model.Execution{}, output.Wrap(output.CodeInternal, "resolve journal path", false, err)
	}
	// A child already exists. Give its session one bounded write attempt even
	// after cancellation so the normal completion path can record its receipt.
	lockTimeout := 2 * time.Second
	if ctx.Done() != nil {
		lockTimeout = 50 * time.Millisecond
	}
	for {
		journal, openErr := store.Open(path, store.Options{LockTimeout: lockTimeout, OnCommit: c.noteWrite})
		if openErr == nil {
			execution, getErr := journal.GetExecution(context.Background(), id)
			if getErr != nil {
				journal.Close()
				return nil, model.Execution{}, mapStoreError("read live execution", getErr)
			}
			return journal, execution, nil
		}
		if !errors.Is(openErr, store.ErrBusy) {
			return nil, model.Execution{}, mapStoreError("open journal for owned execution", openErr)
		}
		select {
		case <-ctx.Done():
			return nil, model.Execution{}, interruptedRunError(ctx.Err(), model.Execution{ID: id})
		case <-time.After(time.Duration(100+time.Now().UnixNano()%250) * time.Millisecond):
		}
	}
}

func capabilitySnapshot(probe adapter.ProbeResult) model.CapabilitySnapshot {
	backend := probe.BackendVersion
	items := make([]model.CapabilityItem, 0, len(probe.Capabilities))
	for _, item := range probe.Capabilities {
		var reason *string
		if item.Reason != "" {
			value := item.Reason
			reason = &value
		}
		items = append(items, model.CapabilityItem{Name: string(item.Name), Status: model.CapabilityStatus(item.Status), Source: item.Source, SemanticsVersion: item.SemanticsVersion, Constraints: item.Constraints, Reason: reason})
	}
	return model.CapabilitySnapshot{NegotiatedAt: probe.ProbedAt, AdapterVersion: probe.AdapterVersion, BackendVersion: &backend, Items: items}
}
func contextInput(c common) *adapter.ContextInput {
	if c.contextFile == "" {
		return nil
	}
	return &adapter.ContextInput{Path: c.contextFile, Required: false}
}
func mutationDigest(name, cwd string, argv, labels []string, noStoreResult bool, prompt *promptPayload, taskContract *taskContractPayload) (string, error) {
	promptDigest, promptDelivery := "", ""
	if prompt != nil {
		promptDigest, promptDelivery = prompt.Digest, prompt.Delivery
	}
	canonical, err := callback.CanonicalJSON(map[string]any{"adapter": name, "cwd": cwd, "argv": argv, "labels": labels, "no_store_result": noStoreResult, "prompt_sha256": promptDigest, "prompt_delivery": promptDelivery, "task_contract_sha256": taskContractDigest(taskContract)})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// nativeSessionBinding is the source binding that holds the native CLI's own
// session id. The launch binding is keyed by PID because the session id is
// usually reported after launch returns; a later `continue` needs the real id.
const nativeSessionBinding = "native_session"

// recordNativeSession retains the native session id as an opaque resume
// reference. It is operator-private and redacted from normal output.
func recordNativeSession(execution *model.Execution, ref adapter.SourceRef) bool {
	session := ref.OpaqueID
	if !validNativeSessionID(session) || (ref.PID != 0 && session == strconv.Itoa(ref.PID)) {
		return false
	}
	fingerprint := adapter.Fingerprint(execution.Adapter, nativeSessionBinding, session)
	for i := range execution.SourceBindings {
		if execution.SourceBindings[i].Kind == nativeSessionBinding {
			if execution.SourceBindings[i].OpaqueID != nil && *execution.SourceBindings[i].OpaqueID == session {
				return false
			}
			execution.SourceBindings[i].Fingerprint = fingerprint
			execution.SourceBindings[i].OpaqueID = &session
			return true
		}
	}
	alias, err := ids.New(ids.TypeSource)
	if err != nil {
		return false
	}
	execution.SourceBindings = append(execution.SourceBindings, model.SourceBinding{Kind: nativeSessionBinding, AliasID: alias, Fingerprint: fingerprint, OpaqueID: &session})
	return true
}

// observeNativeSession retains early native evidence in the existing private
// binding. It neither changes the execution identity nor admits continuation.
func (a *app) observeNativeSession(c common, execution model.Execution, ref adapter.SourceRef) (model.Execution, *output.Error) {
	candidate := execution
	candidate.SourceBindings = append([]model.SourceBinding(nil), execution.SourceBindings...)
	if execution.State.Terminal() || !recordNativeSession(&candidate, ref) {
		return execution, nil
	}
	journal, current, problem := a.openExecutionWriteOwned(c, execution.ID)
	if problem != nil {
		return execution, problem
	}
	defer journal.Close()
	if current.State.Terminal() || !recordNativeSession(&current, ref) {
		return current, nil
	}
	updated, err := journal.UpdateExecution(context.Background(), current, current.Revision)
	if err != nil {
		return execution, mapStoreError("record native session identity", err)
	}
	return updated, nil
}

func nativeSessionID(execution model.Execution) string {
	for _, binding := range execution.SourceBindings {
		if binding.Kind == nativeSessionBinding && binding.OpaqueID != nil {
			return *binding.OpaqueID
		}
	}
	return ""
}

func applySession(journal *store.Journal, execution model.Execution, session adapter.Session, now time.Time) (model.Execution, error) {
	retainNativeOwner(&execution)
	if execution.SourceState != nil && *execution.SourceState == "detached_worker_claimed" {
		execution.SourceState = nil
	}
	state := toModelState(session.State)
	liveness := toModelLiveness(session.Liveness)
	// A fast child may already be terminal when launch returns. Terminal state
	// is committed only with its outcome and terminal event below.
	if state.Terminal() {
		state = model.StateRunning
		liveness = model.LivenessAlive
	}
	changedState := execution.State != state
	execution.State = state
	execution.Liveness = liveness
	execution.UpdatedAt = now
	observedAt := session.Observation.ObservedAt
	if observedAt.IsZero() {
		observedAt = now
	}
	if changedState {
		execution.RecordProgress(observedAt)
	}
	leaseSeconds := nativeRunnerLeaseSeconds
	execution.Observation = model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: observedAt, FreshForSeconds: &leaseSeconds}
	started := session.StartedAt
	if !started.IsZero() {
		execution.StartedAt = &started
	}
	binding := session.Binding
	if binding.Fingerprint != "" {
		alias, err := ids.New(ids.TypeSource)
		if err != nil {
			return execution, err
		}
		opaque := binding.OpaqueID
		execution.SourceBindings = []model.SourceBinding{{Kind: binding.Kind, AliasID: alias, Fingerprint: binding.Fingerprint, OpaqueID: &opaque}}
	}
	recordNativeSession(&execution, session.Ref)
	if session.Launch != nil {
		execution.RetainLaunch(session.Launch.PID, session.Launch.StartedAt, session.Launch.StartTicks, session.Launch.PIDNamespaceIno, session.Launch.ProcfsPIDNamespaceIno)
	}
	return journal.UpdateExecution(context.Background(), execution, execution.Revision)
}

func refreshRunnerLease(journal *store.Journal, execution model.Execution, now time.Time) (model.Execution, error) {
	if execution.State.Terminal() {
		return execution, nil
	}
	leaseSeconds := nativeRunnerLeaseSeconds
	execution.Liveness = runnerLeaseLiveness(execution.State)
	execution.UpdatedAt = now
	execution.Observation = model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: now, FreshForSeconds: &leaseSeconds}
	return journal.UpdateExecution(context.Background(), execution, execution.Revision)
}

func runnerLeaseLiveness(state model.State) model.Liveness {
	switch state {
	case model.StateWaiting, model.StateAttention:
		return model.LivenessBlocked
	default:
		return model.LivenessAlive
	}
}
func (a *app) finalizeResult(ctx context.Context, c common, journal *store.Journal, execution model.Execution, result adapter.Result, now time.Time, noStoreResult bool) (model.Execution, error) {
	switch execution.Adapter {
	case "cursor", "claude-code", "omp":
		// A usable assistant fallback is already in Content at this boundary.
		if result.Success && result.State == adapter.StateCompleted && strings.TrimSpace(result.Content) == "" {
			result.Success, result.State = false, adapter.StateFailed
			result.Error = "native agent returned no answer"
			if result.Data == nil {
				result.Data = map[string]any{}
			}
			result.Data["diagnostic_code"] = "empty_terminal_result"
		}
	}
	if !execution.State.Terminal() && execution.State != toModelState(result.State) {
		execution.RecordProgress(now)
	}
	if execution.ProviderQueued() {
		meta := *execution.Admission
		meta.Phase, meta.Position, meta.HostLoad = "aborted", 0, nil
		execution.Admission = &meta
	}
	execution.State = toModelState(result.State)
	execution.Liveness = model.LivenessExited
	execution.TerminalAt = &now
	execution.UpdatedAt = now
	execution.Observation.ObservedAt = now
	execution.Observation.Integrity = model.IntegrityVerified
	if sourceState, ok := result.Data["terminal_source_state"].(string); ok && strings.TrimSpace(sourceState) != "" {
		sourceState = strings.TrimSpace(sourceState)
		execution.SourceState = &sourceState
	}
	recordNativeSession(&execution, result.SessionRef)
	if launchrecipe.CloudLaunch(execution.Adapter) {
		if id := stringData(result.Data, "session_id"); id != "" {
			execution.CloudReceipt = &model.CloudReceipt{SessionID: id, SessionURL: stringData(result.Data, "session_url")}
			if execution.Adapter == "cursor-cloud" {
				execution.CloudReceipt.RunID = stringData(result.Data, "run_id")
				execution.CloudReceipt.RunStatus = stringData(result.Data, "run_status")
				execution.CloudReceipt.RemoteCancel = stringData(result.Data, "remote_cancel")
				execution.CloudReceipt.Branch = stringData(result.Data, "branch")
				execution.CloudReceipt.PRURL = stringData(result.Data, "pr_url")
			}
			if execution.Delegation != nil && execution.Delegation.NativePlan != nil && execution.Delegation.NativePlan.Cloud != nil {
				target := execution.Delegation.NativePlan.Cloud
				execution.CloudReceipt.EnvironmentID, execution.CloudReceipt.Repo, execution.CloudReceipt.Account = target.EnvironmentID, target.Repo, target.Account
				if asyncCloudSession(execution.Adapter) {
					execution.CloudReceipt.RunTag = target.RunTag
					if target.Watch != nil {
						watch := cloneCloudWatch(*target.Watch)
						execution.CloudReceipt.Watch = &watch
					}
				}
			}
			if execution.Adapter == "antigravity-cloud" {
				execution.CloudReceipt.UVMID = stringData(result.Data, "uvm_id")
				execution.CloudReceipt.CloudProjectID = stringData(result.Data, "cloud_project_id")
				execution.CloudReceipt.CloudProjectName = stringData(result.Data, "cloud_project_name")
				execution.CloudReceipt.ClientConversationID = stringData(result.Data, "client_conversation_id")
			}
			if asyncCloudSession(execution.Adapter) {
				execution.CloudReceipt.Collection = model.CloudCollectionAsyncSession
			}
		}
	}
	if result.UsageWindow != nil {
		execution.UsageWindow = result.UsageWindow
	}
	if result.TokenUsage != nil {
		execution.TokenUsage = &model.TokenUsage{Input: result.TokenUsage.Input, Output: result.TokenUsage.Output, CacheRead: result.TokenUsage.CacheRead, CacheWrite: result.TokenUsage.CacheWrite, Reasoning: result.TokenUsage.Reasoning, Saturated: result.TokenUsage.Saturated}
	}
	execution = a.checkChildExit(ctx, c, journal, execution, now)
	if guard := execution.ChildExitGuard; guard != nil && guard.AutoContinue == "pending" &&
		execution.Adapter == "opencode" && openCodeCapacityFailure(result) {
		// Keep the outstanding-child receipt without sending another prompt
		// when backoff, the retry cap, or the deadline ruled out recovery.
		guard.AutoContinue = model.ChildExitOpenCodeRecoverySuppressed
	}
	outcome := buildOutcome(execution, result, now, noStoreResult)
	outcome.ChildExitRecheck = execution.ChildExitRecheck
	outcome.UncollectedChildren = execution.UncollectedChildren
	if execution.ChildExitGuard != nil {
		outcome.ChildExitCheckError = execution.ChildExitGuard.CheckError
	}
	payload := map[string]any{"result_available": outcome.Availability == model.OutcomeStored, "outcome_execution_id": execution.ID.String(), "availability": outcome.Availability}
	if outcome.Content != nil {
		payload["content_available"] = true
		payload["content_sha256"] = outcome.Content.SHA256
	}
	if outcome.Failure != nil {
		payload["failure_code"] = outcome.Failure.Code
	}
	for _, key := range []string{"diagnostic_code", "parse_diagnostic_code", "result_content_source", "terminal_source_state", "session_url"} {
		if value, ok := result.Data[key].(string); ok && strings.TrimSpace(value) != "" {
			payload[key] = value
		}
	}
	if execution.Adapter == "opencode" && outcome.Failure != nil && outcome.Failure.Code == "provider_capacity" {
		for _, key := range []string{"http_status", "retry_after_ms"} {
			if value, ok := nativeMetadataInt(result.Data[key]); ok {
				payload[key] = value
			}
		}
	}
	// ACP session settings the client verified, or the one it could not.
	for _, key := range []string{"acp_config", "acp_config_mismatch"} {
		if value, ok := result.Data[key].(map[string]any); ok && len(value) != 0 {
			payload[key] = value
		}
	}
	event, canonical, err := syntheticEvent(execution, model.EventTerminal, execution.State, payload, "result", now)
	if err != nil {
		return execution, err
	}
	updated, _, _, _, err := journal.CommitTerminalOutcome(ctx, execution, execution.Revision, outcome, event, canonical)
	return updated, err
}

func (a *app) finalizeResultConverging(ctx context.Context, c common, journal *store.Journal, execution model.Execution, result adapter.Result, now time.Time, noStoreResult bool) (model.Execution, error) {
	updated, err := a.finalizeResult(ctx, c, journal, execution, result, now, noStoreResult)
	if !errors.Is(err, store.ErrTerminalConflict) {
		return updated, err
	}
	latest, readErr := journal.GetExecution(ctx, execution.ID)
	if readErr != nil {
		return model.Execution{}, readErr
	}
	if latest.State.Terminal() {
		// Another process committed the terminal state; its registration hook
		// owns the run link. Re-enqueueing here would only duplicate work.
		return latest, nil
	}
	return model.Execution{}, err
}

func buildOutcome(execution model.Execution, result adapter.Result, now time.Time, noStoreResult bool) model.Outcome {
	outcome := model.Outcome{SchemaVersion: model.SchemaVersion, ExecutionID: execution.ID, Revision: 1, State: execution.State, RecordedAt: now, Source: execution.Adapter, ResultRef: fmt.Sprintf("agentctl://%s/%s", execution.OriginHostID, execution.ID), NativeExitCode: result.ExitCode}
	if noStoreResult {
		outcome.Availability = model.OutcomeOmittedByPolicy
	} else {
		content := result.Content
		if strings.TrimSpace(content) != "" {
			bounded, truncated := boundedOutcomeText(content, model.OutcomeInlineLimit)
			preview, _ := boundedOutcomeText(bounded, model.OutcomePreviewLimit)
			contentSource, _ := result.Data["result_content_source"].(string)
			item := &model.OutcomeContent{MediaType: "text/plain", Source: strings.TrimSpace(contentSource), Text: bounded, Preview: preview, Bytes: len(content), Truncated: truncated || result.ContentTruncated}
			if !item.Truncated {
				digest := sha256.Sum256([]byte(content))
				item.SHA256 = "sha256:" + hex.EncodeToString(digest[:])
			}
			outcome.Content = item
		}
		if strings.TrimSpace(result.Error) != "" || execution.State == model.StateFailed {
			nativeCode, _ := result.Data["native_code"].(string)
			if !model.ValidNativeFailureCode(nativeCode) {
				nativeCode = ""
			}
			diagnosticCode, _ := result.Data["diagnostic_code"].(string)
			raw := firstNonEmptyString(result.Error, failureMessageGeneric)
			code, kind, category, retryable := classifyOutcomeFailure(raw, diagnosticCode, nativeCode, execution.Adapter, stringData(result.Data, "failure_category"))
			structured, _ := result.Data["failure_structured"].(bool)

			stderrDiagnostic, _ := result.Data["stderr_diagnostic"].(*diagnostic.Stderr)
			if stderrDiagnostic != nil && stderrDiagnostic.Validate() != nil {
				stderrDiagnostic = nil
			}
			// A transport warning cannot turn a recorded cloud turn failure into a retry.
			explicitCloudFailure := execution.Adapter == "codex-cloud" && diagnosticCode == "cloud_turn_failed" &&
				stderrDiagnostic != nil && (stderrDiagnostic.Code == "stream_disconnected" || stderrDiagnostic.Code == "cloud_turn_active")
			if stderrDiagnostic != nil && !explicitCloudFailure && code == "native_execution_failed" && category == "" && nativeCode == "" {
				code, kind, category, retryable = classifyOutcomeFailure(stderrDiagnostic.Message(), stderrDiagnostic.Code, "", execution.Adapter, "")
			}
			if execution.Adapter == "zcode" && structured && category == "" && kind == "unknown" {
				// A structured provider error with no recognized classifier still
				// gets a visible, bounded generic provider reason.
				kind, category, retryable = "provider", "provider", false
			}
			message := allowlistedFailureMessage(model.OutcomeFailure{Code: code, Category: category, Source: execution.Adapter, NativeCode: nativeCode, Message: raw})
			message, _ = boundedOutcomeText(message, model.NativeFailureMessageLimit)
			// Older same-epoch readers validate stderr codes against a closed list.
			// Keep the specific failure code and the original line's hash and size.
			if stderrDiagnostic != nil && stderrDiagnostic.Code == "cloud_turn_active" {
				correlation := *stderrDiagnostic
				correlation.Code = "unclassified"
				stderrDiagnostic = &correlation
			}
			outcome.Failure = &model.OutcomeFailure{Code: code, Kind: kind, Source: execution.Adapter, Retryable: retryable, Message: message, Category: category, NativeCode: nativeCode, Stderr: stderrDiagnostic}
		}
		if outcome.Content != nil || outcome.Failure != nil {
			outcome.Availability = model.OutcomeStored
		} else {
			outcome.Availability = model.OutcomeUnavailableAtSource
			outcome.UnavailableReason = "native_answer_missing"
			if execution.Authority == model.AuthorityMultica {
				outcome.UnavailableReason = "multica_result_route_unavailable"
			}
		}
	}
	if !noStoreResult && execution.Adapter == "generic-process" && result.Data["diagnostic_code"] == "result_extraction_failed" {
		outcome.OutputRef, _ = result.Data["output_ref"].(string)
		outcome.OutputTruncated, _ = result.Data["output_truncated"].(bool)
		outcome.OutputCaptureError, _ = result.Data["output_capture_error"].(string)
	}
	return outcome
}

func boundedOutcomeText(value string, max int) (string, bool) {
	if len(value) <= max {
		return value, false
	}
	value = value[:max]
	for len(value) > 0 && !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value, true
}

const (
	failureMessageCapacity          = "Selected model is at capacity. Please try a different model."
	failureMessageOpenCodeRateLimit = "Provider rate limit (HTTP 429): retry later; switching models is not required."
	failureMessageTrust             = "workspace trust required"
	failureMessageAuth              = "authentication required"
	failureMessageCloudAuth         = "cloud launcher login is missing, expired or revoked; sign in with the launcher-scoped refresh command"
	failureMessageApproval          = "approval required"
	failureMessageQuota             = "quota or rate limit exceeded"
	failureMessageUnextracted       = "native process exited cleanly without an explicit structured terminal result"
	failureMessageOpenCode          = "opencode exited before emitting any event"
	failureMessageDetached          = "detached worker failed before native process start"
	failureMessageProbe             = "native version probe failed"
	failureMessageProbeTime         = "native version probe timed out; the host may be overloaded"
	failureMessageProbeKeys         = "native version probe requires an unlocked macOS login keychain"
	failureMessageJournalBusy       = "journal remained busy before native process start"
	failureMessageGeneric           = "native execution failed"
)

// allowlistedFailureMessage returns constant diagnostic templates. Legacy
// message_source=stderr never authorizes persisting or showing arbitrary text.
func allowlistedFailureMessage(failure model.OutcomeFailure) string {
	if failure.Source == "codex-cloud" && failure.Code == "stream_disconnected" {
		return diagnostic.CodexCloudDisconnectMessage
	}
	if failure.Source == "antigravity-cloud" {
		switch failure.Code {
		case "antigravity_cloud_pty_timeout":
			return "agy reported no cloud microVM in time; check for a running remote agent before retrying with a new request key"
		case "cloud_receipt_missing":
			return "agy exited without a launch receipt; check for a running remote agent before retrying with a new request key"
		}
	}
	if failure.Source == "zcode" && failure.Code == "provider_capacity" && failure.Category == "capacity" && zcodeUsageLimitFailure(failure) {
		return zcodeCapacityFailureMessage(failure.Message)
	}
	switch failure.Code {
	case nativeApprovalWaitDiagnostic:
		return "Native command approval remained unresolved for 10 minutes; the execution was cancelled."
	case nativeCommandDeclinedDiagnostic:
		return "Codex declined a command because headless approval is disabled; the execution was cancelled."
	case "cloud_lifecycle_dropped":
		return "Codex Cloud lifecycle evidence was lost. Inspect the remote thread before starting new work."
	case "codex_rollout_evidence_unavailable":
		return "Codex completed a turn, but its current rollout could not be verified."
	case "native_event_write_failed":
		return "native event recording failed; child reaped"
	case "native_owner_failed":
		return "native owner failed; child reaped"
	case "zcode_read_only_project_config_present":
		return "ZCode read_only launch refused: project configuration present"
	case "zcode_read_only_dotenv_present":
		return "ZCode read_only launch refused: dotenv present"
	case "zcode_read_only_slot_held":
		return "ZCode read_only launch refused: project config slot held"
	case "zcode_read_only_unavailable":
		return "ZCode read_only launch refused before process start; inspect launch error details"
	case "opencode_provider_invalid_request":
		return "OpenCode provider rejected the request"
	case "provider_capacity":
		// This OpenCode classification requires structured numeric HTTP 429.
		if failure.Source == "opencode" && failure.Category == "capacity" {
			return failureMessageOpenCodeRateLimit
		}
		return failureMessageCapacity
	case "workspace_trust_required":
		return failureMessageTrust
	case "authentication_required":
		return failureMessageAuth
	case adapter.ClaudeCloudAuthRequired, adapter.CodexCloudAuthRequired:
		return failureMessageCloudAuth
	case adapter.AntigravityCloudAuthRequired:
		return adapter.AntigravityCloudAuthMessage
	case adapter.AntigravityCloudOnboardingRequired:
		return adapter.AntigravityCloudOnboardingMessage
	case adapter.AntigravityCloudQuotaExhausted:
		return adapter.AntigravityCloudQuotaMessage
	case "approval_required":
		return failureMessageApproval
	case "quota_exceeded":
		return failureMessageQuota
	case "codex_git_repo_check_required", "model_not_found", "executable_not_found", "permission_denied", "network", "stream_disconnected", "cloud_turn_active", "invalid_arguments", "policy_refused":
		return (&diagnostic.Stderr{Code: failure.Code}).Message()
	case "result_extraction_failed":
		return failureMessageUnextracted
	case "opencode_exited_before_any_event":
		return failureMessageOpenCode
	case "detached_worker_start_failed":
		return failureMessageDetached
	case "native_version_probe_failed":
		return failureMessageProbe
	case "native_version_probe_timeout":
		return failureMessageProbeTime
	case "macos_login_keychain_locked":
		return failureMessageProbeKeys
	case "journal_busy":
		return failureMessageJournalBusy
	}
	nativeCode := failure.NativeCode
	if !model.ValidNativeFailureCode(nativeCode) {
		nativeCode = ""
	}
	code, _, category, _ := classifyOutcomeFailure(failure.Message, "", nativeCode, failure.Source, "")
	if failure.Category == "capacity" || category == "capacity" {
		return failureMessageCapacity
	}
	switch code {
	case "workspace_trust_required":
		return failureMessageTrust
	case "authentication_required":
		return failureMessageAuth
	case "approval_required":
		return failureMessageApproval
	case "quota_exceeded":
		return failureMessageQuota
	case "result_extraction_failed":
		return failureMessageUnextracted
	default:
		return failureMessageGeneric
	}
}

// zcodeUsageLimitFailure reports whether a ZCode capacity outcome is proven to
// be the provider's usage limit (code 1308 or the normalized usage-limit
// message). Other capacity outcomes, such as provider overload or outcomes
// stored by earlier versions, keep the generic capacity wording.
func zcodeUsageLimitFailure(failure model.OutcomeFailure) bool {
	return failure.NativeCode == "1308" || strings.HasPrefix(failure.Message, "ZCode provider usage limit reached")
}

func zcodeCapacityFailureMessage(raw string) string {
	const (
		base   = "ZCode provider usage limit reached"
		prefix = base + "; resets "
	)
	reset := strings.TrimPrefix(raw, prefix)
	if reset == raw {
		return base
	}
	if _, err := time.Parse("2006-01-02 15:04:05", reset); err != nil {
		return base
	}
	return prefix + reset
}

func withAllowlistedFailure(outcome model.Outcome) model.Outcome {
	if outcome.Failure == nil {
		return outcome
	}
	failure := *outcome.Failure
	failure.MessageSource = ""
	failure.Message = allowlistedFailureMessage(failure)
	if failure.Category != "" || failure.NativeCode != "" {
		failure.Message, _ = boundedOutcomeText(failure.Message, model.NativeFailureMessageLimit)
	}
	outcome.Failure = &failure
	return outcome
}

func stringData(data map[string]any, key string) string { value, _ := data[key].(string); return value }

// localCompletionDiagnostic reports failures assigned by the adapter's own
// completion or extraction checks. They describe how the native result was
// assembled, so retry metadata must not relabel them as provider capacity.
func localCompletionDiagnostic(code string) bool {
	switch code {
	case "incomplete_terminal_result", "empty_terminal_result", "result_extraction_failed":
		return true
	default:
		return false
	}
}

func classifyOutcomeFailure(message, diagnosticCode, nativeCode, harness, providerCategory string) (string, string, string, bool) {
	// A remote agent may be running after these, so they keep their own code
	// and recovery text, and are never retried automatically.
	if harness == "antigravity-cloud" {
		switch diagnosticCode {
		case "antigravity_cloud_pty_timeout":
			return diagnosticCode, "timeout", "", false
		case "cloud_receipt_missing":
			return diagnosticCode, "observation", "", false
		}
	}
	switch diagnosticCode {
	case nativeApprovalWaitDiagnostic:
		return nativeApprovalWaitDiagnostic, "timeout", "permission", false
	case nativeCommandDeclinedDiagnostic:
		return nativeCommandDeclinedDiagnostic, "permission", "permission", false
	case "codex_rollout_evidence_unavailable", "cloud_lifecycle_dropped":
		return diagnosticCode, "observation", "", false
	case "opencode_provider_invalid_request":
		return diagnosticCode, "provider", "provider", false
	case "native_event_write_failed", "native_owner_failed", "detached_worker_start_failed":
		return diagnosticCode, "observation", "", false
	case "native_version_probe_failed", "journal_busy":
		return diagnosticCode, "observation", "", true
	case "native_version_probe_timeout":
		return diagnosticCode, "timeout", "", true
	case "macos_login_keychain_locked":
		return diagnosticCode, "authentication", "", true
	case adapter.ClaudeCloudAuthRequired, adapter.CodexCloudAuthRequired, adapter.CursorCloudAuthRequired:
		// Only the account owner's interactive sign-in clears it.
		return diagnosticCode, "authentication", "", false
	case adapter.AntigravityCloudAuthRequired:
		return diagnosticCode, "authentication", "", false
	case adapter.AntigravityCloudOnboardingRequired:
		return diagnosticCode, "configuration", "", false
	case adapter.AntigravityCloudQuotaExhausted:
		return diagnosticCode, "quota", "", false
	case cursorcloud.DiagnosticRepoNotConnected, cursorcloud.DiagnosticAccessUnavailable, cursorcloud.DiagnosticModelInvalid, cursorcloud.DiagnosticRequestInvalid, cursorcloud.DiagnosticReceiptMismatch, cursorcloud.DiagnosticAgentUnavailable:
		return diagnosticCode, "configuration", "", false
	case cursorcloud.DiagnosticQuotaExhausted:
		return diagnosticCode, "quota", "", true
	case cursorcloud.DiagnosticRateLimited:
		return diagnosticCode, "capacity", "capacity", true
	case cursorcloud.DiagnosticUpstreamError, cursorcloud.DiagnosticStatusUnavailable:
		return diagnosticCode, "network", "", true
	case cursorcloud.DiagnosticRunFailed, cursorcloud.DiagnosticRunCancelled, cursorcloud.DiagnosticAgentBusy, cursorcloud.DiagnosticFollowUpUncertain, cursorcloud.DiagnosticAPIError:
		// The remote run or agent holds the outcome; inspect it before retrying.
		return diagnosticCode, "provider", "provider", false
	case "policy_refused":
		return "policy_refused", "configuration", "", false
	case "zcode_read_only_unavailable", "zcode_read_only_project_config_present", "zcode_read_only_dotenv_present", "zcode_read_only_slot_held":
		return diagnosticCode, "configuration", "", false
	}
	if harness == "codex" && (diagnosticCode == "codex_git_repo_check_required" || message == (&diagnostic.Stderr{Code: "codex_git_repo_check_required"}).Message()) {
		return "codex_git_repo_check_required", "configuration", "", false
	}
	if diagnosticCode == "result_extraction_failed" {
		return "result_extraction_failed", "observation", "", false
	}
	if diagnosticCode == "opencode_exited_before_any_event" {
		return diagnosticCode, "observation", "", false
	}
	lower := strings.ToLower(message)
	switch {
	case diagnostic.AuthenticationRequired(message):
		return "authentication_required", "authentication", "", true
	case harness == "codex" && (nativeCode == "server_overloaded" || diagnostic.IsCodexCapacity(message)) || harness == "zcode" && (nativeCode == "1308" || providerCategory == "capacity") || harness == "opencode" && providerCategory == "capacity" && !localCompletionDiagnostic(diagnosticCode):
		return "provider_capacity", "capacity", "capacity", true
	case strings.Contains(lower, "workspace") && strings.Contains(lower, "trust"):
		return "workspace_trust_required", "permission", "", true
	case strings.Contains(lower, "model not found"):
		return "model_not_found", "configuration", "", false
	case strings.Contains(lower, "executable not found"):
		return "executable_not_found", "configuration", "", false
	case diagnostic.PolicyRefused(message) || strings.Contains(lower, "refused by wrapper or host policy"):
		return "policy_refused", "configuration", "", false
	case strings.Contains(lower, "permission denied"):
		return "permission_denied", "permission", "", false
	case harness == "codex-cloud" && diagnosticCode == "cloud_turn_active":
		return diagnosticCode, "provider", "", true
	case (harness == "codex" || harness == "codex-cloud") && diagnosticCode == "stream_disconnected":
		return diagnosticCode, "network", "", true
	case diagnostic.NetworkFailure(message):
		return "network", "network", "", true
	case strings.Contains(lower, "invalid native command arguments"):
		return "invalid_arguments", "configuration", "", false
	case strings.Contains(lower, "approval") || strings.Contains(lower, "permission"):
		return "approval_required", "approval", "", true
	case strings.Contains(lower, "quota") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "usage limit reached"):
		return "quota_exceeded", "quota", "", true
	}
	if nativeCode != "" {
		return "native_execution_failed", "provider", "provider", false
	}
	return "native_execution_failed", "unknown", "", false
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func syntheticEvent(execution model.Execution, kind model.EventKind, state model.State, payload map[string]any, source string, now time.Time) (model.Event, []byte, error) {
	projection := map[string]any{"authority_scope": execution.Authority, "execution_fingerprint": execution.ID.String(), "kind": kind, "source": source, "state": state}
	key, canonical, err := callback.SemanticDedupeKey(execution.Adapter, 1, projection)
	if err != nil {
		return model.Event{}, nil, err
	}
	stateValue := state
	event := model.Event{ExecutionID: execution.ID, OriginHostID: execution.OriginHostID, Ordering: model.OrderingObservation, Kind: kind, State: &stateValue, Authority: execution.Authority, Adapter: execution.Adapter, ObservedAt: now, DedupeKey: key, DedupeVersion: 1, Payload: payload}
	return event, canonical, nil
}
func appendSynthetic(ctx context.Context, journal *store.Journal, execution model.Execution, kind model.EventKind, state model.State, payload map[string]any, source string) error {
	projection := map[string]any{"authority_scope": execution.Authority, "execution_fingerprint": execution.ID.String(), "kind": kind, "source": source, "state": state}
	key, canonical, err := callback.SemanticDedupeKey(execution.Adapter, 1, projection)
	if err != nil {
		return err
	}
	var statePtr *model.State
	if kind == model.EventTerminal || state != "" {
		value := state
		statePtr = &value
	}
	event := model.Event{ExecutionID: execution.ID, OriginHostID: execution.OriginHostID, Ordering: model.OrderingObservation, Kind: kind, State: statePtr, Authority: execution.Authority, Adapter: execution.Adapter, ObservedAt: time.Now().UTC(), DedupeKey: key, DedupeVersion: 1, Payload: payload}
	_, _, err = journal.AppendEvent(ctx, event, canonical)
	return err
}
func appendNativeEvent(ctx context.Context, journal *store.Journal, execution model.Execution, native adapter.Event) (model.Execution, error) {
	kind := model.EventKind(native.Kind)
	switch kind {
	case model.EventStarted, model.EventProgress, model.EventAttention, model.EventArtifact, model.EventHealth, model.EventTerminal, model.EventPromoted, model.EventSuperseded:
	default:
		kind = model.EventProgress
	}
	state := toModelState(native.State)
	var statePtr *model.State
	if state != "" {
		statePtr = &state
	}
	ordering := model.Ordering(native.Ordering)
	if ordering == "" {
		ordering = model.OrderingObservation
	}
	var position *model.SourcePosition
	if ordering == model.OrderingSource || ordering == model.OrderingReconciled {
		value := native.Cursor
		if value == "" {
			value = strconv.FormatInt(native.Sequence, 10)
		}
		position = &model.SourcePosition{Kind: "native_sequence", Value: value}
	}
	payload := safeNativePayload(native.Payload)
	projection := map[string]any{"authority_scope": execution.Authority, "source_fingerprint": sourceRef(execution).Fingerprint, "kind": kind, "source_state": native.SourceState, "source_position": native.Cursor, "state": state, "payload": payload}
	if execution.Adapter == "opencode" && len(execution.Supersedes) != 0 {
		// OpenCode reuses the native session ID across turns, but each CLI
		// stream starts its event cursor from the beginning.
		projection["execution_fingerprint"] = execution.ID.String()
	}
	key, canonical, err := callback.SemanticDedupeKey(execution.Adapter, 1, projection)
	if err != nil {
		return model.Execution{}, &nativeEventWriteError{stage: "semantic_projection", cause: err}
	}
	observedAt := native.ObservedAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	event := model.Event{ExecutionID: execution.ID, OriginHostID: execution.OriginHostID, Ordering: ordering, SourcePosition: position, Kind: kind, State: statePtr, SourceState: stringPointer(native.SourceState), Authority: execution.Authority, Adapter: execution.Adapter, OccurredAt: native.OccurredAt, ObservedAt: native.ObservedAt, DedupeKey: key, DedupeVersion: 1, Payload: payload}
	event.ObservedAt = observedAt
	next := execution
	if state != "" && !state.Terminal() {
		next.State = state
	}
	if native.SourceState != "" {
		next.SourceState = stringPointer(native.SourceState)
	}
	if execution.Adapter == "opencode" && strings.HasPrefix(native.SourceState, "opencode.") {
		switch native.SourceState {
		case "opencode.retry":
			next.RateLimit = openCodeRateLimit(native.Payload)
		case "opencode.error":
			if status, ok := nativeMetadataInt(native.Payload["http_status"]); !ok || status != 429 {
				next.RateLimit = nil
			}
		case "opencode.step_finish":
			if pending, _ := native.Payload["provider_capacity_pending"].(bool); !pending {
				next.RateLimit = nil
			}
		case "opencode.reasoning":
			// Reconciliation can emit reasoning for a step that already failed.
		default:
			next.RateLimit = nil
		}
	}
	switch next.State {
	case model.StateWaiting, model.StateAttention:
		next.Liveness = model.LivenessBlocked
	case model.StateStarting, model.StateRunning:
		next.Liveness = model.LivenessAlive
	}
	// Any adapter progress event (including repeated Codex item.updated frames
	// and activity-source observations) advances progress_at. Runner lease
	// heartbeats go through refreshRunnerLease and health events carry
	// EventHealth, keeping liveness heartbeats separate from task progress.
	if kind != model.EventHealth && (kind == model.EventProgress || next.State != execution.State || !sameSourceState(next.SourceState, execution.SourceState)) {
		next.RecordProgress(observedAt)
	}
	freshFor := int(nativeEventFreshness / time.Second)
	next.UpdatedAt = observedAt
	next.Observation = model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: observedAt, FreshForSeconds: &freshFor}
	stored, _, _, err := journal.CommitObservedEvent(ctx, next, execution.Revision, event, canonical)
	if err != nil {
		return stored, &nativeEventWriteError{stage: "commit_observed_event", cause: err}
	}
	return stored, nil
}
func openCodeRateLimit(payload map[string]any) *model.NativeRateLimit {
	status, ok := nativeMetadataInt(payload["http_status"])
	if !ok || status != 429 {
		return nil
	}
	attempt, ok := nativeMetadataInt(payload["attempt"])
	if !ok || attempt < 1 {
		return nil
	}
	retryAfter, _ := nativeMetadataInt(payload["retry_after_ms"])
	rateLimit := &model.NativeRateLimit{Attempt: int(attempt), RetryAfterMS: retryAfter, HTTPStatus: int(status)}
	if value, ok := payload["provider_error_type"].(string); ok && len(value) <= 128 && !strings.ContainsAny(value, "\x00\r\n") {
		rateLimit.ProviderErrorType = value
	}
	if value, ok := payload["next_retry_at"].(string); ok {
		if next, err := time.Parse(time.RFC3339Nano, value); err == nil && !next.IsZero() {
			next = next.UTC()
			rateLimit.NextRetryAt = &next
		}
	}
	return rateLimit
}

func nativeMetadataInt(value any) (int64, bool) {
	switch number := value.(type) {
	case int:
		return int64(number), number >= 0
	case int64:
		return number, number >= 0
	case float64:
		integer := int64(number)
		return integer, number >= 0 && float64(integer) == number
	default:
		return 0, false
	}
}

func safeNativePayload(input map[string]any) map[string]any {
	output := map[string]any{}
	for _, key := range []string{"family", "type", "is_error", "status", "state", "subtype", "usage", "artifact_ref", "attention_kind", "diagnostic_code", "repair_action", "progress_phase", "acp_config", "attempt", "retry_after_ms", "next_retry_at", "provider_error_type", "http_status"} {
		if value, ok := input[key]; ok {
			output[key] = value
		}
	}
	return output
}
func sourceRef(execution model.Execution) adapter.SourceRef {
	if len(execution.SourceBindings) == 0 {
		return adapter.SourceRef{}
	}
	binding := execution.SourceBindings[0]
	ref := adapter.SourceRef{Adapter: execution.Adapter, Kind: binding.Kind, Fingerprint: binding.Fingerprint}
	if binding.OpaqueID != nil {
		ref.OpaqueID = *binding.OpaqueID
	}
	if pid, err := strconv.Atoi(ref.OpaqueID); err == nil {
		ref.PID = pid
	}
	for _, item := range execution.SourceBindings {
		if item.OpaqueID == nil {
			continue
		}
		switch {
		case strings.Contains(item.Kind, "project"):
			ref.Workspace = *item.OpaqueID
		case strings.Contains(item.Kind, "issue"):
			ref.Issue = *item.OpaqueID
		case strings.Contains(item.Kind, "run"):
			ref.Run = *item.OpaqueID
		}
	}
	return ref
}
func bindingOpaque(execution model.Execution, kind string) string {
	for _, binding := range execution.SourceBindings {
		if strings.Contains(binding.Kind, kind) && binding.OpaqueID != nil {
			return *binding.OpaqueID
		}
	}
	return ""
}
func terminalAdapterState(state adapter.State) bool {
	return state == adapter.StateCompleted || state == adapter.StateFailed || state == adapter.StateCancelled || state == adapter.StateOrphaned
}
func toModelState(state adapter.State) model.State          { return model.State(state) }
func toModelLiveness(value adapter.Liveness) model.Liveness { return model.Liveness(value) }
func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
func mapAdapterError(message string, err error) *output.Error {
	var adapterErr *adapter.AdapterError
	if errors.As(err, &adapterErr) {
		codes := map[adapter.ErrorCode]output.Code{adapter.ErrCapabilityUnavailable: output.CodeCapabilityUnavailable, adapter.ErrDependencyUnavailable: output.CodeDependencyUnavailable, adapter.ErrAuthenticationRequired: output.CodeAuthenticationRequired, adapter.ErrNotFound: output.CodeNotFound, adapter.ErrTimeout: output.CodeTimeout, adapter.ErrExecutionFailed: output.CodeExecutionFailed, adapter.ErrExecutionCancelled: output.CodeExecutionCancelled, adapter.ErrExecutionUnknown: output.CodeExecutionUnknown, adapter.ErrUsage: output.CodeUsage, adapter.ErrInvalidState: output.CodeInvalidState, adapter.ErrInternal: output.CodeInternal}
		code := codes[adapterErr.Code]
		if code == "" {
			code = output.CodeInternal
		}
		result := output.Wrap(code, message, adapterErr.Retryable, err)
		result.WithDetail("reason", adapterErr.Message)
		for key, value := range adapterErr.Details {
			result.WithDetail(key, value)
		}
		return result
	}
	return output.Wrap(output.CodeInternal, message, false, err)
}

var _ = fmt.Sprintf

func sameSourceState(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// readableRegularFile reports whether path is a regular file this process can
// open for reading, so a pipe repair is only advertised when it can run.
func readableRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = file.Close()
	return true
}
