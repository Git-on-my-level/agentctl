package supervisor

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/unixsocket"
)

// Supervisor is a managed host-local supervisor.  It owns only process
// lifecycle, recovery scheduling, and bounded callback draining; authority
// state remains in injected adapters.
type probeRetry struct {
	revision   uint64
	attempts   int
	next       time.Time
	diagnostic string
}

type Supervisor struct {
	probeRetries map[string]probeRetry
	// recoveryAfter is the last execution ID a budget-limited recovery pass
	// examined; the next pass resumes after it so every execution is reached.
	recoveryAfter string
	startMu       sync.Mutex
	stateLock     *os.File
	mu            sync.RWMutex
	cycle         sync.Mutex
	cfg           Config
	deps          Dependencies
	health        Health

	running        bool
	stopping       bool
	workersStarted bool
	ln             net.Listener
	stop           chan struct{}
	done           chan struct{}
	shutdownDone   chan struct{}
	startupCancel  context.CancelFunc
	cycleCancel    context.CancelFunc
	wg             sync.WaitGroup
}

// New validates and normalizes configuration but does not create directories,
// sockets, files, listeners, or host services.  Those effects begin only at
// Start, which is itself explicit.
func New(cfg Config, deps Dependencies) (*Supervisor, error) {
	cfg = normalizeConfig(cfg)
	if cfg.CycleInterval <= 0 {
		return nil, fmt.Errorf("cycle interval must be positive")
	}
	if cfg.MaxDeliveryAttempts <= 0 {
		return nil, fmt.Errorf("max delivery attempts must be positive")
	}
	if cfg.MaxDeliveriesPerCycle <= 0 {
		return nil, fmt.Errorf("max deliveries per cycle must be positive")
	}
	if cfg.RetryBase <= 0 || cfg.RetryMax <= 0 || cfg.RetryMax < cfg.RetryBase {
		return nil, fmt.Errorf("retry bounds are invalid")
	}
	if cfg.ShutdownTimeout <= 0 {
		return nil, fmt.Errorf("shutdown timeout must be positive")
	}
	if cfg.Clock == nil {
		cfg.Clock = RealClock{}
	}
	return &Supervisor{
		cfg:          cfg,
		probeRetries: map[string]probeRetry{},
		deps:         deps,
		health:       Health{State: HealthStopped},
	}, nil
}

func normalizeConfig(cfg Config) Config {
	defaults := DefaultConfig()
	if cfg.CycleInterval == 0 {
		cfg.CycleInterval = defaults.CycleInterval
	}
	if cfg.MaxDeliveryAttempts == 0 {
		cfg.MaxDeliveryAttempts = defaults.MaxDeliveryAttempts
	}
	if cfg.MaxDeliveriesPerCycle == 0 {
		cfg.MaxDeliveriesPerCycle = defaults.MaxDeliveriesPerCycle
	}
	if cfg.RetryBase == 0 {
		cfg.RetryBase = defaults.RetryBase
	}
	if cfg.RetryMax == 0 {
		cfg.RetryMax = defaults.RetryMax
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = defaults.ShutdownTimeout
	}
	if cfg.RecoveryBudget == 0 {
		cfg.RecoveryBudget = defaults.RecoveryBudget
	}
	if cfg.RecoveryProbeFloor == 0 {
		cfg.RecoveryProbeFloor = defaults.RecoveryProbeFloor
	}
	if cfg.Clock == nil {
		cfg.Clock = defaults.Clock
	}

	if cfg.StateDir == "" {
		switch {
		case cfg.SocketPath != "":
			cfg.StateDir = filepath.Dir(cfg.SocketPath)
		case os.Getenv("AGENTCTL_STATE_HOME") != "":
			cfg.StateDir = os.Getenv("AGENTCTL_STATE_HOME")
		case os.Getenv("XDG_STATE_HOME") != "":
			cfg.StateDir = filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentctl")
		default:
			home, err := os.UserHomeDir()
			if err == nil && home != "" {
				cfg.StateDir = filepath.Join(home, ".local", "state", "agentctl")
			} else {
				cfg.StateDir = filepath.Join(os.TempDir(), "agentctl")
			}
		}
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(cfg.StateDir, "supervisor.sock")
	}
	if cfg.StatePath == "" {
		cfg.StatePath = filepath.Join(cfg.StateDir, "supervisor-state.json")
	}
	if p, err := filepath.Abs(cfg.StateDir); err == nil {
		cfg.StateDir = p
	}
	if p, err := filepath.Abs(cfg.SocketPath); err == nil {
		cfg.SocketPath = p
	}
	if p, err := filepath.Abs(cfg.StatePath); err == nil {
		cfg.StatePath = p
	}
	return cfg
}

// Config returns a copy of the normalized configuration.
func (s *Supervisor) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Start performs one recovery pass synchronously, then starts the Unix socket
// and periodic cycle loop.  It does not start Tailnet HTTP; that interface is
// exposed only through TailnetHandler with an explicit enabled config.
func (s *Supervisor) Start(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.running || s.stopping {
		s.mu.Unlock()
		return ErrAlreadyRunning
	}
	s.health = Health{State: HealthStarting, StartedAt: s.cfg.Clock.Now()}
	s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		s.setFailed(err)
		return err
	}
	if err := unixsocket.ValidatePathLength(s.cfg.SocketPath); err != nil {
		s.setFailed(err)
		return err
	}
	if err := ensureOwnerDir(s.cfg.StateDir); err != nil {
		s.setFailed(err)
		return err
	}
	lock, err := lockStateDir(s.cfg.StateDir)
	if err != nil {
		s.setFailed(err)
		return err
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = lock.Close()
		}
	}()
	if err := ensureOwnerStateFile(s.cfg.StatePath); err != nil {
		s.setFailed(err)
		return err
	}
	ln, err := listenOwnerSocket(s.cfg.SocketPath)
	if err != nil {
		s.setFailed(err)
		return err
	}

	runCtx, startupCancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.ln = ln
	s.stateLock = lock
	transferred = true
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
	s.shutdownDone = make(chan struct{})
	s.startupCancel = startupCancel
	s.workersStarted = false
	s.running = true
	s.health.State = HealthStarting
	s.mu.Unlock()

	// Recovery is deliberately before serving requests so a freshly started
	// supervisor never reports healthy while stale executions remain unprobed.
	_, runErr := s.RunOnce(runCtx)
	startupCancel()
	if runErr != nil {
		s.abortStartup(runErr)
		return runErr
	}
	if err := ctx.Err(); err != nil {
		s.abortStartup(err)
		return err
	}

	cycleCtx, cycleCancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if !s.running || s.stopping {
		s.mu.Unlock()
		cycleCancel()
		return ErrNotRunning
	}
	s.wg.Add(2)
	s.workersStarted = true
	s.startupCancel = nil
	s.cycleCancel = cycleCancel
	s.mu.Unlock()
	go s.acceptLoop()
	go s.cycleLoop(cycleCtx)
	return nil
}

// Run starts the service and blocks until ctx is cancelled, then performs a
// graceful shutdown.  It is convenient for a host-manager entrypoint while
// keeping host installation outside this package.
func (s *Supervisor) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
	defer cancel()
	return s.Shutdown(shutdownCtx)
}

func (s *Supervisor) cycleLoop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.CycleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_, _ = s.RunOnce(ctx)
		case <-s.stop:
			return
		}
	}
}

func (s *Supervisor) acceptLoop() {
	defer s.wg.Done()
	defer close(s.done)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.stop:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(conn)
		}()
	}
}

// RPCRequest is the bounded local Unix-socket request document.
type RPCRequest struct {
	Op string `json:"op"`
}

// RPCResponse is the bounded local Unix-socket response document.
type RPCResponse struct {
	OK      bool    `json:"ok"`
	Error   string  `json:"error,omitempty"`
	Health  *Health `json:"health,omitempty"`
	Status  *Status `json:"status,omitempty"`
	Version int     `json:"schema_version"`
}

func (s *Supervisor) serveConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// A request is bounded and one JSON document per connection.  This avoids
	// turning the local socket into an unbounded transcript or command channel.
	dec := json.NewDecoder(io.LimitReader(conn, 64<<10))
	var req RPCRequest
	if err := dec.Decode(&req); err != nil {
		_ = json.NewEncoder(conn).Encode(RPCResponse{Version: 1, Error: "invalid request"})
		return
	}
	resp := RPCResponse{Version: 1}
	switch req.Op {
	case "health":
		h := s.Health()
		resp.OK, resp.Health = true, &h
	case "status":
		st := s.Status()
		resp.OK, resp.Status = true, &st
	case "shutdown":
		resp.OK = true
		// Do not wait for the accept loop from its own connection goroutine.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
			defer cancel()
			_ = s.Shutdown(ctx)
		}()
	default:
		resp.Error = "unknown operation"
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

// Shutdown stops accepting requests, stops the cycle loop, and removes only
// the socket created by this instance.  State files/directories are retained.
func (s *Supervisor) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if !s.running && !s.stopping {
		s.mu.Unlock()
		return ErrNotRunning
	}
	if s.stopping {
		shutdownDone := s.shutdownDone
		s.mu.Unlock()
		select {
		case <-shutdownDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.running = false
	s.stopping = true
	s.health.State = HealthStopping
	ln, stop, done := s.ln, s.stop, s.done
	shutdownDone := s.shutdownDone
	workersStarted := s.workersStarted
	startupCancel := s.startupCancel
	cycleCancel := s.cycleCancel
	s.mu.Unlock()

	if startupCancel != nil {
		startupCancel()
	}
	if cycleCancel != nil {
		cycleCancel()
	}
	close(stop)
	_ = ln.Close()
	if !workersStarted {
		// Start has not launched accept/cycle workers yet, so no worker can
		// close done.  Closing it here makes cancellation deterministic and
		// lets finishShutdown complete without waiting forever.
		close(done)
	}
	go s.finishShutdown(done, shutdownDone)

	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-shutdownDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Supervisor) finishShutdown(done, shutdownDone chan struct{}) {
	<-done
	s.wg.Wait()
	s.cycle.Lock()
	s.cycle.Unlock()
	s.mu.Lock()
	_ = s.stateLock.Close()
	s.stateLock = nil
	s.health.State = HealthStopped
	s.ln = nil
	s.stopping = false
	s.workersStarted = false
	s.startupCancel = nil
	s.cycleCancel = nil
	s.mu.Unlock()
	close(shutdownDone)
}

// abortStartup synchronously tears down a listener created before startup
// recovery completed.  Normal Shutdown relies on worker-owned done closure;
// pre-worker cancellation has no such worker and must close done itself.
func (s *Supervisor) abortStartup(err error) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.running = false
	s.stopping = true
	s.health.State = HealthStopping
	s.health.LastError = boundedError(err)
	s.health.LastErrorAt = s.cfg.Clock.Now()
	ln, stop, done := s.ln, s.stop, s.done
	shutdownDone := s.shutdownDone
	s.ln = nil
	s.mu.Unlock()
	close(stop)
	_ = ln.Close()
	close(done)
	s.mu.Lock()
	_ = s.stateLock.Close()
	s.stateLock = nil
	s.health.State = HealthStopped
	s.stopping = false
	s.workersStarted = false
	s.startupCancel = nil
	s.cycleCancel = nil
	s.mu.Unlock()
	close(shutdownDone)
}

// RunOnce performs recovery then one bounded outbox drain.  It is safe to
// call while the service is stopped, which allows a daemonless CLI invocation
// to reuse exactly the managed recovery behavior.
func (s *Supervisor) RunOnce(ctx context.Context) (report CycleReport, runErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.cycle.Lock()
	defer s.cycle.Unlock()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	deps := s.deps
	var closeCycle func() error
	if s.deps.Factory != nil {
		cycle, err := s.deps.Factory.Open(ctx)
		if err != nil {
			s.recordError(err)
			return report, err
		}
		deps = cycle.Dependencies
		closeCycle = cycle.Close
	}
	if closeCycle != nil {
		defer func() {
			if err := closeCycle(); err != nil {
				s.recordError(err)
				if runErr == nil {
					runErr = err
				}
			}
		}()
	}
	recovery := s.recoverWith(ctx, deps)
	delivery := s.drainOutboxWith(ctx, deps)
	report.Recovery, report.Delivery = recovery, delivery
	if deps.Maintenance != nil && ctx.Err() == nil {
		if err := deps.Maintenance(ctx); err != nil {
			report.MaintenanceError = boundedError(err)
			report.MaintenanceErrorAt = s.cfg.Clock.Now()
			var timed interface{ MaintenanceErrorAt() time.Time }
			if errors.As(err, &timed) && !timed.MaintenanceErrorAt().IsZero() {
				report.MaintenanceErrorAt = timed.MaintenanceErrorAt()
			}
			s.recordError(err)
		}
	}
	s.mu.Lock()
	now := s.cfg.Clock.Now()
	s.health.LastMaintenanceError = report.MaintenanceError
	if !report.MaintenanceErrorAt.IsZero() {
		s.health.LastMaintenanceErrorAt = report.MaintenanceErrorAt
	}
	s.health.LastCycleAt = now
	s.health.LastRecoveryAt = now
	s.health.LastOutboxAt = now
	s.health.LastCycleReprobeErrors = len(recovery.Failures)
	s.health.LastCycleDeliveryErrors = len(delivery.Failures)
	s.health.LastCycleRecoveryDeferred = recovery.Deferred
	s.health.RetryingDeliveries = delivery.Retrying
	// A dead letter is a delivery lost to its receiver: degraded for the cycle.
	// An execution whose last reprobe failed stays unresolved (probeRetries)
	// until a probe succeeds, even when a budget-limited pass did not reach it.
	if report.MaintenanceError != "" || len(recovery.Failures) > 0 || len(delivery.Failures) > 0 || delivery.Retrying > 0 || delivery.DeadLettered > 0 || len(s.probeRetries) > 0 {
		s.health.State = HealthDegraded
	} else {
		// A fully clean cycle is recovery: a stale error must not keep
		// describing a supervisor that is now working.
		s.health.LastError = ""
		s.health.LastDeliveryError = ""
		if s.health.State == HealthStarting || s.health.State == HealthDegraded {
			s.health.State = HealthHealthy
		}
	}
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	return report, nil
}

func (s *Supervisor) recoverWith(ctx context.Context, deps Dependencies) RecoveryReport {
	var report RecoveryReport
	if deps.Executions == nil || deps.Reprober == nil {
		return report
	}
	executions, err := deps.Executions.ListNonTerminal(ctx)
	if err != nil {
		report.Failures = append(report.Failures, RecoveryFailure{Error: boundedError(err)})
		s.recordError(err)
		return report
	}
	// Defensive filtering keeps a buggy adapter from probing an already
	// terminal execution and accidentally reopening it.
	nonTerminal := executions[:0]
	for _, execution := range executions {
		if !execution.IsTerminal() {
			nonTerminal = append(nonTerminal, execution)
		}
	}
	sort.Slice(nonTerminal, func(i, j int) bool { return nonTerminal[i].ID < nonTerminal[j].ID })
	report.Examined = len(nonTerminal)
	// Resume after the execution a previous budget-limited pass stopped at,
	// wrapping around, so a slow prefix of the ID order cannot starve the rest.
	if s.recoveryAfter != "" {
		start := sort.Search(len(nonTerminal), func(i int) bool { return nonTerminal[i].ID > s.recoveryAfter })
		rotated := make([]Execution, 0, len(nonTerminal))
		rotated = append(rotated, nonTerminal[start:]...)
		rotated = append(rotated, nonTerminal[:start]...)
		nonTerminal = rotated
		s.recoveryAfter = ""
	}
	budgetStart := s.cfg.Clock.Now()
	live := make(map[string]bool, len(nonTerminal))
	for _, execution := range nonTerminal {
		live[execution.ID] = true
	}
	for id := range s.probeRetries {
		if !live[id] {
			delete(s.probeRetries, id)
		}
	}
	// A probe is started only with at least probeFloor of budget left, so a
	// healthy-but-slow authority is never cut off by the budget's tail and
	// misreported as stalled; the rest rotates into the next cycle.
	probeFloor := s.cfg.RecoveryProbeFloor
	if s.cfg.RecoveryBudget > 0 && probeFloor > s.cfg.RecoveryBudget {
		probeFloor = s.cfg.RecoveryBudget
	}
	for index, execution := range nonTerminal {
		if s.cfg.RecoveryBudget > 0 && index > 0 && s.cfg.RecoveryBudget-s.cfg.Clock.Now().Sub(budgetStart) < probeFloor {
			report.Deferred = len(nonTerminal) - index
			s.recoveryAfter = nonTerminal[index-1].ID
			break
		}
		retry := s.probeRetries[execution.ID]
		if retry.revision == execution.Revision && s.cfg.Clock.Now().Before(retry.next) {
			report.Failures = append(report.Failures, RecoveryFailure{ExecutionID: execution.ID, Error: retry.diagnostic})
			continue
		}
		if err := ctx.Err(); err != nil {
			report.Failures = append(report.Failures, RecoveryFailure{ExecutionID: execution.ID, Error: boundedError(err)})
			break
		}
		probeCtx, cancelProbe := ctx, context.CancelFunc(func() {})
		if s.cfg.RecoveryBudget > 0 {
			// One stalled reprobe must not hold the cycle (and delivery) past
			// the recovery budget.
			remaining := s.cfg.RecoveryBudget - s.cfg.Clock.Now().Sub(budgetStart)
			if remaining < probeFloor {
				remaining = probeFloor
			}
			probeCtx, cancelProbe = context.WithTimeout(ctx, remaining)
		}
		result, err := deps.Reprober.Reprobe(probeCtx, execution)
		budgetExpired := probeCtx.Err() != nil && ctx.Err() == nil
		cancelProbe()
		if budgetExpired {
			// Even a result returned after the deadline (an adapter may map
			// its own timeout to "unreachable") is not applied: the probe
			// stalled, so record it and defer.
			if err == nil {
				err = context.DeadlineExceeded
			}
			// Record the stall (with the usual probe backoff), then defer the
			// rest to the next cycle, which resumes after this execution.
			if retry.revision != execution.Revision {
				retry = probeRetry{revision: execution.Revision}
			}
			if retry.attempts < 5 {
				retry.attempts++
			}
			retry.next = s.cfg.Clock.Now().Add(time.Duration(1<<retry.attempts) * 5 * time.Second)
			retry.diagnostic = "reprobe exceeded the cycle recovery budget"
			s.probeRetries[execution.ID] = retry
			report.Failures = append(report.Failures, RecoveryFailure{ExecutionID: execution.ID, Error: "reprobe exceeded the cycle recovery budget: " + boundedError(err)})
			s.recordError(fmt.Errorf("reprobe execution %s exceeded the cycle recovery budget: %w", execution.ID, err))
			report.Deferred = len(nonTerminal) - index - 1
			s.recoveryAfter = execution.ID
			break
		}
		if err != nil {
			// Cycle cancellation/shutdown must not penalize healthy executions
			// into probe backoff on the next cycle.
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				report.Failures = append(report.Failures, RecoveryFailure{ExecutionID: execution.ID, Error: boundedError(err)})
				s.recordError(fmt.Errorf("reprobe execution %s: %w", execution.ID, err))
				break
			}
			if retry.revision != execution.Revision {
				retry = probeRetry{revision: execution.Revision}
			}
			if retry.attempts < 5 {
				retry.attempts++
			}
			retry.next = s.cfg.Clock.Now().Add(time.Duration(1<<retry.attempts) * 5 * time.Second)
			retry.diagnostic = boundedError(err)
			s.probeRetries[execution.ID] = retry
			report.Failures = append(report.Failures, RecoveryFailure{ExecutionID: execution.ID, Error: boundedError(err)})
			s.recordError(fmt.Errorf("reprobe execution %s: %w", execution.ID, err))
			continue
		}
		delete(s.probeRetries, execution.ID)
		report.Probed++
		if result.ObservedAt.IsZero() {
			result.ObservedAt = s.cfg.Clock.Now()
		}
		if err := deps.Executions.ApplyProbe(ctx, execution.ID, result); err != nil {
			report.Failures = append(report.Failures, RecoveryFailure{ExecutionID: execution.ID, Error: boundedError(err)})
			s.recordError(fmt.Errorf("apply probe for execution %s: %w", execution.ID, err))
			continue
		}
		report.Applied++
	}
	s.mu.Lock()
	s.health.NonTerminalExecutions = report.Examined
	s.mu.Unlock()
	return report
}

func (s *Supervisor) drainOutboxWith(ctx context.Context, deps Dependencies) DeliveryReport {
	var report DeliveryReport
	if deps.Outbox == nil || deps.Deliverer == nil {
		return report
	}
	entries, err := deps.Outbox.Pending(ctx)
	if err != nil {
		report.Failures = append(report.Failures, DeliveryFailure{Action: "pending", Error: boundedError(err)})
		s.recordError(err)
		return report
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	report.Examined = len(entries)
	acked := 0
	now := s.cfg.Clock.Now()
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		if report.Attempted >= s.cfg.MaxDeliveriesPerCycle {
			report.Skipped++
			if entry.Attempts > 0 {
				report.Retrying++
			}
			continue
		}
		if !entry.ExpiresAt.IsZero() && !now.Before(entry.ExpiresAt) {
			s.deadLetter(ctx, deps, &report, entry, entry.Attempts, "expired", errors.New("expired before delivery"))
			continue
		}
		if !entry.NextAttemptAt.IsZero() && entry.NextAttemptAt.After(now) {
			report.Skipped++
			if entry.Attempts > 0 {
				report.Retrying++
			}
			continue
		}
		if entry.ExpiresAt.IsZero() && entry.Attempts >= s.cfg.MaxDeliveryAttempts && !entry.AttemptInFlight {
			s.deadLetter(ctx, deps, &report, entry, entry.Attempts, "retry limit exceeded", errors.New("retry limit exceeded"))
			continue
		}
		attempt := entry.Attempts + 1
		beganAttempt := false
		if starter, ok := deps.Outbox.(AttemptStarter); ok {
			started, beginErr := starter.BeginAttempt(ctx, entry.ID)
			if beginErr != nil {
				if errors.Is(beginErr, ErrAttemptStartUnsupported) {
					// Legacy/custom outboxes remain usable. Their transport must
					// mint fresh wire metadata itself, but cannot persist the
					// crash boundary provided by AttemptStarter.
					beganAttempt = false
				} else {
					report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: entry.Attempts + 1, Action: "begin_attempt", Error: boundedError(beginErr)})
					s.recordError(beginErr)
					continue
				}
			} else {
				entry = started
				attempt = entry.Attempts
				beganAttempt = true
				if entry.ExpiresAt.IsZero() && entry.Attempts > s.cfg.MaxDeliveryAttempts {
					s.deadLetter(ctx, deps, &report, entry, entry.Attempts, "retry limit exceeded", errors.New("retry limit exceeded"))
					continue
				}
			}
		}
		report.Attempted++
		err := deps.Deliverer.Deliver(ctx, entry)
		if err == nil {
			report.Delivered++
			if ackErr := deps.Outbox.Ack(ctx, entry.ID); ackErr != nil {
				report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: attempt, Action: "ack", Error: boundedError(ackErr)})
				s.recordError(ackErr)
			} else {
				acked++
			}
			continue
		}
		if !beganAttempt {
			attempt = entry.Attempts + 1
		}
		// Cycle shutdown/cancellation must not dead-letter healthy deliveries;
		// leave the entry pending for the next supervisor cycle.
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: attempt, Action: "deliver", Error: boundedError(err)})
			s.recordError(err)
			break
		}
		var paused *PausedDeliveryError
		if pauser, ok := deps.Outbox.(DeliveryPauser); ok && errors.As(err, &paused) {
			if pauseErr := pauser.Pause(ctx, entry.ID, boundedError(err)); pauseErr != nil {
				report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: attempt, Action: "pause", Error: boundedError(pauseErr)})
				s.recordError(pauseErr)
			} else {
				report.Paused++
			}
			continue
		}
		retryable := classifyDeliveryError(err)
		if !retryable || entry.ExpiresAt.IsZero() && attempt >= s.cfg.MaxDeliveryAttempts {
			reason := boundedError(err)
			if !retryable {
				reason = "permanent: " + reason
			}
			// The transport failure itself is this cycle's delivery failure.
			report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: attempt, Action: "deliver", Error: reason})
			s.deadLetter(ctx, deps, &report, entry, attempt, reason, err)
			continue
		}
		report.Retried++
		report.Retrying++
		s.recordDeliveryError(entry, attempt, err)
		next := now.Add(backoff(s.cfg.RetryBase, s.cfg.RetryMax, attempt))
		if retryErr := deps.Outbox.Retry(ctx, entry.ID, next, boundedError(err)); retryErr != nil {
			report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: attempt, Action: "retry", Error: boundedError(retryErr)})
			s.recordError(retryErr)
		}
	}
	s.mu.Lock()
	s.health.PendingDeliveries = report.Examined - acked - report.DeadLettered - report.Paused
	if s.health.PendingDeliveries < 0 {
		s.health.PendingDeliveries = 0
	}
	s.mu.Unlock()
	return report
}

func classifyDeliveryError(err error) bool {
	var pe *PermanentDeliveryError
	if errors.As(err, &pe) {
		return false
	}
	var re *RetryableDeliveryError
	if errors.As(err, &re) {
		return true
	}
	// Unknown errors (including per-delivery transport timeouts when the cycle
	// itself is still active) are temporary by default; cycle cancellation is
	// handled before classification in drainOutboxWith.
	return !errors.Is(err, context.Canceled)
}

func backoff(base, max time.Duration, attempt int) time.Duration {
	if attempt <= 1 {
		return base
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= max/2 || d > max {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

func (s *Supervisor) recordError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.health.LastError = boundedError(err)
	s.health.LastErrorAt = s.cfg.Clock.Now()
	s.health.State = HealthDegraded
	s.mu.Unlock()
}

// deadLetter moves one delivery to the dead-letter store. It counts the
// delivery as dead-lettered only once that write succeeds (otherwise it stays
// pending) and records the loss, naming delivery, subscription and execution.
func (s *Supervisor) deadLetter(ctx context.Context, deps Dependencies, report *DeliveryReport, entry Delivery, attempt int, reason string, cause error) {
	if err := deps.Outbox.DeadLetter(ctx, entry.ID, reason); err != nil {
		report.Failures = append(report.Failures, DeliveryFailure{DeliveryID: entry.ID, Attempt: attempt, Action: "dead_letter", Error: boundedError(err)})
		s.recordError(fmt.Errorf("dead-letter delivery %s (subscription %s, execution %s): %w", entry.ID, entry.SubscriptionID, entry.ExecutionID, err))
		return
	}
	report.DeadLettered++
	s.recordDeliveryError(entry, attempt, fmt.Errorf("dead-lettered (%s): %w", reason, cause))
}

// recordDeliveryError keeps the most recent transport failure, naming the
// delivery, subscription and execution so an operator can find and fix the
// destination without reading the journal.
func (s *Supervisor) recordDeliveryError(entry Delivery, attempt int, err error) {
	described := fmt.Errorf("delivery %s (subscription %s, execution %s) attempt %d: %w", entry.ID, entry.SubscriptionID, entry.ExecutionID, attempt, err)
	s.recordError(described)
	s.mu.Lock()
	s.health.LastDeliveryError = boundedError(described)
	s.mu.Unlock()
}

func (s *Supervisor) setFailed(err error) {
	s.mu.Lock()
	s.health.State = HealthFailed
	s.health.LastError = boundedError(err)
	s.health.LastErrorAt = s.cfg.Clock.Now()
	s.mu.Unlock()
}

// Health returns a copy suitable for JSON encoding.
func (s *Supervisor) Health() Health {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.health
}

// Status returns a bounded read-only projection and performs no repair or
// refresh work.
func (s *Supervisor) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Status{
		PID:     os.Getpid(),
		Version: s.cfg.Version, ExecutableSHA256: s.cfg.ExecutableSHA256,
		Running:    s.running,
		SocketPath: s.cfg.SocketPath,
		StateDir:   s.cfg.StateDir,
		Health:     s.health,
		Now:        s.cfg.Clock.Now(),
	}
}

// BearerTokenAuthenticator is a small opt-in authenticator for a Tailnet
// hook.  Tokens should be loaded from an owner-only credential source by the
// caller, never put in URLs, argv, or supervisor state.
type BearerTokenAuthenticator struct{ Token string }

func (a BearerTokenAuthenticator) Authenticate(r *http.Request) error {
	if r == nil {
		return errors.New("nil request")
	}
	const prefix = "Bearer "
	got := r.Header.Get("Authorization")
	if !strings.HasPrefix(got, prefix) || a.Token == "" {
		return errors.New("invalid bearer token")
	}
	provided := strings.TrimSpace(strings.TrimPrefix(got, prefix))
	if subtle.ConstantTimeCompare([]byte(provided), []byte(a.Token)) != 1 {
		return errors.New("invalid bearer token")
	}
	return nil
}

// TailnetHandler returns an authenticated, read-only HTTP handler only when
// explicitly enabled.  Supported routes are GET /health and GET /status.
func (s *Supervisor) TailnetHandler(cfg TailnetHookConfig) (http.Handler, error) {
	if !cfg.Enabled {
		return nil, ErrTailnetHookDisabled
	}
	if cfg.Authenticator == nil {
		return nil, ErrTailnetAuthenticatorRequired
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := cfg.Authenticator.Authenticate(r); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var value any
		switch r.URL.Path {
		case "/health", "/healthz":
			value = s.Health()
		case "/status":
			value = s.Status()
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
	}), nil
}

func boundedError(err error) string {
	if err == nil {
		return ""
	}
	text := strings.Join(strings.Fields(err.Error()), " ")
	if len(text) > 512 {
		text = text[:512]
	}
	return text
}

func ensureOwnerDir(path string) error {
	if path == "" {
		return errors.New("state directory is empty")
	}
	if err := rejectSymlinkComponents(path); err != nil {
		return err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("state path is not a directory: %s", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%w: %s mode %o", ErrInsecurePermissions, path, info.Mode().Perm())
	}
	if !ownedByCurrentUser(info) {
		return fmt.Errorf("%w: %s is not owned by the current user", ErrInsecurePermissions, path)
	}
	return nil
}

func ensureOwnerStateFile(path string) error {
	if path == "" {
		return nil
	}
	if err := rejectSymlinkComponents(path); err != nil {
		return err
	}
	if err := ensureOwnerDir(filepath.Dir(path)); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("state path is not a regular file: %s", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%w: %s mode %o", ErrInsecurePermissions, path, info.Mode().Perm())
	}
	if !ownedByCurrentUser(info) {
		return fmt.Errorf("%w: %s is not owned by the current user", ErrInsecurePermissions, path)
	}
	return nil
}

func listenOwnerSocket(path string) (net.Listener, error) {
	if err := unixsocket.ValidatePathLength(path); err != nil {
		return nil, err
	}
	if err := rejectSymlinkComponents(path); err != nil {
		return nil, err
	}
	if err := ensureOwnerDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%w: %s", ErrSocketExists, path)
		}
		if info.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("%w: %s mode %o", ErrInsecurePermissions, path, info.Mode().Perm())
		}
		if !ownedByCurrentUser(info) {
			return nil, fmt.Errorf("%w: socket %s is not owned by the current user", ErrInsecurePermissions, path)
		}
		// A pre-lock-version supervisor may still own this socket. A successful
		// connect proves liveness even while its startup recovery blocks RPCs.
		conn, dialErr := net.DialTimeout("unix", path, 250*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, ErrAlreadyRunning
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%w: cannot prove socket stale", ErrSocketExists)
		}
		current, statErr := os.Lstat(path)
		if statErr != nil || !os.SameFile(info, current) {
			return nil, ErrSocketExists
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	identity, err := os.Lstat(path)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	owned := &ownedListener{Listener: ln, path: path, identity: identity}
	if err := os.Chmod(path, 0600); err != nil {
		_ = owned.Close()
		return nil, err
	}
	return owned, nil
}

// rejectSymlinkComponents inspects every existing component with Lstat before
// any operation can follow a link. Once a component is absent, later
// components cannot already exist beneath it, so the walk can stop safely.
func rejectSymlinkComponents(path string) error {
	if path == "" {
		return errors.New("path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	volume := filepath.VolumeName(abs)
	remainder := strings.TrimPrefix(abs, volume)
	root := volume + string(filepath.Separator)
	if strings.HasPrefix(remainder, string(filepath.Separator)) {
		remainder = strings.TrimPrefix(remainder, string(filepath.Separator))
	} else {
		root = volume
	}
	current := root
	for _, component := range strings.Split(remainder, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlinkPath, current)
		}
	}
	return nil
}

func ownedByCurrentUser(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return uint64(stat.Uid) == uint64(os.Geteuid())
}

// Request sends one local JSON-line request to a running supervisor.  It is a
// deliberately tiny helper for parent CLI integration and is not used by the
// managed service itself.
func Request(ctx context.Context, socketPath, op string) (RPCResponse, error) {
	var response RPCResponse
	if err := unixsocket.ValidatePathLength(socketPath); err != nil {
		return response, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return response, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(RPCRequest{Op: op}); err != nil {
		return response, err
	}
	if err := json.NewDecoder(bufio.NewReader(io.LimitReader(conn, 64<<10))).Decode(&response); err != nil {
		return response, err
	}
	if !response.OK {
		if response.Error == "" {
			response.Error = "supervisor request failed"
		}
		return response, errors.New(response.Error)
	}
	return response, nil
}
