package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// SSH authenticates and routes using the operator's configuration. One child
// per operation, no resident transport and no local native-adapter probes.
func sshDestination(profile config.Profile, host string) string {
	if profile.Route != nil {
		if value, ok := profile.Route.SSHHosts[host]; ok {
			return value
		}
	}
	return host
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
func remoteCommand(args ...string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// Drain bounded stdout and retain the diagnostic tail; never log stdin.
type sshCapture struct {
	bytes.Buffer
	limit          int
	tail, overflow bool
}

func (b *sshCapture) Write(p []byte) (int, error) {
	n := len(p)
	if b.Len()+n > b.limit {
		b.overflow = true
	}
	if b.tail {
		if n >= b.limit {
			b.Reset()
			_, _ = b.Buffer.Write(p[n-b.limit:])
		} else {
			if b.Len()+n > b.limit {
				b.Next(b.Len() + n - b.limit)
			}
			_, _ = b.Buffer.Write(p)
		}
	} else if remaining := b.limit - b.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.Buffer.Write(p)
	}
	return n, nil
}

// Preserve diagnostics through receipt validation as well as process failure.
type sshResponse struct {
	body           []byte
	diagnosticTail string
}

func (r sshResponse) problem(problem *output.Error) *output.Error {
	if problem != nil && r.diagnosticTail != "" {
		problem.WithDetail("remote_diagnostic_tail", r.diagnosticTail)
	}
	return problem
}
func (r sshResponse) result() (json.RawMessage, *output.Error) {
	raw, problem := remoteResult(r.body)
	return raw, r.problem(problem)
}
func (r sshResponse) receipt() (remoteReceipt, *output.Error) {
	receipt, problem := parseRemoteReceipt(r.body)
	return receipt, r.problem(problem)
}

// scopeRemoteCloudAuthError rewrites forwarded remote cloud sign-in actions so
// running them on the caller's host connects to destination instead of mutating
// a local account's credentials.
func scopeRemoteCloudAuthError(problem *output.Error, destination string) {
	if problem == nil || destination == "" {
		return
	}
	code, _ := problem.Details["diagnostic_code"].(string)
	if code != adapter.ClaudeCloudAuthRequired && code != adapter.CodexCloudAuthRequired {
		return
	}
	problem.WithDetail("remote_host", destination)
	for i := range problem.NextActions {
		action := &problem.NextActions[i]
		if len(action.Argv) == 0 {
			continue
		}
		action.Argv = []string{"ssh", "-t", "--", destination, remoteCommand(action.Argv...)}
		action.Label = "Sign the launcher's own account in again on " + destination + " (interactive; never copy credentials)"
		action.Preconditions = append(append([]string(nil), action.Preconditions...), "run on destination host "+destination)
	}
}

func sshStep(ctx context.Context, destination, command string, stdin []byte) (sshResponse, *output.Error) {
	binary := os.Getenv("AGENTCTL_SSH")
	if binary == "" {
		binary = "ssh"
	}
	cmd := exec.CommandContext(ctx, binary,
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=10",
		"-o", "ServerAliveCountMax=3",
		"--", destination, command)
	cmd.Stdin = bytes.NewReader(stdin)
	stdout := sshCapture{limit: 8 << 20}
	// Large enough to hold a full error document; diagnostics keep the last 4 KiB.
	stderr := sshCapture{limit: 1 << 20, tail: true}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	document, diagnostics := splitErrorDocument(stdout.Bytes(), stderr.Bytes())
	if len(diagnostics) > 4096 {
		diagnostics = diagnostics[len(diagnostics)-4096:]
	}
	tail := strings.ToValidUTF8(string(diagnostics), "�")
	annotate := func(problem *output.Error) *output.Error {
		if tail != "" {
			problem.WithDetail("remote_diagnostic_tail", tail)
		}
		return problem
	}
	if ctx.Err() != nil {
		code := output.CodeExecutionCancelled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = output.CodeTimeout
		}
		return sshResponse{}, annotate(output.NewError(code, "SSH operation interrupted; retry the same request key to recover admission", true))
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if exit.ExitCode() != 255 && (exit.ExitCode() == 127 || strings.Contains(strings.ToLower(tail), "command not found")) {
				return sshResponse{}, annotate(delegateError(output.CodeDependencyUnavailable, "delegate_remote_agentctl_missing", "remote agentctl is unavailable; bootstrap agentctl on the destination").WithActions(output.NextAction{Label: "Inspect bootstrap instructions", Argv: []string{"agentctl", "help", "bootstrap"}, SideEffectClass: output.ReadOnly}))
			}
			if exit.ExitCode() != 255 {
				if document != nil && document.Error.ExitCode == exit.ExitCode() && output.ExitCodeFor(document.Error.Code) == exit.ExitCode() {
					if document.Error.Details == nil {
						document.Error.Details = map[string]any{}
					}
					scopeRemoteCloudAuthError(document.Error, destination)
					return sshResponse{}, annotate(document.Error)
				}
				return sshResponse{}, annotate(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote command returned an invalid error receipt").WithDetail("remote_exit_code", exit.ExitCode()))
			}
		}
		return sshResponse{}, annotate(output.Wrap(output.CodeRemoteFailure, "SSH failed; retry the same request key", true, err))
	}
	if stdout.overflow {
		return sshResponse{}, annotate(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote output exceeds the bounded receipt limit"))
	}
	if !strings.HasPrefix(command, "umask ") {
		if _, problem := remoteResult(stdout.Bytes()); problem != nil {
			return sshResponse{}, annotate(problem)
		}
	}
	return sshResponse{body: stdout.Bytes(), diagnosticTail: tail}, nil
}

// splitErrorDocument finds the remote's full error document and the remaining
// diagnostics. Current releases write the document as one stderr line; earlier
// releases wrote it to stdout.
func splitErrorDocument(stdout, stderr []byte) (*output.ErrorDocument, []byte) {
	decode := func(raw []byte) *output.ErrorDocument {
		var document output.ErrorDocument
		if json.Unmarshal(raw, &document) != nil || document.OK || document.SchemaVersion != 1 || document.Error == nil {
			return nil
		}
		return &document
	}
	if document := decode(stdout); document != nil {
		return document, stderr
	}
	lines := bytes.SplitAfter(stderr, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if document := decode(lines[i]); document != nil {
			return document, bytes.Join(append(lines[:i:i], lines[i+1:]...), nil)
		}
	}
	return nil, stderr
}

func remoteResult(body []byte) (json.RawMessage, *output.Error) {
	var document struct {
		OK            bool            `json:"ok"`
		SchemaVersion int             `json:"schema_version"`
		Result        json.RawMessage `json:"result"`
	}
	if json.Unmarshal(body, &document) != nil || !document.OK || document.SchemaVersion != 1 || len(document.Result) == 0 || document.Result[0] != '{' {
		return nil, delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote agentctl returned an invalid receipt")
	}
	return document.Result, nil
}

type remoteReceipt struct {
	ReviewLog        string `json:"review_log"`
	HandoffContract  string `json:"handoff_contract"`
	ProgressReminder bool   `json:"progress_reminder,omitempty"`

	CloudReceipt  *model.CloudReceipt         `json:"cloud_receipt"`
	RecoveryChain []ids.ExecutionID           `json:"recovery_chain"`
	Admission     *model.ProviderAdmission    `json:"admission"`
	DeadlineAt    *time.Time                  `json:"deadline_at"`
	ID            ids.ExecutionID             `json:"id"`
	OriginHostID  ids.HostID                  `json:"origin_host_id"`
	State         model.State                 `json:"state"`
	Liveness      model.Liveness              `json:"liveness"`
	SourceState   string                      `json:"source_state"`
	RateLimit     *model.NativeRateLimit      `json:"rate_limit"`
	UpdatedAt     time.Time                   `json:"updated_at"`
	TerminalAt    *time.Time                  `json:"terminal_at"`
	Observation   *model.Observation          `json:"observation"`
	Resolved      model.DelegationTarget      `json:"resolved"`
	Capacity      *model.DelegationCapacity   `json:"capacity"`
	Continuation  *model.FollowUpContinuation `json:"continuation"`
	Provenance    struct {
		ConfigurationSHA256 string   `json:"configuration_sha256"`
		Defaulted           []string `json:"defaulted"`
	} `json:"provenance"`
}

func parseRemoteReceipt(body []byte) (remoteReceipt, *output.Error) {
	var receipt remoteReceipt
	raw, problem := remoteResult(body)
	if problem != nil {
		return receipt, problem
	}
	err := json.Unmarshal(raw, &receipt)
	_, idErr := ids.ParseExecutionID(receipt.ID.String())
	_, hostErr := ids.ParseHostID(receipt.OriginHostID.String())
	validState := false
	switch receipt.State {
	case model.StateCreated, model.StateStarting, model.StateRunning, model.StateWaiting, model.StateAttention, model.StateCompleted, model.StateFailed, model.StateCancelled, model.StateOrphaned:
		validState = true
	}
	validLiveness := receipt.Liveness == ""
	switch receipt.Liveness {
	case model.LivenessUnknown, model.LivenessAlive, model.LivenessBlocked, model.LivenessExited, model.LivenessUnreachable:
		validLiveness = true
	}
	validIntegrity := true
	if receipt.Observation != nil {
		switch receipt.Observation.Integrity {
		case model.IntegrityVerified, model.IntegrityDegraded, model.IntegrityConflicted, model.IntegrityUnknown:
		default:
			validIntegrity = false
		}
	}
	if err != nil || idErr != nil || hostErr != nil || !validState || !validLiveness || !validIntegrity ||
		!model.ValidOpenCodeRecoveryChain(receipt.RecoveryChain, receipt.ID) ||
		receipt.Admission.Validate() != nil || receipt.DeadlineAt != nil && receipt.DeadlineAt.IsZero() ||
		receipt.RateLimit != nil && receipt.RateLimit.Validate() != nil {
		return receipt, delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote receipt lacks a valid execution identity or state")
	}
	return receipt, nil
}

func (r remoteReceipt) projectReviewLog(execution *model.Execution) {
	if r.ReviewLog != "" {
		execution.ReviewLog = r.ReviewLog
	}
}

func (r remoteReceipt) projectOpenCodePause(execution *model.Execution) {
	if execution.Adapter == "opencode" && r.SourceState == "paused_capacity" &&
		r.State == model.StateAttention && r.Liveness == model.LivenessBlocked &&
		r.Observation != nil && r.Observation.Integrity == model.IntegrityVerified {
		execution.SourceState = &r.SourceState
		execution.RateLimit = r.RateLimit
	}
}

func remoteLaunchFlags(opts delegateOptions) []string {
	args := []string{"--prompt-stdin", "--detach"}
	if opts.plan {
		args = append(args, "--plan")
	}
	if opts.timeout > 0 {
		args = append(args, "--timeout", opts.timeout.String())
	}
	for _, label := range opts.labels {
		args = append(args, "--label", label)
	}
	return args
}

func (a *app) delegateRemote(ctx context.Context, renderer output.Renderer, c common, profile config.Profile, host string, request delegation.Request, requestBody, prompt []byte, opts delegateOptions, mutation contracts.MutationKey, replay ...model.Execution) (problem *output.Error) {
	defer func() {
		if problem != nil && len(replay) != 0 {
			problem = remoteErrorLocal(problem, replay[0])
		}
	}()
	if len(replay) != 0 {
		opts.parentID, opts.callerIdentity, opts.caller = replay[0].ParentExecutionID, replay[0].CallerIdentity, replay[0].Caller
	} else {
		var attributionProblem *output.Error
		opts.parentID, opts.callerIdentity, attributionProblem = a.launchAttribution(ctx, c)
		if attributionProblem != nil {
			return attributionProblem
		}
		opts.caller, attributionProblem = a.executionCaller()
		if attributionProblem != nil {
			return attributionProblem
		}
	}
	destination := sshDestination(profile, host)
	if len(replay) != 0 {
		destination = replay[0].Delegation.RemotePlan.SSHDestination
	}
	launch := a.remoteNativeCommand("agentctl", "delegate", "--output", "json", "--explain", "--cwd", opts.cwd)
	// mktemp creates a fresh 0700 directory; shared TMPDIR entries cannot
	// redirect the request write. Stage both file and inline JSON via stdin,
	// never in the shell command. Only the remote request key provides replay.
	stage, problem := sshStep(ctx, destination, `umask 077 && dir=$(mktemp -d "${TMPDIR:-/tmp}/agentctl-delegate.XXXXXXXXXX") && { cat > "$dir/request.json" && printf '%s\n' "$dir" || { rm -f -- "$dir/request.json"; rmdir -- "$dir"; exit 1; }; }`, requestBody)
	if problem != nil {
		return problem
	}
	dir := strings.TrimSuffix(string(stage.body), "\n")
	if len(dir) > 4096 || !path.IsAbs(dir) || !strings.HasPrefix(path.Base(dir), "agentctl-delegate.") || strings.ContainsAny(dir, "\x00\r\n") {
		return stage.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote staging directory is invalid"))
	}
	staged := shellQuote(dir + "/request.json")
	// Authorized routes are checked again during admission because the pool
	// can change between the route check and launch.
	args := append(remoteLaunchFlags(opts), "--authority", "native", "--journal-busy-budget", c.journalBusyBudget.String())
	if request.Selector.Pool != "" || opts.needsResultContent() {
		args = append(args, "--ssh-forwarded")
	}
	if opts.needsResultContent() {
		args = append(args, "--ssh-require-content")
	}
	command := func(flags []string) string {
		invoke := launch + " --request-file " + staged + " " + remoteCommand(flags...)
		// Let agentctl classify a missing cwd instead of masking it with cd.
		quotedCWD := shellQuote(opts.cwd)
		return "if [ -d " + quotedCWD + " ]; then cd " + quotedCWD + " && " + invoke + "; else " + invoke + "; fi"
	}
	cleanup := "rm -f -- " + staged + "; rmdir -- " + shellQuote(dir)
	trap := "trap " + shellQuote(cleanup) + " 0; "
	if request.Selector.Pool != "" && len(replay) == 0 {
		check := append(append([]string(nil), args...), "--ssh-check-route")
		if !opts.plan {
			check = append(check, "--plan")
		}
		// Keep the staged request on success for launch, and remove it on failure.
		route, problem := sshStep(ctx, destination, trap+command(check)+" && trap - 0", []byte("SSH route check"))
		if problem != nil {
			return problem
		}
		raw, problem := route.result()
		if problem != nil {
			return problem
		}
		var result struct {
			Checked bool `json:"route_checked"`
		}
		if json.Unmarshal(raw, &result) != nil || !result.Checked {
			return route.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote route check receipt is invalid"))
		}
	}
	if !opts.plan {
		c.noteWrite()
	}
	body, problem := sshStep(ctx, destination, trap+command(args), prompt)
	if problem != nil {
		return problem
	}
	if opts.plan {
		return writeRemotePlan(renderer, body, host, destination, true)
	}
	if len(replay) != 0 {
		receipt, problem := body.receipt()
		if problem != nil {
			return problem
		}
		remote := replay[0].Delegation.RemotePlan
		if receipt.ID != remote.ExecutionID || receipt.OriginHostID != remote.OriginHostID {
			return body.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote replay changed the admitted identity"))
		}
		return a.collectDelegation(ctx, renderer, c, replay[0], opts, true)
	}
	defer a.resumePendingUpdate(c)
	renderer = a.startAutomaticMaintenance(ctx, renderer, c)
	return a.recordRemote(ctx, renderer, c, host, destination, request.Selector, request.RequestKey, body, opts, mutation, nil)
}

func writeRemotePlan(renderer output.Renderer, body sshResponse, host, destination string, staged bool, source ...ids.ExecutionID) *output.Error {
	raw, problem := body.result()
	if problem != nil {
		return problem
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || fields["plan"] != true {
		return body.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote plan receipt is invalid"))
	}
	transport := map[string]any{"host": host, "ssh_destination": destination, "request_staged": staged, "journal_written": false}
	// A plan admits no local execution. Any remote replay identity belongs to
	// transport provenance, never to the caller's local handle namespace.
	for _, field := range []string{"id", "origin_host_id", "continues", "reused"} {
		if value, ok := fields[field]; ok {
			transport["remote_"+field] = value
		}
	}
	delete(fields, "id")
	delete(fields, "origin_host_id")
	fields["reused"] = false
	if len(source) != 0 {
		fields["continues"] = source[0]
	} else {
		delete(fields, "continues")
	}
	fields["transport"] = transport
	if staged {
		fields["side_effect_class"] = output.ExternalSideEffect
	}
	if err := renderer.Success(output.Success{Result: fields, Lines: []output.Line{{Lead: "delegate.plan", Fields: []output.Field{{Name: "host", Value: host}, {Name: "transport", Value: "ssh"}}}}}); err != nil {
		return output.Wrap(output.CodeInternal, "write remote plan", false, err)
	}
	return nil
}

func (a *app) recordRemote(ctx context.Context, renderer output.Renderer, c common, host, destination string, selector delegation.Selector, key string, body sshResponse, opts delegateOptions, mutation contracts.MutationKey, source *model.Execution) *output.Error {
	receipt, problem := body.receipt()
	if problem != nil {
		return problem
	}
	journaled := selector
	if selector.Pool != "" {
		// Match native pool admission's rollback-safe projection. Transport
		// still forwards the original selector and capacity stays remote-owned.
		journaled = pooledJournalSelector(selector, delegation.Entry{Harness: receipt.Resolved.Harness, Model: receipt.Resolved.Model})
	}
	requested, _ := json.Marshal(journalSelector(journaled))
	resolved := receipt.Resolved
	resolved.Host = host
	binding := &model.DelegationBinding{RemotePlan: &model.DelegationRemotePlan{Host: host, SSHDestination: destination, ExecutionID: receipt.ID, OriginHostID: receipt.OriginHostID}, RequestSHA256: mutation.InputDigest, ConfigurationSHA256: receipt.Provenance.ConfigurationSHA256, Requested: requested, RequestKey: key, Resolved: resolved, Defaulted: append([]string{}, receipt.Provenance.Defaulted...), Capacity: receipt.Capacity, Continuation: receipt.Continuation}
	binding.RemotePlan.HandoffContract = receipt.HandoffContract
	binding.RemotePlan.ProgressReminder = receipt.ProgressReminder
	if err := binding.Validate(); err != nil {
		return body.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote resolution binding is invalid"))
	}
	if resolved.Authority != model.AuthorityNative {
		return body.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote receipt must have native authority"))
	}
	now := a.now().UTC()
	state := receipt.State
	liveness := receipt.Liveness
	if liveness == "" {
		liveness = model.LivenessUnknown
	}
	execution := model.Execution{Authority: model.AuthorityNative, Adapter: resolved.Harness, Mode: model.ModeDirect, Acquisition: model.AcquisitionLaunched, State: state, Liveness: liveness, Labels: opts.labels, CWD: &opts.cwd, Delegation: binding, Capabilities: model.CapabilitySnapshot{AdapterVersion: "remote-receipt-v1", NegotiatedAt: now}, Observation: model.Observation{Source: model.ObservationStatusAPI, Integrity: model.IntegrityVerified, ObservedAt: now}}
	if state.Terminal() {
		execution.TerminalAt = &now
	}
	adapter.RecordUsageIdentity(&execution, nil, nil, "")
	execution.ReviewLog = receipt.ReviewLog
	execution.Admission = receipt.Admission
	execution.DeadlineAt = receipt.DeadlineAt
	if execution.DeadlineAt == nil && execution.Admission == nil && opts.timeout > 0 {
		deadline := now.Add(opts.timeout)
		execution.DeadlineAt = &deadline
	}
	if source != nil {
		execution.Supersedes = []ids.ExecutionID{source.ID}
		execution.CWD = source.CWD
	}
	execution.ParentExecutionID, execution.CallerIdentity, execution.Caller = opts.parentID, opts.callerIdentity, opts.caller
	journal, problem := a.openWriteContext(ctx, c)
	if problem != nil {
		return problem
	}
	execution, reused, err := journal.CreateExecution(ctx, execution, mutation)
	journal.Close()
	if err != nil {
		return mapStoreError("record remote admission", err)
	}
	if !execution.RemoteForwarded() || execution.Delegation.RemotePlan.ExecutionID != receipt.ID || execution.Delegation.RemotePlan.OriginHostID != receipt.OriginHostID {
		return delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote admission disagrees with the frozen local binding").WithDetail("execution_id", execution.ID.String())
	}
	opts.detachedReceipt = true
	return a.collectDelegation(ctx, renderer, c, execution, opts, reused)
}

func remoteErrorLocal(problem *output.Error, execution model.Execution) *output.Error {
	if problem == nil {
		return nil
	}
	problem.WithDetail("execution_id", execution.ID.String()).WithDetail("remote", execution.Delegation.RemotePlan)
	if execution.Adapter == "opencode" && problem.Code == output.CodeAttentionRequired && problem.Details["recovery_state"] == "paused_capacity" {
		problem.NextActions = remoteCheckpointActions(output.JSON, execution.ID)
		return problem
	}
	remote := execution.Delegation.RemotePlan
	for i := range problem.NextActions {
		for j, arg := range problem.NextActions[i].Argv {
			if arg == remote.ExecutionID.String() {
				problem.NextActions[i].Argv[j] = execution.ID.String()
			}
		}
	}
	return problem
}

func remoteCheckpointActions(mode output.Mode, id ids.ExecutionID) []output.NextAction {
	return []output.NextAction{
		{Label: "Read the remote parked failure", Argv: []string{"agentctl", "status", id.String(), "--output", string(mode)}, SideEffectClass: output.ReadOnly},
		checkpointRecoveryPlan(id),
	}
}

func remoteObservation(ctx context.Context, execution model.Execution, command string, flags []string) (remoteReceipt, *output.Error) {
	plan := execution.Delegation.RemotePlan
	args := append([]string{"agentctl", command, plan.ExecutionID.String(), "--output", "json", "--explain"}, flags...)
	body, problem := sshStep(ctx, plan.SSHDestination, remoteCommand(args...), nil)
	if problem != nil {
		return remoteReceipt{}, remoteErrorLocal(problem, execution)
	}
	receipt, problem := body.receipt()
	if problem == nil && (receipt.ID != plan.ExecutionID || receipt.OriginHostID != plan.OriginHostID ||
		(len(receipt.RecoveryChain) > 0 && execution.Adapter != "opencode")) {
		problem = delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote observation identity disagrees with admitted execution")
	}
	return receipt, remoteErrorLocal(body.problem(problem), execution)
}

func (a *app) statusRemote(ctx context.Context, renderer output.Renderer, execution model.Execution) *output.Error {
	receipt, problem := remoteObservation(ctx, execution, "status", nil)
	if problem != nil {
		return problem
	}
	receipt.projectReviewLog(&execution)
	execution.State = receipt.State
	execution.CloudReceipt = receipt.CloudReceipt
	execution.RecoveryChain = receipt.RecoveryChain
	if receipt.Admission != nil {
		execution.Admission, execution.DeadlineAt = receipt.Admission, receipt.DeadlineAt
	}
	if receipt.Liveness != "" {
		execution.Liveness = receipt.Liveness
	}
	if execution.State.Terminal() {
		now := a.now().UTC()
		execution.TerminalAt = &now
	}
	execution.Observation = model.Observation{Source: model.ObservationStatusAPI, Integrity: model.IntegrityVerified, ObservedAt: a.now().UTC()}
	if receipt.Observation != nil {
		execution.Observation.Integrity = receipt.Observation.Integrity
	}
	receipt.projectOpenCodePause(&execution)
	return writeExecutionReported(renderer, execution, "status", executionWriteOptions{failure: parkedOpenCodeRateLimitFailure(execution)})
}

// Remote await --content is raw text even in JSON mode. Collect metadata first,
// then the structured result, retaining the native content source and bounds.
func (a *app) observeRemoteTerminal(ctx context.Context, c common, execution model.Execution, flags []string) (model.Execution, *output.Error) {
	receipt, awaitProblem := remoteObservation(ctx, execution, "await", append(append([]string{}, flags...), "--journal-busy-budget", c.journalBusyBudget.String()))
	if awaitProblem != nil {
		switch awaitProblem.Code {
		case output.CodeExecutionFailed, output.CodeExecutionCancelled, output.CodeExecutionUnknown:
			var problem *output.Error
			receipt, problem = remoteObservation(ctx, execution, "status", []string{"--journal-busy-budget", c.journalBusyBudget.String()})
			if problem != nil {
				return execution, problem
			}
		default:
			return execution, awaitProblem
		}
	}
	if !receipt.State.Terminal() {
		return execution, remoteErrorLocal(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote await did not return terminal evidence"), execution)
	}
	return a.collectRemoteResult(ctx, c, execution, receipt, awaitProblem, false)
}

func (a *app) collectRemoteResult(ctx context.Context, c common, execution model.Execution, receipt remoteReceipt, awaitProblem *output.Error, background bool) (model.Execution, *output.Error) {
	plan := execution.Delegation.RemotePlan
	args := []string{"agentctl", "result", plan.ExecutionID.String(), "--output", "json", "--explain", "--allow-empty", "--journal-busy-budget", c.journalBusyBudget.String()}
	if background {
		// Never retry with an acknowledging read on older hosts.
		args = append(args, "--no-acknowledge")
	}
	body, problem := sshStep(ctx, plan.SSHDestination, remoteCommand(args...), nil)
	if problem != nil {
		return execution, remoteErrorLocal(problem, execution)
	}
	raw, problem := body.result()
	if problem != nil {
		return execution, remoteErrorLocal(problem, execution)
	}
	var result struct {
		Outcome model.Outcome `json:"outcome"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Outcome.ExecutionID != plan.ExecutionID || result.Outcome.State != receipt.State || result.Outcome.Validate() != nil || result.Outcome.Source != execution.Adapter || result.Outcome.ResultRef != fmt.Sprintf("agentctl://%s/%s", plan.OriginHostID, plan.ExecutionID) {
		return execution, remoteErrorLocal(body.problem(delegateError(output.CodeRemoteFailure, "delegate_remote_receipt_invalid", "remote result disagrees with admitted identity or terminal state")), execution)
	}
	journal, problem := a.openWriteContext(ctx, c)
	if problem != nil {
		return execution, problem
	}
	defer journal.Close()
	// Re-read after SSH: concurrent collectors converge on the one stored outcome.
	latest, err := journal.GetExecution(ctx, execution.ID)
	if err != nil {
		return execution, mapStoreError("read remote execution", err)
	}
	if latest.State.Terminal() {
		if latest.State != receipt.State {
			return execution, delegateError(output.CodeConflict, "delegate_remote_terminal_conflict", "remote terminal state conflicts with the collected outcome")
		}
		if _, err := journal.GetOutcome(ctx, latest.ID); err == nil {
			if awaitProblem != nil {
				withRecoveryChain(awaitProblem, latest).WithDetail("remote_terminal_collected", true)
			}
			return latest, awaitProblem
		} else if !errors.Is(err, store.ErrNotFound) {
			return execution, mapStoreError("read collected remote outcome", err)
		}
	}
	now := a.now().UTC()
	next := latest
	next.State, next.Liveness, next.UpdatedAt, next.TerminalAt = receipt.State, model.LivenessExited, now, &now
	next.ReviewLog = execution.ReviewLog
	receipt.projectReviewLog(&next)
	next.RecoveryChain = receipt.RecoveryChain
	next.CloudReceipt = receipt.CloudReceipt
	if receipt.Admission != nil {
		next.Admission, next.DeadlineAt = receipt.Admission, receipt.DeadlineAt
	}
	if receipt.TerminalAt != nil {
		next.TerminalAt = receipt.TerminalAt
	} else if execution.TerminalAt != nil {
		next.TerminalAt = execution.TerminalAt
	}
	next.Observation = model.Observation{Source: model.ObservationStatusAPI, Integrity: model.IntegrityVerified, ObservedAt: now}
	outcome := result.Outcome
	next.ChildExitRecheck = outcome.ChildExitRecheck
	outcome.ExecutionID = execution.ID
	outcome.ResultRef = fmt.Sprintf("agentctl://%s/%s", execution.OriginHostID, execution.ID)
	outcome.RecordedAt = now
	event, canonical, err := syntheticEvent(next, model.EventTerminal, next.State, map[string]any{"remote_execution_id": plan.ExecutionID.String(), "remote_origin_host_id": plan.OriginHostID.String()}, "remote-await", now)
	if err == nil {
		next, _, _, _, err = journal.CommitTerminalOutcome(ctx, next, latest.Revision, outcome, event, canonical)
	}
	if err != nil {
		return execution, mapStoreError("record remote terminal outcome", err)
	}
	if awaitProblem != nil {
		withRecoveryChain(awaitProblem, next).WithDetail("remote_terminal_collected", true)
	}
	return next, awaitProblem
}

// Allow the remote timeout receipt to arrive before cancelling a stalled SSH.
const remoteAwaitReportGrace = time.Second
const remoteReplayCollectionTimeout = 10 * time.Second

// waitRemoteTerminal bounds every SSH step in collection for all wait commands.
func (a *app) waitRemoteTerminal(ctx context.Context, c common, execution model.Execution, flags []string, deadline time.Time) (model.Execution, *output.Error) {
	if execution.State.Terminal() {
		journal, problem := a.openReadContext(ctx, c)
		if problem != nil {
			return execution, problem
		}
		_, err := journal.GetOutcome(ctx, execution.ID)
		journal.Close()
		if err == nil {
			return execution, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return execution, mapStoreError("read collected remote outcome", err)
		}
	}
	waitCtx := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(ctx, deadline.Add(remoteAwaitReportGrace))
		defer cancel()
	}
	execution, problem := a.observeRemoteTerminal(waitCtx, c, execution, flags)
	if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		timeout := remoteErrorLocal(outcomeError(output.CodeTimeout, "await deadline elapsed", execution), execution)
		if problem != nil {
			if tail, ok := problem.Details["remote_diagnostic_tail"]; ok {
				timeout.WithDetail("remote_diagnostic_tail", tail)
			}
		}
		return execution, timeout
	}
	return execution, problem
}

func (a *app) awaitRemote(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, flags []string, content bool, deadline time.Time) *output.Error {
	forwarded := []string{}
	for _, flag := range flags {
		if flag != "--content" {
			forwarded = append(forwarded, flag)
		}
	}
	execution, problem := a.waitRemoteTerminal(ctx, c, execution, forwarded, deadline)
	if problem != nil {
		if problem.Details["remote_terminal_collected"] == true {
			problem = withAcknowledgement(problem, a.acknowledgeExecution(ctx, c, execution.ID, store.AcknowledgementAwait))
		}
		return problem
	}
	switch execution.State {
	case model.StateCompleted:
		if content {
			return a.writeAwaitContent(ctx, renderer, c, execution, execution.ID)
		}
		if problem := writeExecution(renderer, execution, "await"); problem != nil {
			return problem
		}
	default:
		code := output.CodeExecutionUnknown
		if execution.State == model.StateFailed {
			code = output.CodeExecutionFailed
		}
		if execution.State == model.StateCancelled {
			code = output.CodeExecutionCancelled
		}
		problem := outcomeError(code, "remote execution reached a terminal state", execution)
		return withAcknowledgement(problem, a.acknowledgeExecution(ctx, c, execution.ID, store.AcknowledgementAwait))
	}
	return a.acknowledgeExecution(ctx, c, execution.ID, store.AcknowledgementAwait)
}

func (a *app) continueRemote(ctx context.Context, renderer output.Renderer, c common, source model.Execution, key string, prompt []byte, opts delegateOptions, mutation contracts.MutationKey) *output.Error {
	var attributionProblem *output.Error
	opts.parentID, opts.callerIdentity, attributionProblem = a.launchAttribution(ctx, c)
	if attributionProblem != nil {
		return attributionProblem
	}
	opts.caller, attributionProblem = a.executionCaller()
	if attributionProblem != nil {
		return attributionProblem
	}
	plan := source.Delegation.RemotePlan
	if len(opts.labels) == 0 {
		opts.labels = append([]string(nil), source.Labels...)
	}
	args := []string{"agentctl", "continue", plan.ExecutionID.String(), "--output", "json", "--explain", "--request-key", key, "--mode", opts.continuationMode, "--prompt-stdin", "--journal-busy-budget", c.journalBusyBudget.String()}
	if opts.plan {
		args = append(args, "--plan")
	}
	// continue normally owns a foreground turn. --detach is supported by the
	// remote command so the SSH session is never the execution owner.
	if !opts.plan {
		args = append(args, "--detach")
	}
	if opts.timeout > 0 {
		args = append(args, "--timeout", opts.timeout.String())
	}
	for _, label := range opts.labels {
		args = append(args, "--label", label)
	}
	if !opts.plan {
		c.noteWrite()
	}
	body, problem := sshStep(ctx, plan.SSHDestination, a.remoteNativeCommand(args...), prompt)
	if problem != nil {
		return remoteErrorLocal(problem, source)
	}
	if opts.plan {
		return writeRemotePlan(renderer, body, plan.Host, plan.SSHDestination, false, source.ID)
	}
	var selector delegation.Selector
	if json.Unmarshal(source.Delegation.Requested, &selector) != nil {
		return delegateError(output.CodeInternal, "delegate_binding_missing", "remote selector is invalid")
	}
	return a.recordRemote(ctx, renderer, c, plan.Host, plan.SSHDestination, selector, key, body, opts, mutation, &source)
}

var _ io.Writer = (*sshCapture)(nil)

func (a *app) remoteNativeCommand(args ...string) string {
	command := remoteCommand(args...)
	if priority := a.getenv(admission.PriorityEnv); priority != "" {
		command = admission.PriorityEnv + "=" + shellQuote(priority) + " " + command
	}
	return command
}
