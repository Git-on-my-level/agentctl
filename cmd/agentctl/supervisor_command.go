package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	agentruntime "github.com/Git-on-my-level/agentctl/internal/runtime"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
	"github.com/Git-on-my-level/agentctl/internal/unixsocket"
)

func (a *app) supervisorCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl supervisor run|status|plan ...", false)
	}
	switch args[0] {
	case "run":
		return a.supervisorRun(ctx, renderer, c, args[1:])
	case "status":
		return a.supervisorStatus(ctx, renderer, args[1:])
	case "plan":
		return a.supervisorPlan(renderer, args[1:])
	default:
		return output.NewError(output.CodeUsage, "supervisor requires run, status, or plan", false)
	}
}

func (a *app) supervisorRun(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	cfg := supervisor.DefaultConfig()
	cfg.Version = version
	if path, err := os.Executable(); err == nil {
		if data, err := os.ReadFile(path); err == nil {
			cfg.ExecutableSHA256 = sha256Digest(data)
		}
	}
	once := false
	stallAfter := defaultStallThreshold
	for i := 0; i < len(args); i++ {
		take := func() (string, *output.Error) {
			if i+1 >= len(args) {
				return "", output.NewError(output.CodeUsage, args[i]+" requires a value", false)
			}
			i++
			return args[i], nil
		}
		switch args[i] {
		case "--once":
			once = true
		case "--socket":
			value, problem := take()
			if problem != nil {
				return problem
			}
			cfg.SocketPath = value
		case "--state-dir":
			value, problem := take()
			if problem != nil {
				return problem
			}
			cfg.StateDir = value
		case "--interval":
			value, problem := take()
			if problem != nil {
				return problem
			}
			parsed, err := time.ParseDuration(value)
			if err != nil || parsed <= 0 {
				return output.NewError(output.CodeUsage, "interval must be a positive Go duration", false)
			}
			cfg.CycleInterval = parsed
		case "--stall-after":
			value, problem := take()
			if problem != nil {
				return problem
			}
			parsed, err := time.ParseDuration(value)
			if err != nil || parsed <= 0 {
				return output.NewError(output.CodeUsage, "stall-after must be a positive Go duration", false)
			}
			stallAfter = parsed
		default:
			return output.NewError(output.CodeUsage, "unknown supervisor run flag", false).WithDetail("flag", args[i])
		}
	}
	journalPath, err := a.journalPath(c)
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve journal path", false, err)
	}
	// Every bridge opens the journal only around one state transition. Callback
	// transport I/O and authority reprobes must not hold bbolt's process lock.
	resolvedStateDir := cfg.StateDir
	maintenance := &journalMaintenance{}
	factory := supervisor.DependenciesFactoryFunc(func(cycleCtx context.Context) (supervisor.CycleDependencies, error) {
		bridge := pathSupervisorExecutions{path: journalPath, probeTimeout: 10 * time.Second, stallAfter: stallAfter, app: a}
		deps := supervisor.Dependencies{
			Maintenance: func(ctx context.Context) error { return maintenance.run(ctx, a, c, journalPath) },
			Executions:  bridge,
			Reprober:    bridge,
			Outbox:      agentruntime.OutboxBridge{Store: journalSupervisorOutbox{path: journalPath}},
			Deliverer:   agentruntime.DelivererBridge{Transport: callbackTransport{journalPath: journalPath, stateDir: resolvedStateDir}},
		}
		return supervisor.CycleDependencies{Dependencies: deps}, nil
	})
	deps := supervisor.Dependencies{Factory: factory}
	service, err := supervisor.New(cfg, deps)
	if err != nil {
		return output.Wrap(output.CodeUsage, "configure supervisor", false, err)
	}
	resolvedStateDir = service.Config().StateDir
	if once {
		report, err := service.RunOnce(ctx)
		if err != nil {
			return output.Wrap(output.CodeRemoteFailure, "supervisor cycle failed", true, err)
		}
		if err := renderer.Success(output.Success{Result: report, Lines: []output.Line{{Lead: "supervisor.cycle", Fields: []output.Field{{Name: "recovered", Value: report.Recovery.Applied}, {Name: "delivered", Value: report.Delivery.Delivered}, {Name: "retried", Value: report.Delivery.Retried}, {Name: "dead_lettered", Value: report.Delivery.DeadLettered}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	}
	if problem := unixSocketPathProblem(service.Config().SocketPath); problem != nil {
		return problem
	}
	if renderer.Mode == output.JSON {
		// A long-running process cannot emit a final success envelope. Emit one
		// compact startup document before blocking.
		_ = renderer.Success(output.Success{Result: map[string]any{"state": "starting", "socket": service.Config().SocketPath}, Lines: nil})
	} else {
		_ = renderer.Success(output.Success{Result: nil, Lines: []output.Line{{Lead: "supervisor", Fields: []output.Field{{Name: "state", Value: "starting"}, {Name: "socket", Value: service.Config().SocketPath}}}}})
	}
	if err := service.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		if errors.Is(err, supervisor.ErrAlreadyRunning) {
			return output.NewError(output.CodeConflict, "supervisor already running for this state directory or socket", true)
		}
		return output.Wrap(output.CodeRemoteFailure, "supervisor stopped", true, err)
	}
	return nil
}

func (a *app) supervisorStatus(ctx context.Context, renderer output.Renderer, args []string) *output.Error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	socketPath := ""
	for i := 0; i < len(args); i++ {
		if args[i] != "--socket" || i+1 >= len(args) {
			return output.NewError(output.CodeUsage, "usage: agentctl supervisor status [--socket path]", false)
		}
		i++
		socketPath = args[i]
	}
	if socketPath == "" {
		var problem *output.Error
		socketPath, problem = a.defaultSupervisorSocket()
		if problem != nil {
			return problem
		}
	}
	if problem := unixSocketPathProblem(socketPath); problem != nil {
		return problem
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return output.Wrap(output.CodeDependencyUnavailable, "connect supervisor", true, err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if err := json.NewEncoder(conn).Encode(supervisor.RPCRequest{Op: "status"}); err != nil {
		return output.Wrap(output.CodeRemoteFailure, "request supervisor status", true, err)
	}
	var response supervisor.RPCResponse
	if err := json.NewDecoder(io.LimitReader(conn, 64<<10)).Decode(&response); err != nil {
		return output.Wrap(output.CodeRemoteFailure, "decode supervisor status", true, err)
	}
	if !response.OK || response.Status == nil {
		return output.NewError(output.CodeRemoteFailure, "supervisor rejected status request", true)
	}
	status := *response.Status
	if err := renderer.Success(output.Success{Result: status, Lines: []output.Line{{Lead: "supervisor", Fields: []output.Field{{Name: "running", Value: status.Running}, {Name: "state", Value: status.Health.State}, {Name: "pending", Value: status.Health.PendingDeliveries}, {Name: "socket", Value: status.SocketPath}}}}}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func unixSocketPathProblem(path string) *output.Error {
	if err := unixsocket.ValidatePathLength(path); err != nil {
		return output.Wrap(output.CodeUsage, err.Error(), false, err).
			WithDetail("reason", "unix_socket_path_too_long").
			WithDetail("max_bytes", unixsocket.PathLimit).
			WithDetail("path_bytes", len(path))
	}
	return nil
}

func (a *app) defaultSupervisorSocket() (string, *output.Error) {
	stateDir := ""
	if a.getenv != nil {
		stateDir = strings.TrimSpace(a.getenv("AGENTCTL_STATE_HOME"))
		if stateDir == "" {
			if xdg := strings.TrimSpace(a.getenv("XDG_STATE_HOME")); xdg != "" {
				stateDir = filepath.Join(xdg, "agentctl")
			}
		}
	}
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", output.Wrap(output.CodeDependencyUnavailable, "resolve supervisor state directory", false, err)
		}
		if home == "" {
			return "", output.NewError(output.CodeDependencyUnavailable, "resolve supervisor state directory", false)
		}
		stateDir = filepath.Join(home, ".local", "state", "agentctl")
	}
	absolute, err := filepath.Abs(stateDir)
	if err != nil {
		return "", output.Wrap(output.CodeInternal, "resolve supervisor state directory", false, err)
	}
	return filepath.Join(absolute, "supervisor.sock"), nil
}

func (a *app) supervisorPlan(renderer output.Renderer, args []string) *output.Error {
	platform, executable, stateDir := "", "", ""
	for i := 0; i < len(args); i++ {
		if i+1 >= len(args) {
			return missingFlagValue("supervisor", args[i])
		}
		value := args[i+1]
		i++
		switch args[i-1] {
		case "--platform":
			platform = value
		case "--executable":
			executable = value
		case "--state-dir":
			stateDir = value
		default:
			return output.NewError(output.CodeUsage, "unknown supervisor plan flag", false).WithDetail("flag", args[i-1])
		}
	}
	if !filepath.IsAbs(executable) || !filepath.IsAbs(stateDir) {
		return output.NewError(output.CodeUsage, "supervisor plan requires absolute --executable and --state-dir", false)
	}
	service := supervisor.ServicePlan{Name: "io.agentctl.supervisor", Description: "agentctl host-local supervisor", Executable: executable, Arguments: []string{"supervisor", "run"}, StateDir: stateDir, SocketPath: filepath.Join(stateDir, "supervisor.sock")}
	var result any
	switch platform {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return output.Wrap(output.CodeInternal, "resolve home", false, err)
		}
		// launchd discards a service's output unless the plist names files, so
		// the plan declares the conventional per-user log directory.
		service.LogDir = filepath.Join(home, "Library", "Logs", "agentctl")
		plan, err := supervisor.BuildLaunchdInstallPlan(service, filepath.Join(home, "Library", "LaunchAgents"))
		if err != nil {
			return output.Wrap(output.CodeUsage, "build launchd plan", false, err)
		}
		result = plan
	case "linux":
		home, err := os.UserHomeDir()
		if err != nil {
			return output.Wrap(output.CodeInternal, "resolve home", false, err)
		}
		configHome := ""
		if a.getenv != nil {
			configHome = strings.TrimSpace(a.getenv("XDG_CONFIG_HOME"))
		}
		if configHome == "" {
			configHome = filepath.Join(home, ".config")
		} else if !filepath.IsAbs(configHome) {
			return output.NewError(output.CodeUsage, "XDG_CONFIG_HOME must be an absolute path", false)
		}
		// The unit keeps its own owner-only copy of stdout and stderr beside the
		// state it already owns, so diagnosis does not depend on journald.
		service.LogDir = filepath.Join(stateDir, "logs")
		plan, err := supervisor.BuildSystemdInstallPlan(service, filepath.Join(configHome, "systemd", "user"))
		if err != nil {
			return output.Wrap(output.CodeUsage, "build systemd plan", false, err)
		}
		result = plan
	default:
		return output.NewError(output.CodeUsage, "--platform must be darwin or linux", false)
	}
	if err := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: "supervisor.plan", Fields: []output.Field{{Name: "platform", Value: platform}, {Name: "side_effect_class", Value: output.ReadOnly}, {Name: "writes", Value: false}}}}}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

type pathSupervisorExecutions struct {
	path         string
	probeTimeout time.Duration
	stallAfter   time.Duration
	app          *app
}

const supervisorJournalBusyBudget = 2 * time.Second

func (a *app) reprobeAwaitedMultica(ctx context.Context, c common, execution model.Execution) *output.Error {
	journalPath, err := a.journalPath(c)
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve journal path for Multica await", false, err)
	}
	bridge := pathSupervisorExecutions{path: journalPath}
	probe, err := bridge.Reprobe(ctx, supervisor.Execution{ID: execution.ID.String(), State: string(execution.State), Liveness: string(execution.Liveness), Revision: execution.Revision, UpdatedAt: execution.UpdatedAt})
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", execution.ID.String())
		}
		problem := output.Wrap(output.CodeRemoteFailure, "refresh Multica execution while awaiting", false, err).WithDetail("execution_id", execution.ID.String())
		var runtimeErr *agentruntime.Error
		if errors.As(err, &runtimeErr) {
			problem.Retryable = runtimeErr.Retryable
			problem.WithDetail("diagnostic_code", runtimeErr.Code).WithDetail("operation", runtimeErr.Operation).WithDetail("diagnostic_message", runtimeErr.Message)
		}
		return problem
	}
	if err := bridge.ApplyProbe(ctx, execution.ID.String(), probe); err != nil {
		return output.Wrap(output.CodeRemoteFailure, "record refreshed Multica execution while awaiting", true, err).WithDetail("execution_id", execution.ID.String())
	}
	return nil
}

func (b pathSupervisorExecutions) withBridge(ctx context.Context, fn func(agentruntime.SupervisorExecutions) error) error {
	engine, err := agentruntime.New(scopedJournal{path: b.path, busyBudget: supervisorJournalBusyBudget}, agentruntime.Options{})
	if err != nil {
		return err
	}
	return fn(agentruntime.SupervisorExecutions{Engine: engine})
}

func (b pathSupervisorExecutions) ListNonTerminal(ctx context.Context) (result []supervisor.Execution, err error) {
	err = b.withBridge(ctx, func(bridge agentruntime.SupervisorExecutions) error {
		result, err = bridge.ListNonTerminal(ctx)
		return err
	})
	return result, err
}

func (b pathSupervisorExecutions) Reprobe(ctx context.Context, execution supervisor.Execution) (result supervisor.ProbeResult, err error) {
	if b.probeTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.probeTimeout)
		defer cancel()
	}
	if result, handled, err := b.probeNativeOwner(ctx, execution.ID); handled || err != nil {
		if err == nil {
			b.checkAndEmitStall(ctx, execution.ID)
		}
		return result, err
	}
	b.checkAndEmitStall(ctx, execution.ID)
	err = b.withBridge(ctx, func(bridge agentruntime.SupervisorExecutions) error {
		result, err = bridge.Reprobe(ctx, execution)
		return err
	})
	if ctx.Err() != nil {
		return supervisor.ProbeResult{}, ctx.Err()
	}
	return result, err
}

// A verified runner lease needs no adapter construction or write-back. Once a
// native launch has been silent for five minutes, kernel proof of its absence
// may close it as orphaned. Unowned provider queues can also expire before any
// native launch. Legacy rows and parked recoveries stay untouched.
func (b pathSupervisorExecutions) probeNativeOwner(ctx context.Context, id string) (supervisor.ProbeResult, bool, error) {
	executionID, err := ids.ParseExecutionID(id)
	if err != nil {
		return supervisor.ProbeResult{}, false, err
	}
	journal := scopedJournal{path: b.path, busyBudget: supervisorJournalBusyBudget}
	current, err := journal.GetExecution(ctx, executionID)
	if err != nil {
		return supervisor.ProbeResult{}, false, err
	}
	if current.Authority != model.AuthorityNative {
		return supervisor.ProbeResult{}, false, nil
	}
	now := time.Now().UTC()
	if b.app != nil {
		now = b.app.now().UTC()
	}
	result := supervisor.ProbeResult{State: string(current.State), Liveness: string(current.Liveness), Revision: current.Revision, ObservedAt: current.Observation.ObservedAt, Source: string(current.Observation.Source), AlreadyApplied: true, ProbedAt: now}
	if current.State.Terminal() || current.NativeRecoveryParked() || runnerLeaseActive(current, now) {
		return result, true, nil
	}
	pending := current.State == model.StateStarting && len(current.SourceBindings) == 0
	start := unfinishedStart(current)
	var startReason string
	if start {
		startReason, _ = lostStart(b.path, current, now, b.app.proveProcess)
	}
	if pending && !current.ProviderQueued() && startReason == "" {
		// Admission is durable before the worker has a native status binding.
		// There is no authority route to probe yet; an unchanged pending row
		// is not a failed reprobe and never authorizes another launch.
		return result, true, nil
	}
	expiredQueue := expiredUnownedProviderQueue(current, now)
	var proof processProof
	var ownerEvidence map[string]any
	if !expiredQueue && !start {
		identity, recorded := recordedLaunch(current)
		if !recorded || current.OwnerLaunch == nil || observationAge(current, now) < 5*time.Minute {
			return result, pending, nil
		}
		prove := inspectProcess
		if b.app != nil {
			prove = b.app.proveProcess
		}
		proof = prove(identity)
		if !proof.Gone {
			return result, pending, nil
		}
		owner := current.OwnerLaunch
		ownerProof := proof
		if current.Launch != nil {
			ownerProof = prove(processIdentity{PID: owner.PID, StartedAt: owner.StartedAt, StartTicks: owner.StartTicks, PIDNamespaceIno: owner.PIDNamespaceIno, ProcfsPIDNamespaceIno: owner.ProcfsPIDNamespaceIno})
		}
		if !ownerProof.Gone {
			return supervisor.ProbeResult{}, false, nil
		}
		ownerEvidence = map[string]any{"kind": "process_absence", "proof": ownerProof.Proof, "pid": owner.PID, "recorded_started_at": owner.StartedAt.UTC().Format(time.RFC3339Nano)}
	}
	// Recheck the revision under the writer lock so a concurrent claim,
	// heartbeat, or grant wins over evidence gathered from an older row.
	err = journal.with(ctx, false, func(j *store.Journal) error {
		host, err := j.HostID(ctx)
		if err != nil {
			return err
		}
		latest, err := j.GetExecution(ctx, executionID)
		if err != nil {
			return err
		}
		if latest.Revision != current.Revision || latest.OriginHostID != host || latest.State.Terminal() || runnerLeaseActive(latest, now) {
			return nil
		}
		var updated model.Execution
		if start {
			reason, evidence := lostStart(j.Path(), latest, now, b.app.proveProcess)
			if reason == "" || reason != startReason {
				return nil
			}
			updated, err = commitLostStart(ctx, j, latest, reason, evidence, now)
		} else if expiredQueue {
			updated, err = commitExpiredProviderQueue(ctx, j, latest, now)
		} else {
			updated, err = commitOwnerLostEvidence(ctx, j, latest, proof, observationAge(latest, now), now, ownerEvidence)
		}
		if err != nil {
			return err
		}
		result.State = string(updated.State)
		result.Liveness = string(updated.Liveness)
		result.Revision = updated.Revision
		return nil
	})
	return result, true, err
}

func (b pathSupervisorExecutions) checkAndEmitStall(ctx context.Context, id string) {
	threshold := b.stallAfter
	if threshold <= 0 {
		threshold = defaultStallThreshold
	}
	executionID, err := ids.ParseExecutionID(id)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	if b.app != nil {
		now = b.app.now().UTC()
	}
	journal := scopedJournal{path: b.path, busyBudget: supervisorJournalBusyBudget}
	current, err := journal.GetExecution(ctx, executionID)
	if err != nil || current.State.Terminal() || current.NativeRecoveryParked() {
		return
	}
	age := executionQuietAge(current, now)
	if age < threshold {
		return
	}
	_ = journal.with(ctx, false, func(j *store.Journal) error {
		latest, err := j.GetExecution(ctx, executionID)
		if err != nil || latest.State.Terminal() || latest.NativeRecoveryParked() {
			return nil
		}
		latestAge := executionQuietAge(latest, now)
		if latestAge < threshold {
			return nil
		}
		_, err = emitStallEvent(ctx, j, latest, threshold, latestAge, now)
		return err
	})
}

func (b pathSupervisorExecutions) ApplyProbe(ctx context.Context, id string, result supervisor.ProbeResult) error {
	return b.withBridge(ctx, func(bridge agentruntime.SupervisorExecutions) error {
		return bridge.ApplyProbe(ctx, id, result)
	})
}

type journalSupervisorOutbox struct{ path string }

func (b journalSupervisorOutbox) withJournal(ctx context.Context, readOnly bool, fn func(*store.Journal) error) error {
	journal, err := openJournalWithBusyBudget(ctx, b.path, store.Options{ReadOnly: readOnly}, true, supervisorJournalBusyBudget)
	if err != nil {
		return err
	}
	defer journal.Close()
	return fn(journal)
}

func (b journalSupervisorOutbox) ListPending(ctx context.Context) ([]agentruntime.OutboxRecord, error) {
	var items []store.DeliveryRecord
	err := b.withJournal(ctx, true, func(journal *store.Journal) error {
		var err error
		items, err = journal.ListPendingDeliveries(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	result := make([]agentruntime.OutboxRecord, 0, len(items))
	for _, item := range items {
		result = append(result, agentruntime.OutboxRecord{ID: item.ID, ExecutionID: item.ExecutionID, SubscriptionID: item.SubscriptionID, Attempts: item.Attempts, AttemptInFlight: item.AttemptInFlight, NextAttemptAt: item.NextAttemptAt, ExpiresAt: item.ExpiresAt, Payload: append([]byte(nil), item.Payload...)})
	}
	return result, nil
}
func (b journalSupervisorOutbox) MarkAcknowledged(ctx context.Context, id string) error {
	return b.withJournal(ctx, false, func(journal *store.Journal) error { return journal.Ack(ctx, id) })
}
func (b journalSupervisorOutbox) ScheduleRetry(ctx context.Context, id string, next time.Time, reason string) error {
	return b.withJournal(ctx, false, func(journal *store.Journal) error { return journal.Retry(ctx, id, next, reason) })
}
func (b journalSupervisorOutbox) Pause(ctx context.Context, id, reason string) error {
	return b.withJournal(ctx, false, func(j *store.Journal) error { return j.PauseDelivery(ctx, id, reason) })
}
func (b journalSupervisorOutbox) MarkDeadLetter(ctx context.Context, id, reason string) error {
	return b.withJournal(ctx, false, func(journal *store.Journal) error { return journal.DeadLetter(ctx, id, reason) })
}

func (b journalSupervisorOutbox) BeginAttempt(ctx context.Context, id string) (agentruntime.OutboxRecord, error) {
	var item store.DeliveryRecord
	err := b.withJournal(ctx, false, func(journal *store.Journal) error {
		var err error
		item, err = journal.BeginDeliveryAttempt(ctx, id)
		return err
	})
	if err != nil {
		return agentruntime.OutboxRecord{}, err
	}
	return agentruntime.OutboxRecord{ID: item.ID, ExecutionID: item.ExecutionID, SubscriptionID: item.SubscriptionID, Attempts: item.Attempts, AttemptInFlight: item.AttemptInFlight, NextAttemptAt: item.NextAttemptAt, ExpiresAt: item.ExpiresAt, Payload: append([]byte(nil), item.Payload...)}, nil
}

type callbackTransport struct {
	journalPath string
	stateDir    string
}

func (t callbackTransport) Deliver(ctx context.Context, record agentruntime.OutboxRecord) error {
	journal, err := openJournalWithRetryContext(ctx, t.journalPath, store.Options{ReadOnly: true})
	if err != nil {
		return &supervisor.RetryableDeliveryError{Err: err}
	}
	value, err := journal.GetSubscription(ctx, record.SubscriptionID)
	_ = journal.Close()
	if err != nil {
		return &supervisor.PermanentDeliveryError{Err: err}
	}
	var envelope callback.Envelope
	dec := json.NewDecoder(bytes.NewReader(record.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return &supervisor.PermanentDeliveryError{Err: err}
	}
	validationNow := time.Time{}
	if record.AttemptInFlight {
		validationNow = time.Now().UTC()
	}
	if err := envelope.Validate(validationNow); err != nil {
		return &supervisor.PermanentDeliveryError{Err: err}
	}
	if !record.AttemptInFlight {
		fresh, reissueErr := callback.ReissueEnvelope(envelope, record.Attempts+1, time.Now().UTC(), record.ExpiresAt)
		if reissueErr != nil {
			return &supervisor.PermanentDeliveryError{Err: reissueErr}
		}
		envelope = fresh
	}
	wirePayload, err := envelope.CanonicalBody()
	if err != nil {
		return &supervisor.PermanentDeliveryError{Err: err}
	}
	switch value.Destination.Kind {
	case callback.DestinationFile:
		if err := callback.AppendOwnerOnlyFile(value.Destination.Path, envelope); err != nil {
			return &supervisor.RetryableDeliveryError{Err: err}
		}
		return nil
	case callback.DestinationUnix:
		_, err := callback.SendUnixWithAcknowledgement(ctx, value.Destination.Path, wirePayload, envelope, time.Now().UTC())
		if err != nil {
			return &supervisor.RetryableDeliveryError{Err: err}
		}
		return nil
	case callback.DestinationCommand:
		plan, err := callback.PlanCommand(value.Destination)
		if err != nil {
			return &supervisor.PermanentDeliveryError{Err: err}
		}
		dir := filepath.Join(t.stateDir, "callback-events")
		path, err := callback.WriteOwnerOnlyEvent(dir, envelope)
		if err != nil {
			return &supervisor.RetryableDeliveryError{Err: err}
		}
		defer os.Remove(path)
		if err := callback.InvokeCommand(ctx, plan, path); err != nil {
			return &supervisor.RetryableDeliveryError{Err: err}
		}
		return nil
	case callback.DestinationWebhook:
		key, err := resolveCredential(value.Destination.CredentialRef)
		if err != nil {
			return &supervisor.PermanentDeliveryError{Err: err}
		}
		req, err := callback.BuildWebhookRequestWithAllowedHosts(envelope, value.Destination.Path, key, time.Now().UTC(), value.Destination.AllowedHosts)
		if err != nil {
			return &supervisor.PermanentDeliveryError{Err: err}
		}
		req = req.WithContext(ctx)
		client, err := callback.NewSafeWebhookClient(value.Destination.Path, value.Destination.AllowedHosts, 30*time.Second, nil)
		if err != nil {
			return &supervisor.PermanentDeliveryError{Err: err}
		}
		defer client.CloseIdleConnections()
		response, err := client.Do(req)
		if err != nil {
			if callback.ClassifyDelivery(0, err) == callback.RetryDeadLetter {
				return &supervisor.PermanentDeliveryError{Err: err}
			}
			return &supervisor.RetryableDeliveryError{Err: err}
		}
		defer response.Body.Close()
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 16<<10+1))
		if readErr != nil {
			return &supervisor.RetryableDeliveryError{Err: readErr}
		}
		if len(body) > 16<<10 {
			return &supervisor.PermanentDeliveryError{Err: errors.New("webhook acknowledgement exceeds limit")}
		}
		if _, err := callback.IsAcknowledged(response.StatusCode, body, envelope, time.Now().UTC()); err != nil {
			// Classify non-2xx responses strictly by HTTP status; passing the
			// synthetic acknowledgement error would mask 4xx dead-letter statuses
			// as transient. 2xx responses with invalid ack bodies remain retryable.
			// Keep 401/403 (RetryPaused) out of the permanent dead-letter path;
			// only RetryDeadLetter (e.g. 404/410/other 4xx) is permanent.
			classifyErr := err
			if response.StatusCode < 200 || response.StatusCode > 299 {
				classifyErr = nil
			}
			switch callback.ClassifyDelivery(response.StatusCode, classifyErr) {
			case callback.RetryPaused:
				return &supervisor.PausedDeliveryError{Err: err}
			case callback.RetryDeadLetter:
				return &supervisor.PermanentDeliveryError{Err: err}
			}
			return &supervisor.RetryableDeliveryError{Err: err}
		}
		return nil
	default:
		return &supervisor.PermanentDeliveryError{Err: fmt.Errorf("unsupported persistent destination %q", value.Destination.Kind)}
	}
}

const maxCredentialFileBytes = 64 << 10

func resolveCredential(ref string) ([]byte, error) {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "env:") {
		value := os.Getenv(strings.TrimPrefix(ref, "env:"))
		if value == "" {
			return nil, errors.New("webhook credential environment reference is unavailable")
		}
		return []byte(value), nil
	}
	if strings.HasPrefix(ref, "file:") {
		path := strings.TrimPrefix(ref, "file:")
		if !filepath.IsAbs(path) {
			return nil, errors.New("credential file must be absolute")
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return nil, errors.New("credential file must be a regular owner-only file")
		}
		if info.Size() > maxCredentialFileBytes {
			return nil, errors.New("credential file exceeds size limit")
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0o077 != 0 {
			return nil, errors.New("credential file must be a regular owner-only file")
		}
		value, err := io.ReadAll(io.LimitReader(f, maxCredentialFileBytes+1))
		if err != nil {
			return nil, err
		}
		if len(value) > maxCredentialFileBytes {
			return nil, errors.New("credential file exceeds size limit")
		}
		value = bytes.TrimSpace(value)
		if len(value) == 0 {
			return nil, errors.New("credential file is empty")
		}
		return value, nil
	}
	return nil, errors.New("webhook credential_ref must use env:NAME or file:/absolute/path")
}

var _ agentruntime.DurableOutbox = journalSupervisorOutbox{}
var _ agentruntime.DeliveryTransport = callbackTransport{}
