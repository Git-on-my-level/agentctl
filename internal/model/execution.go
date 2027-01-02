package model

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/ids"
)

const SchemaVersion = 1

type Authority string

const (
	AuthorityNative  Authority = "native"
	AuthorityMultica Authority = "multica"
)

type Mode string

const (
	ModeDirect  Mode = "direct"
	ModeMultica Mode = "multica"
)

type Acquisition string

const (
	AcquisitionLaunched Acquisition = "launched"
	AcquisitionAttached Acquisition = "attached"
	AcquisitionPromoted Acquisition = "promoted"
)

type State string

const (
	StateCreated   State = "created"
	StateStarting  State = "starting"
	StateRunning   State = "running"
	StateWaiting   State = "waiting"
	StateAttention State = "attention"
	StateCompleted State = "completed"
	StateFailed    State = "failed"
	StateCancelled State = "cancelled"
	StateOrphaned  State = "orphaned"
)

type Liveness string

const (
	LivenessUnknown     Liveness = "unknown"
	LivenessAlive       Liveness = "alive"
	LivenessBlocked     Liveness = "blocked"
	LivenessExited      Liveness = "exited"
	LivenessUnreachable Liveness = "unreachable"
)

func (s State) Terminal() bool {
	return s == StateCompleted || s == StateFailed || s == StateCancelled || s == StateOrphaned
}

// NativeRecoveryParked marks an intentional pause after the owned child exited,
// not a missing runner lease. Continuing still requires a verified session route.
func (e Execution) NativeRecoveryParked() bool {
	return e.Authority == AuthorityNative && e.State == StateAttention && e.Liveness == LivenessBlocked &&
		e.SourceState != nil && (*e.SourceState == "paused_network" || *e.SourceState == "paused_capacity") &&
		e.Observation.Integrity == IntegrityVerified
}

type SourceBinding struct {
	Kind        string  `json:"kind"`
	AliasID     ids.ID  `json:"alias_id"`
	Fingerprint string  `json:"fingerprint"`
	OpaqueID    *string `json:"opaque_id,omitempty"`
}

type CapabilityStatus string

const (
	CapabilitySupported   CapabilityStatus = "supported"
	CapabilityDegraded    CapabilityStatus = "degraded"
	CapabilityUnavailable CapabilityStatus = "unavailable"
)

type CapabilityItem struct {
	Name             string           `json:"name"`
	Status           CapabilityStatus `json:"status"`
	Source           string           `json:"source"`
	SemanticsVersion int              `json:"semantics_version,omitempty"`
	Constraints      map[string]any   `json:"constraints,omitempty"`
	Reason           *string          `json:"reason,omitempty"`
}
type CapabilitySnapshot struct {
	NegotiatedAt   time.Time        `json:"negotiated_at"`
	AdapterVersion string           `json:"adapter_version"`
	BackendVersion *string          `json:"backend_version"`
	Items          []CapabilityItem `json:"items"`
}

type ObservationSource string

const (
	ObservationDurableOutbox ObservationSource = "durable_outbox"
	ObservationNativeStream  ObservationSource = "native_stream"
	ObservationStatusAPI     ObservationSource = "status_api"
	ObservationStateFile     ObservationSource = "state_file"
	ObservationPoll          ObservationSource = "poll"
	ObservationProcess       ObservationSource = "process"
	ObservationReconciled    ObservationSource = "reconciled"
	ObservationUnknown       ObservationSource = "unknown"
)

type Integrity string

const (
	IntegrityVerified   Integrity = "verified"
	IntegrityDegraded   Integrity = "degraded"
	IntegrityConflicted Integrity = "conflicted"
	IntegrityUnknown    Integrity = "unknown"
)

type Observation struct {
	Source          ObservationSource `json:"source"`
	Integrity       Integrity         `json:"integrity"`
	ObservedAt      time.Time         `json:"observed_at"`
	FreshForSeconds *int              `json:"fresh_for_seconds"`
}

// MaxLaunchPID is the largest PID reconcile will treat as a recorded owner.
// It matches the Linux PID_MAX_LIMIT default of 2^22-1.
const MaxLaunchPID = 4194303

// LaunchIdentity is written once by the launcher at process start. A numeric
// session id in a source binding is not a substitute: session discovery
// overwrites that binding and must leave this record alone.
type LaunchIdentity struct {
	PID                   int       `json:"pid"`
	StartedAt             time.Time `json:"started_at"`
	StartTicks            int64     `json:"start_ticks,omitempty"`
	PIDNamespaceIno       uint64    `json:"pid_namespace_ino,omitempty"`
	ProcfsPIDNamespaceIno uint64    `json:"procfs_pid_namespace_ino,omitempty"`
}

func (l LaunchIdentity) Validate() error {
	if l.PID <= 0 || l.PID > MaxLaunchPID {
		return errors.New("invalid pid")
	}
	if l.StartedAt.IsZero() {
		return errors.New("started_at is required")
	}
	if l.StartTicks < 0 {
		return errors.New("invalid start_ticks")
	}
	return nil
}

// RetainLaunch records the launcher identity only when the execution does not
// already have one. Later session discovery cannot replace it.
func (e *Execution) RetainLaunch(pid int, started time.Time, startTicks int64, pidNamespaceIno, procfsPIDNamespaceIno uint64) {
	if e == nil || e.Launch != nil || pid <= 0 || pid > MaxLaunchPID || started.IsZero() {
		return
	}
	e.Launch = &LaunchIdentity{PID: pid, StartedAt: started.UTC(), StartTicks: startTicks, PIDNamespaceIno: pidNamespaceIno, ProcfsPIDNamespaceIno: procfsPIDNamespaceIno}
}

type PromotionState string

const (
	PromotionPlanned          PromotionState = "planned"
	PromotionAuthorityCreated PromotionState = "authority_created"
	PromotionBindingsRecorded PromotionState = "bindings_recorded"
	PromotionActive           PromotionState = "active"
	PromotionRecoveryRequired PromotionState = "recovery_required"
)

type PromotionLink struct {
	Role                   string          `json:"role"`
	CounterpartExecutionID ids.ExecutionID `json:"counterpart_execution_id"`
	PromotionKey           string          `json:"promotion_key"`
	State                  PromotionState  `json:"state"`
}
type Continuation struct {
	SameSessionRequired bool `json:"same_session_required"`
}
type ExecutionProvenance struct {
	PortableSkillDigest string `json:"portable_skill_digest,omitempty"`
	ContextDigest       string `json:"context_digest,omitempty"`
	HandoffDigest       string `json:"handoff_digest,omitempty"`
}
type TaskContract struct {
	ObjectiveSummary      string               `json:"objective_summary,omitempty"`
	SideEffectBoundary    string               `json:"side_effect_boundary,omitempty"`
	AcceptanceRef         *ids.ContextID       `json:"acceptance_ref,omitempty"`
	ExpectedArtifactKinds []string             `json:"expected_artifact_kinds,omitempty"`
	Continuation          *Continuation        `json:"continuation,omitempty"`
	Provenance            *ExecutionProvenance `json:"provenance,omitempty"`
}

func (c TaskContract) Validate() error {
	if len(c.ObjectiveSummary) > 2048 {
		return errors.New("objective summary exceeds 2048 bytes")
	}
	if c.Provenance != nil {
		for name, digest := range map[string]string{
			"portable_skill_digest": c.Provenance.PortableSkillDigest,
			"context_digest":        c.Provenance.ContextDigest,
			"handoff_digest":        c.Provenance.HandoffDigest,
		} {
			if digest != "" && !hashPattern.MatchString(digest) {
				return fmt.Errorf("invalid task provenance %s", name)
			}
		}
	}
	return nil
}

// ValidateInput applies the stricter contract for a new --task-contract file.
// Validate intentionally remains tolerant because execution schema v1 was
// already writable before direct task-contract input existed.
func (c TaskContract) ValidateInput() error {
	if c.ObjectiveSummary == "" && c.SideEffectBoundary == "" && c.AcceptanceRef == nil && c.ExpectedArtifactKinds == nil && c.Continuation == nil && c.Provenance == nil {
		return errors.New("task contract must contain at least one field")
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if c.SideEffectBoundary != "" && !namePattern.MatchString(c.SideEffectBoundary) {
		return errors.New("side effect boundary must match ^[a-z][a-z0-9_.-]{0,63}$")
	}
	if c.AcceptanceRef != nil {
		if _, err := ids.ParseContextID(c.AcceptanceRef.String()); err != nil {
			return fmt.Errorf("acceptance_ref: %w", err)
		}
	}
	if c.ExpectedArtifactKinds != nil && len(c.ExpectedArtifactKinds) == 0 {
		return errors.New("expected artifact kinds must not be empty when present")
	}
	if len(c.ExpectedArtifactKinds) > 16 {
		return errors.New("expected artifact kinds exceed 16 entries")
	}
	seenArtifacts := map[string]struct{}{}
	for _, kind := range c.ExpectedArtifactKinds {
		if !namePattern.MatchString(kind) {
			return fmt.Errorf("invalid expected artifact kind %q", kind)
		}
		if _, exists := seenArtifacts[kind]; exists {
			return fmt.Errorf("duplicate expected artifact kind %q", kind)
		}
		seenArtifacts[kind] = struct{}{}
	}
	if c.Provenance != nil && c.Provenance.PortableSkillDigest == "" && c.Provenance.ContextDigest == "" && c.Provenance.HandoffDigest == "" {
		return errors.New("provenance must contain at least one digest when present")
	}
	return nil
}

type WorkspaceKind string

const WorkspaceGitWorktree WorkspaceKind = "git_worktree"

// WorkspaceIdentity is launch-time provenance for a direct execution. It is
// evidence about where the native process started, not a lock or a claim that
// the process still owns the worktree. GitDir distinguishes linked worktrees;
// GitCommonDir groups worktrees belonging to the same repository.
type WorkspaceIdentity struct {
	Kind          WorkspaceKind `json:"kind"`
	Root          string        `json:"root"`
	GitDir        string        `json:"git_dir"`
	GitCommonDir  string        `json:"git_common_dir"`
	HeadOID       string        `json:"head_oid,omitempty"`
	HeadRef       string        `json:"head_ref,omitempty"`
	OperationRefs []string      `json:"operation_refs,omitempty"`
}

// OperationFailure is bounded coordination metadata, never upstream text.
type OperationFailure struct {
	Stage                   string    `json:"stage"`
	Category                string    `json:"category"`
	UpstreamExitCode        int       `json:"upstream_exit_code"`
	Retryable               bool      `json:"retryable"`
	RemoteCreationUncertain bool      `json:"remote_creation_uncertain"`
	RecordedAt              time.Time `json:"recorded_at"`
}

type CallerHarness string

const (
	CallerAntigravity CallerHarness = "antigravity"
	CallerHermes      CallerHarness = "hermes"
	CallerClaudeCode  CallerHarness = "claude-code"
	CallerCodex       CallerHarness = "codex"
	CallerCursor      CallerHarness = "cursor"
	CallerOMP         CallerHarness = "omp"
	CallerGrok        CallerHarness = "grok"
	CallerZCode       CallerHarness = "zcode"
	CallerDevin       CallerHarness = "devin"
	CallerOther       CallerHarness = "other"
)

type CallerProvenance string

const CallerDeclared CallerProvenance = "caller_declared"

// ExecutionCaller is an explicit launch-time declaration, not authenticated
// identity or inference from the target adapter. An absent caller is unknown.
type ExecutionCaller struct {
	Harness    CallerHarness    `json:"harness"`
	Provenance CallerProvenance `json:"provenance"`
}

func (c ExecutionCaller) Validate() error {
	switch c.Harness {
	case CallerAntigravity, CallerHermes, CallerClaudeCode, CallerCodex, CallerCursor, CallerOMP, CallerGrok, CallerZCode, CallerDevin, CallerOther:
	default:
		return errors.New("invalid caller harness")
	}
	if c.Provenance != CallerDeclared {
		return errors.New("invalid caller provenance")
	}
	return nil
}

const maxTokenUsageCount = int64(1<<53 - 1)

// UsageWindow is a point-in-time snapshot of native subscription limits.
type UsageWindow struct {
	Plan                   string     `json:"plan,omitempty"`
	PrimaryUsedPercent     *float64   `json:"primary_used_percent,omitempty"`
	PrimaryWindowMinutes   int64      `json:"primary_window_minutes,omitempty"`
	PrimaryResetsAt        *time.Time `json:"primary_resets_at,omitempty"`
	SecondaryUsedPercent   *float64   `json:"secondary_used_percent,omitempty"`
	SecondaryWindowMinutes int64      `json:"secondary_window_minutes,omitempty"`
	SecondaryResetsAt      *time.Time `json:"secondary_resets_at,omitempty"`
}

var usageIdentifier = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)

// Pool accounts follow the capacity candidate naming rules.
var usagePoolAccount = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func ValidUsageIdentifier(value string) bool {
	return ValidUsageLabel(value) || usagePoolAccount.MatchString(value)
}

func ValidUsageLabel(value string) bool {
	return usageIdentifier.MatchString(value)
}

func (w UsageWindow) Validate() error {
	if w.Plan != "" && !ValidUsageLabel(w.Plan) {
		return errors.New("invalid usage plan")
	}
	for _, percent := range []*float64{w.PrimaryUsedPercent, w.SecondaryUsedPercent} {
		if percent != nil && (*percent < 0 || math.IsNaN(*percent) || math.IsInf(*percent, 0)) {
			return errors.New("invalid usage percentage")
		}
	}
	for _, minutes := range []int64{w.PrimaryWindowMinutes, w.SecondaryWindowMinutes} {
		if minutes != 0 && (minutes < 1 || minutes > maxTokenUsageCount) {
			return errors.New("invalid usage window duration")
		}
	}
	return nil
}

// TokenUsage contains numeric counters for one execution, with cache reads
// and writes separate from input.
type TokenUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read,omitempty"`
	CacheWrite int64 `json:"cache_write,omitempty"`
	Reasoning  int64 `json:"reasoning,omitempty"`
	// Saturated reports that exact totals exceeded the JSON-safe integer bound.
	Saturated bool `json:"saturated,omitempty"`
}

func (u TokenUsage) Validate() error {
	if u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 || u.Reasoning < 0 || u.Input > maxTokenUsageCount || u.Output > maxTokenUsageCount || u.CacheRead > maxTokenUsageCount || u.CacheWrite > maxTokenUsageCount || u.Reasoning > maxTokenUsageCount {
		return errors.New("token usage counters must be within the JSON-safe non-negative integer range")
	}
	return nil
}

func (u *TokenUsage) Add(next TokenUsage) {
	if u == nil {
		return
	}
	u.Input = addTokenUsageCounts(u.Input, next.Input, &u.Saturated)
	u.Output = addTokenUsageCounts(u.Output, next.Output, &u.Saturated)
	u.CacheRead = addTokenUsageCounts(u.CacheRead, next.CacheRead, &u.Saturated)
	u.CacheWrite = addTokenUsageCounts(u.CacheWrite, next.CacheWrite, &u.Saturated)
	u.Reasoning = addTokenUsageCounts(u.Reasoning, next.Reasoning, &u.Saturated)
	u.Saturated = u.Saturated || next.Saturated
}

func addTokenUsageCounts(current, next int64, saturated *bool) int64 {
	if next < 0 || current > maxTokenUsageCount-next {
		*saturated = true
		return maxTokenUsageCount
	}
	return current + next
}

// NativeRateLimit is the latest explicit structured provider retry observed for
// an execution. It is replaced by later retry evidence and cleared when an
// OpenCode execution advances beyond its retry phase.
type NativeRateLimit struct {
	Attempt           int        `json:"attempt"`
	RetryAfterMS      int64      `json:"retry_after_ms,omitempty"`
	NextRetryAt       *time.Time `json:"next_retry_at,omitempty"`
	ProviderErrorType string     `json:"provider_error_type,omitempty"`
	HTTPStatus        int        `json:"http_status"`
}

func (r NativeRateLimit) Validate() error {
	if r.Attempt < 1 || r.RetryAfterMS < 0 || r.HTTPStatus != 429 {
		return errors.New("invalid native rate-limit metadata")
	}
	if r.NextRetryAt != nil && r.NextRetryAt.IsZero() {
		return errors.New("next retry timestamp is zero")
	}
	if r.ProviderErrorType != "" && !nativeRateLimitProviderErrorType.MatchString(r.ProviderErrorType) {
		return errors.New("invalid provider error type")
	}
	return nil
}

// nativeRateLimitProviderErrorType is the bounded, content-free classifier shape
// emitted by adapters. A bare token (for example a credential-shaped value) is
// never valid; unknown provider namespaces become "unclassified" at the parser.
var nativeRateLimitProviderErrorType = regexp.MustCompile(`^(?:unclassified|provider\.[a-z0-9][a-z0-9._-]{0,54})$`)

// HostLoadWait records the owner's most recent published load gate sample.
type HostLoadWait struct {
	Load5          float64 `json:"load5"`
	ReleaseBelow   float64 `json:"release_below"`
	PollIntervalMS int64   `json:"poll_interval_ms"`
}

// ProviderAdmission is local scheduling evidence for a matched native launch.
type ProviderAdmission struct {
	HostLoad  *HostLoadWait `json:"host_load,omitempty"`
	Bucket    string        `json:"bucket"`
	Priority  string        `json:"priority"`
	Phase     string        `json:"phase"`
	Position  int           `json:"position,omitempty"`
	Window    int           `json:"window,omitempty"`
	GrantedAt *time.Time    `json:"granted_at,omitempty"`
	Warning   string        `json:"warning,omitempty"`
}

func (a *ProviderAdmission) Validate() error {
	if a == nil {
		return nil
	}
	if h := a.HostLoad; h != nil && (h.ReleaseBelow <= 0 || h.Load5 < h.ReleaseBelow || h.PollIntervalMS <= 0) {
		return errors.New("invalid host load admission metadata")
	}
	if !namePattern.MatchString(a.Bucket) || strings.Contains(a.Bucket, ".") ||
		a.Priority != "interactive" && a.Priority != "background" || a.Position < 0 || a.Window < 0 || a.Window > 256 ||
		a.GrantedAt != nil && a.GrantedAt.IsZero() || a.Warning != "" && !namePattern.MatchString(a.Warning) {
		return errors.New("invalid provider admission metadata")
	}
	switch a.Phase {
	case "planned", "queued", "granted", "bypassed", "disabled", "cancelled", "aborted":
		return nil
	default:
		return errors.New("invalid provider admission phase")
	}
}

func (e Execution) ProviderQueued() bool {
	return !e.State.Terminal() && e.Admission != nil && e.Admission.Phase == "queued"
}

type Execution struct {
	UncollectedChildren  []UncollectedChild `json:"uncollected_children,omitempty"`
	ChildExitRecheck     bool               `json:"child_exit_recheck,omitempty"`
	ChildExitGuard       *ChildExitGuard    `json:"child_exit_guard,omitempty"`
	AutoContinuationOf   *ids.ExecutionID   `json:"auto_continuation_of,omitempty"`
	RetryOf              *ids.ExecutionID   `json:"retry_of,omitempty"`
	OpenCodeRecovery     *OpenCodeRecovery  `json:"opencode_recovery,omitempty"`
	RecoveryChain        []ids.ExecutionID  `json:"recovery_chain,omitempty"`
	CallerIdentity       *CallerIdentity    `json:"caller_identity,omitempty"`
	Caller               *ExecutionCaller   `json:"caller,omitempty"`
	LastOperationFailure *OperationFailure  `json:"last_operation_failure,omitempty"`
	SchemaVersion        int                `json:"schema_version"`
	ID                   ids.ExecutionID    `json:"id"`
	OriginHostID         ids.HostID         `json:"origin_host_id"`
	Revision             uint64             `json:"revision"`
	Authority            Authority          `json:"authority"`
	Adapter              string             `json:"adapter"`
	Mode                 Mode               `json:"mode"`
	Acquisition          Acquisition        `json:"acquisition"`
	State                State              `json:"state"`
	Liveness             Liveness           `json:"liveness"`
	SourceState          *string            `json:"source_state,omitempty"`
	SourceBindings       []SourceBinding    `json:"source_bindings"`
	Capabilities         CapabilitySnapshot `json:"capabilities"`
	ReviewLog            string             `json:"review_log,omitempty"`
	Labels               []string           `json:"labels,omitempty"`
	CWD                  *string            `json:"cwd,omitempty"`
	Repository           *string            `json:"repository,omitempty"`
	Workspace            *WorkspaceIdentity `json:"workspace,omitempty"`
	ParentExecutionID    *ids.ExecutionID   `json:"parent_execution_id"`
	Supersedes           []ids.ExecutionID  `json:"supersedes"`
	SupersededBy         *ids.ExecutionID   `json:"superseded_by"`
	Promotion            *PromotionLink     `json:"promotion"`
	TaskContract         *TaskContract      `json:"task_contract,omitempty"`
	CloudReceipt         *CloudReceipt      `json:"cloud_receipt,omitempty"`
	Delegation           *DelegationBinding `json:"delegation,omitempty"`
	UsageAccount         string             `json:"usage_account,omitempty"`
	Billing              string             `json:"billing,omitempty"`
	UsageWindow          *UsageWindow       `json:"usage_window,omitempty"`
	TokenUsage           *TokenUsage        `json:"token_usage,omitempty"`
	RateLimit            *NativeRateLimit   `json:"rate_limit,omitempty"`
	CreatedAt            time.Time          `json:"created_at"`
	StartedAt            *time.Time         `json:"started_at,omitempty"`
	// Launch is the process the launcher recorded at start. Session discovery
	// must not overwrite it. Reconcile accepts a PID only from this record.
	Launch *LaunchIdentity `json:"launch,omitempty"`
	// OwnerLaunch identifies the agentctl process collecting this native child.
	// A gone child alone does not prove its live owner lost the result.
	OwnerLaunch     *LaunchIdentity    `json:"owner_launch,omitempty"`
	KeepLocalReason string             `json:"keep_local_reason,omitempty"`
	Admission       *ProviderAdmission `json:"admission,omitempty"`
	DeadlineAt      *time.Time         `json:"deadline_at,omitempty"`
	UpdatedAt       time.Time          `json:"updated_at"`
	// ProgressAt is newly recorded task progress, not a probe or heartbeat.
	// Nil preserves unknown history; UpdatedAt is never a backfill source.
	ProgressAt  *time.Time  `json:"progress_at"`
	TerminalAt  *time.Time  `json:"terminal_at"`
	Observation Observation `json:"observation"`
}

var (
	adapterPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)
	namePattern    = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	labelPattern   = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,127}$`)
	hashPattern    = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	gitOIDPattern  = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
)

func ValidKeepLocalReason(reason string) bool {
	return reason != "" && strings.TrimSpace(reason) == reason && len(reason) <= 256 && utf8.ValidString(reason) && strings.IndexFunc(reason, unicode.IsControl) < 0
}

func (e Execution) Validate() error {
	if e.KeepLocalReason != "" && !ValidKeepLocalReason(e.KeepLocalReason) {
		return errors.New("invalid keep_local_reason")
	}
	if err := validateUncollectedChildren(e.UncollectedChildren); err != nil {
		return err
	}
	if e.ChildExitGuard != nil {
		if err := e.ChildExitGuard.Validate(); err != nil {
			return err
		}
	}
	if e.AutoContinuationOf != nil {
		if _, err := ids.ParseExecutionID(e.AutoContinuationOf.String()); err != nil {
			return err
		}
		if *e.AutoContinuationOf == e.ID {
			return errors.New("automatic continuation cannot reference itself")
		}
	}

	if e.ParentExecutionID != nil {
		if _, err := ids.ParseExecutionID(e.ParentExecutionID.String()); err != nil || *e.ParentExecutionID == e.ID {
			return errors.New("invalid parent execution id")
		}
	}
	if e.CallerIdentity != nil {
		if err := e.CallerIdentity.Validate(); err != nil {
			return err
		}
	}
	if e.Caller != nil {
		if err := e.Caller.Validate(); err != nil {
			return fmt.Errorf("caller: %w", err)
		}
	}
	if e.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version must be %d", SchemaVersion)
	}
	if _, err := ids.ParseExecutionID(e.ID.String()); err != nil {
		return fmt.Errorf("id: %w", err)
	}
	if _, err := ids.ParseHostID(e.OriginHostID.String()); err != nil {
		return fmt.Errorf("origin_host_id: %w", err)
	}
	if e.Revision < 1 {
		return errors.New("revision must be at least 1")
	}
	if !adapterPattern.MatchString(e.Adapter) {
		return errors.New("invalid adapter")
	}
	if (e.Mode == ModeDirect && e.Authority != AuthorityNative) || (e.Mode == ModeMultica && e.Authority != AuthorityMultica) {
		return errors.New("mode and authority disagree")
	}
	if e.Mode != ModeDirect && e.Mode != ModeMultica {
		return errors.New("invalid mode")
	}
	if e.Acquisition != AcquisitionLaunched && e.Acquisition != AcquisitionAttached && e.Acquisition != AcquisitionPromoted {
		return errors.New("invalid acquisition")
	}
	if !validState(e.State) || !validLiveness(e.Liveness) {
		return errors.New("invalid state or liveness")
	}
	if e.State.Terminal() != (e.TerminalAt != nil) {
		return errors.New("terminal_at must be set exactly for terminal state")
	}
	if e.Launch != nil {
		if err := e.Launch.Validate(); err != nil {
			return fmt.Errorf("launch: %w", err)
		}
	}
	if e.OwnerLaunch != nil {
		if err := e.OwnerLaunch.Validate(); err != nil {
			return fmt.Errorf("owner launch: %w", err)
		}
	}
	if e.CreatedAt.IsZero() || e.UpdatedAt.IsZero() || e.Observation.ObservedAt.IsZero() {
		return errors.New("required timestamp is zero")
	}
	if err := e.Admission.Validate(); err != nil {
		return err
	}
	if e.DeadlineAt != nil && e.DeadlineAt.IsZero() {
		return errors.New("deadline_at is zero")
	}
	if e.UpdatedAt.Before(e.CreatedAt) {
		return errors.New("updated_at precedes created_at")
	}
	if e.Observation.FreshForSeconds != nil && *e.Observation.FreshForSeconds < 0 {
		return errors.New("fresh_for_seconds is negative")
	}
	if !validObservation(e.Observation.Source) || !validIntegrity(e.Observation.Integrity) {
		return errors.New("invalid observation")
	}
	for i, b := range e.SourceBindings {
		if err := validateBinding(b); err != nil {
			return fmt.Errorf("source_bindings[%d]: %w", i, err)
		}
	}
	if e.Capabilities.AdapterVersion == "" || e.Capabilities.NegotiatedAt.IsZero() {
		return errors.New("invalid capability snapshot")
	}
	if len(e.Labels) > 16 {
		return errors.New("too many labels")
	}
	seenLabels := map[string]struct{}{}
	for _, label := range e.Labels {
		if !labelPattern.MatchString(label) {
			return errors.New("invalid label")
		}
		if _, exists := seenLabels[label]; exists {
			return errors.New("duplicate label")
		}
		seenLabels[label] = struct{}{}
	}
	for _, item := range e.Capabilities.Items {
		if !namePattern.MatchString(item.Name) || !namePattern.MatchString(item.Source) {
			return errors.New("invalid capability item")
		}
	}
	if e.Promotion != nil {
		if e.Promotion.Role != "source" && e.Promotion.Role != "target" {
			return errors.New("invalid promotion role")
		}
		if _, err := ids.ParseExecutionID(e.Promotion.CounterpartExecutionID.String()); err != nil {
			return fmt.Errorf("promotion counterpart: %w", err)
		}
		if !hashPattern.MatchString(e.Promotion.PromotionKey) {
			return errors.New("invalid promotion key")
		}
		switch e.Promotion.State {
		case PromotionPlanned, PromotionAuthorityCreated, PromotionBindingsRecorded, PromotionActive, PromotionRecoveryRequired:
		default:
			return errors.New("invalid promotion state")
		}
	}
	if e.TaskContract != nil {
		if err := e.TaskContract.Validate(); err != nil {
			return fmt.Errorf("task_contract: %w", err)
		}
	}
	if f := e.LastOperationFailure; f != nil {
		if (f.Stage != "issue_create" && f.Stage != "issue_read" && f.Stage != "issue_activate") || f.RecordedAt.IsZero() || f.UpstreamExitCode < -1 || f.UpstreamExitCode > 255 {
			return errors.New("invalid operation failure metadata")
		}
		switch f.Category {
		case "upstream_failure", "interrupted", "invalid_arguments", "authentication_required", "authorization_denied", "timeout", "invalid_json", "trailing_output":
		default:
			return errors.New("invalid operation failure category")
		}
	}
	if e.Delegation != nil {
		if err := e.Delegation.Validate(); err != nil {
			return fmt.Errorf("delegation: %w", err)
		}
		if e.Delegation.Resolved.Authority != e.Authority {
			return errors.New("delegation authority disagrees with execution")
		}
	}
	if e.Workspace != nil {
		if err := validateWorkspace(*e.Workspace); err != nil {
			return fmt.Errorf("workspace: %w", err)
		}
	}
	if e.UsageAccount != "" && !ValidUsageIdentifier(e.UsageAccount) {
		return errors.New("invalid usage account")
	}
	if e.Billing != "" && e.Billing != "subscription" {
		return errors.New("invalid billing")
	}
	if e.UsageWindow != nil {
		if err := e.UsageWindow.Validate(); err != nil {
			return err
		}
	}
	if e.TokenUsage != nil {
		if err := e.TokenUsage.Validate(); err != nil {
			return fmt.Errorf("token_usage: %w", err)
		}
	}
	if e.RateLimit != nil {
		if err := e.RateLimit.Validate(); err != nil {
			return fmt.Errorf("rate_limit: %w", err)
		}
	}
	if e.RetryOf != nil {
		if _, err := ids.ParseExecutionID(e.RetryOf.String()); err != nil || *e.RetryOf == e.ID ||
			e.Adapter != "opencode" || e.Authority != AuthorityNative || len(e.Supersedes) != 1 || e.Supersedes[0] != *e.RetryOf {
			return errors.New("invalid OpenCode recovery predecessor")
		}
	}
	if r := e.OpenCodeRecovery; r != nil {
		if e.Adapter != "opencode" || e.Authority != AuthorityNative || e.State != StateFailed ||
			!r.Kind.validAttempt(r.Attempt) || !r.validDiagnostic() || r.NotBefore.IsZero() || !r.ExpiresAt.After(r.NotBefore) {
			return errors.New("invalid OpenCode recovery schedule")
		}
	}
	if len(e.RecoveryChain) != 0 && (e.Adapter != "opencode" || !e.RemoteForwarded() ||
		!ValidOpenCodeRecoveryChain(e.RecoveryChain, e.Delegation.RemotePlan.ExecutionID)) {
		return errors.New("invalid remote OpenCode recovery chain")
	}
	return nil
}

func ValidateTransition(previous, next Execution) error {
	if !reflect.DeepEqual(previous.AutoContinuationOf, next.AutoContinuationOf) {
		return errors.New("automatic continuation provenance is immutable")
	}
	if !reflect.DeepEqual(previous.RetryOf, next.RetryOf) {
		return errors.New("automatic recovery provenance is immutable")
	}
	if !reflect.DeepEqual(previous.ParentExecutionID, next.ParentExecutionID) || !reflect.DeepEqual(previous.CallerIdentity, next.CallerIdentity) {
		return errors.New("execution launch attribution is immutable")
	}
	if !reflect.DeepEqual(previous.Caller, next.Caller) {
		return errors.New("execution caller is immutable")
	}
	if previous.ID != next.ID || previous.OriginHostID != next.OriginHostID {
		return errors.New("execution identity is immutable")
	}
	if previous.Authority != next.Authority || previous.Mode != next.Mode || previous.Acquisition != next.Acquisition {
		return errors.New("execution authority and acquisition are immutable")
	}
	if previous.KeepLocalReason != next.KeepLocalReason {
		return errors.New("execution keep_local_reason is immutable")
	}
	// A remote recovery can advance to a new physical attempt and log.
	if previous.ReviewLog != next.ReviewLog && !(previous.RemoteForwarded() && next.State.Terminal() && next.ReviewLog != "") {
		return errors.New("review log reference cannot change")
	}
	if !slices.Equal(previous.Labels, next.Labels) {
		return errors.New("execution labels are immutable")
	}
	if !reflect.DeepEqual(previous.TaskContract, next.TaskContract) {
		return errors.New("execution task contract is immutable")
	}
	if !reflect.DeepEqual(previous.Delegation, next.Delegation) {
		return errors.New("execution delegation binding is immutable")
	}
	if !workspaceIdentityEqual(previous.Workspace, next.Workspace) {
		return errors.New("execution workspace is immutable")
	}
	if previous.CreatedAt != next.CreatedAt {
		return errors.New("created_at is immutable")
	}
	if previous.State.Terminal() && previous.State != next.State {
		return errors.New("terminal execution state is immutable")
	}
	if previous.SupersededBy != nil && (next.SupersededBy == nil || *previous.SupersededBy != *next.SupersededBy) {
		return errors.New("superseded_by is assigned once")
	}
	return next.Validate()
}

func validateWorkspace(v WorkspaceIdentity) error {
	if v.Kind != WorkspaceGitWorktree {
		return errors.New("invalid kind")
	}
	if v.Root == "" || v.GitDir == "" || v.GitCommonDir == "" {
		return errors.New("root, git_dir, and git_common_dir are required")
	}
	for _, path := range []string{v.Root, v.GitDir, v.GitCommonDir} {
		if len(path) > 32768 || strings.ContainsAny(path, "\x00\r\n") {
			return errors.New("invalid workspace path")
		}
	}
	if v.HeadOID != "" {
		if !gitOIDPattern.MatchString(v.HeadOID) {
			return errors.New("invalid head_oid")
		}
	}
	if strings.ContainsAny(v.HeadRef, "\r\n") || len(v.HeadRef) > 1024 {
		return errors.New("invalid head_ref")
	}
	seen := map[string]struct{}{}
	for _, operation := range v.OperationRefs {
		switch operation {
		case "bisect", "cherry_pick", "merge", "rebase", "revert":
		default:
			return errors.New("invalid operation_ref")
		}
		if _, ok := seen[operation]; ok {
			return errors.New("duplicate operation_ref")
		}
		seen[operation] = struct{}{}
	}
	if !slices.IsSorted(v.OperationRefs) {
		return errors.New("operation_refs must be sorted")
	}
	return nil
}

func workspaceIdentityEqual(a, b *WorkspaceIdentity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Kind == b.Kind && a.Root == b.Root && a.GitDir == b.GitDir &&
		a.GitCommonDir == b.GitCommonDir && a.HeadOID == b.HeadOID &&
		a.HeadRef == b.HeadRef && slices.Equal(a.OperationRefs, b.OperationRefs)
}

func validState(v State) bool {
	switch v {
	case StateCreated, StateStarting, StateRunning, StateWaiting, StateAttention, StateCompleted, StateFailed, StateCancelled, StateOrphaned:
		return true
	}
	return false
}
func validLiveness(v Liveness) bool {
	switch v {
	case LivenessUnknown, LivenessAlive, LivenessBlocked, LivenessExited, LivenessUnreachable:
		return true
	}
	return false
}
func validObservation(v ObservationSource) bool {
	switch v {
	case ObservationDurableOutbox, ObservationNativeStream, ObservationStatusAPI, ObservationStateFile, ObservationPoll, ObservationProcess, ObservationReconciled, ObservationUnknown:
		return true
	}
	return false
}
func validIntegrity(v Integrity) bool {
	switch v {
	case IntegrityVerified, IntegrityDegraded, IntegrityConflicted, IntegrityUnknown:
		return true
	}
	return false
}
func validateBinding(v SourceBinding) error {
	if !namePattern.MatchString(v.Kind) {
		return errors.New("invalid kind")
	}
	if v.AliasID.IsZero() {
		return errors.New("alias_id is required")
	}
	switch v.AliasID.Type() {
	case ids.TypeSource, ids.TypeProject, ids.TypeIssue, ids.TypeRun:
	default:
		return errors.New("invalid alias_id type")
	}
	if !hashPattern.MatchString(v.Fingerprint) {
		return errors.New("invalid fingerprint")
	}
	return nil
}

// RecordProgress advances known evidence without backfilling unknown history.
func (e *Execution) RecordProgress(at time.Time) {
	if !at.IsZero() && (e.ProgressAt == nil || at.After(*e.ProgressAt)) {
		e.ProgressAt = &at
	}
}
