package model

import (
	"encoding/json"
	"errors"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DelegationBinding pins resolution metadata to an admitted execution. It
// exposes no prompt, executable path, native argv, or credentials in JSON.
type DelegationBinding struct {
	RemotePlan          *DelegationRemotePlan `json:"remote,omitempty"`
	NativePlan          *DelegationNativePlan `json:"-"`
	Continuation        *FollowUpContinuation `json:"continuation,omitempty"`
	RequestSHA256       string                `json:"request_sha256"`
	ConfigurationSHA256 string                `json:"configuration_sha256"`
	// RequestKey is the raw delegate request key, the stable retry key. It is
	// recorded verbatim so run-link registrations can key on it without
	// re-deriving the idempotency digest. Empty on legacy records.
	RequestKey string           `json:"request_key,omitempty"`
	Requested  json.RawMessage  `json:"requested"`
	Resolved   DelegationTarget `json:"resolved"`
	Defaulted  []string         `json:"defaulted"`
	// Capacity records a pool's account choice. Older binaries ignore it, and the
	// stored selector stays the resolved harness and model so they can still read
	// the record after a rollback.
	Capacity *DelegationCapacity `json:"capacity,omitempty"`
}

// DelegationRemotePlan freezes SSH routing and remote identity at admission.
// SSH owns authentication; destinations are operator configuration, never keys.
type DelegationRemotePlan struct {
	Host           string          `json:"host"`
	SSHDestination string          `json:"ssh_destination"`
	ExecutionID    ids.ExecutionID `json:"execution_id"`
	OriginHostID   ids.HostID      `json:"origin_host_id"`
	// Only a destination that reported the first-turn Codex contract can
	// attest to it. Older destinations and legacy bindings leave this empty.
	HandoffContract  string `json:"handoff_contract,omitempty"`
	ProgressReminder bool   `json:"progress_reminder,omitempty"`
}

func (e Execution) RemoteForwarded() bool {
	return e.Delegation != nil && e.Delegation.RemotePlan != nil
}

// DelegationCapacity explains which account a pool chose and why. It holds no
// executable path or credentials.
type DelegationCapacity struct {
	Pool            string               `json:"pool"`
	Mode            string               `json:"mode"`
	Account         string               `json:"account"`
	Reason          string               `json:"reason"`
	FactsStatus     string               `json:"facts_status"`
	FactsAgeSeconds *int64               `json:"facts_age_seconds,omitempty"`
	Considered      []CapacityEvaluation `json:"considered"`
	// InferredFrom is set when the request named no pool: "model" or
	// "family" says which selector field resolved into the pool's only
	// harness and model. Older binaries ignore it.
	InferredFrom string `json:"inferred_from,omitempty"`
}

// Values for DelegationCapacity.InferredFrom.
const (
	CapacityInferredFromModel  = "model"
	CapacityInferredFromFamily = "family"
)

// CapacityEvaluation is one candidate as it looked at selection time. UsedRatio
// is absent when usage was unknown. RecentLaunches counts running work and
// completions not yet included in the limiting window's observation.
type CapacityEvaluation struct {
	Account        string   `json:"account"`
	Model          string   `json:"model"`
	UsedRatio      *float64 `json:"used_ratio,omitempty"`
	Window         string   `json:"window,omitempty"`
	Threshold      float64  `json:"threshold"`
	CutoffExempt   bool     `json:"cutoff_exempt,omitempty"`
	Eligible       bool     `json:"eligible"`
	RecentLaunches int      `json:"recent_launches"`
}

func (c DelegationCapacity) validate() error {
	if len(c.Considered) == 0 || len(c.Considered) > 16 {
		return errors.New("invalid delegation capacity")
	}
	if c.InferredFrom != "" && c.InferredFrom != CapacityInferredFromModel && c.InferredFrom != CapacityInferredFromFamily {
		return errors.New("invalid delegation capacity inference")
	}
	values := []string{c.Pool, c.Mode, c.Account, c.Reason, c.FactsStatus}
	for _, considered := range c.Considered {
		values = append(values, considered.Account, considered.Model)
		if considered.Window != "" {
			values = append(values, considered.Window)
		}
	}
	for _, v := range values {
		if v == "" || utf8.RuneCountInString(v) > 256 || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return errors.New("invalid delegation capacity")
		}
	}
	return nil
}

// FollowUpContinuation records provenance only, never carried text or instructions.
type FollowUpContinuation struct {
	Mode                string              `json:"mode"`
	NativeSessionReused bool                `json:"native_session_reused"`
	PriorResult         *CarryForwardResult `json:"prior_result,omitempty"`
}

type CarryForwardResult struct {
	Source string `json:"source"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

// CloudTarget is the cloud target resolved at delegate preflight. cursor-cloud
// records the GitHub repository and starting branch of the local checkout and
// the pool account. codex-cloud records
// the target repository when one was known, the saved environment that runs
// it, the configured key that chose that environment, and the pool account.
//
// claude-cloud also records the handoff contract and its run tag, and, at
// launch, the read-only baseline of the origin's claude/* branches that
// `await --watch-remote` compares against.
type CloudTarget struct {
	Repo           string `json:"repo,omitempty"`
	Branch         string `json:"branch,omitempty"`
	EnvironmentID  string `json:"environment_id,omitempty"`
	EnvironmentKey string `json:"environment_key,omitempty"`
	Account        string `json:"account,omitempty"`
	// HandoffContract is "default" or "none" for codex-cloud or claude-cloud.
	HandoffContract  string `json:"handoff_contract,omitempty"`
	ProgressReminder bool   `json:"progress_reminder,omitempty"`
	// RunTag is the 8-hex-character Agentctl-Run trailer value of a
	// claude-cloud launch, derived from the profile and request key.
	RunTag string      `json:"run_tag,omitempty"`
	Watch  *CloudWatch `json:"watch,omitempty"`
}

// Values for CloudReceipt.Collection.
const (
	// CloudCollectionAsyncSession marks a receipt for a submitted cloud
	// session whose remote work continues after the local CLI exits. The
	// execution's COMPLETED state describes the submission, never the
	// remote coding job.
	CloudCollectionAsyncSession = "async_cloud_session"
)

// Values for CloudWatch.BaselineStatus.
const (
	CloudWatchBaselineCaptured    = "captured"
	CloudWatchBaselineUnavailable = "unavailable"
)

// CloudWatch is what `await --watch-remote` needs to recognize a cloud
// session's pushes: the repository, the run tag its commits carry, and the
// origin's claude/* branch tips at launch. It holds no credentials, remote
// URLs or prompt text.
type CloudWatch struct {
	Repo   string `json:"repo,omitempty"`
	RunTag string `json:"run_tag,omitempty"`
	// BaselineStatus is "captured" or "unavailable" (offline, timed out, or
	// too many refs); without a baseline only run-tag trailers correlate.
	BaselineStatus string `json:"baseline_status"`
	// BaselineRefs maps the watched refs/heads/claude/* (claude-cloud) or
	// refs/heads/antigravity/* (antigravity-cloud) names to commit IDs at launch.
	BaselineRefs map[string]string `json:"baseline_refs,omitempty"`
}

// CloudReceipt names the cloud session a launch created and, for codex-cloud
// and claude-cloud, the environment, repository and account it was resolved
// against.
type CloudReceipt struct {
	SessionID     string `json:"session_id"`
	SessionURL    string `json:"session_url,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	Repo          string `json:"repo,omitempty"`
	Account       string `json:"account,omitempty"`
	// Collection is "async_cloud_session" for claude-cloud and
	// antigravity-cloud: the receipt proves submission only.
	Collection string      `json:"collection,omitempty"`
	RunTag     string      `json:"run_tag,omitempty"`
	Watch      *CloudWatch `json:"watch,omitempty"`
	// RunID, RunStatus, Branch and PRURL describe a cursor-cloud run: the
	// run this turn created, its terminal status, and the branch and pull
	// request the agent pushed, when it pushed one.
	RunID     string `json:"run_id,omitempty"`
	RunStatus string `json:"run_status,omitempty"`
	// RemoteCancel is what Cursor said when agentctl cancelled the run:
	// requested, already_ended or failed. Empty when no cancel was sent.
	RemoteCancel string `json:"remote_cancel,omitempty"`
	Branch       string `json:"branch,omitempty"`
	PRURL        string `json:"pr_url,omitempty"`
	// antigravity-cloud: the cloud microVM, the Remote Project agy reported,
	// and the conversation UUID the local client generated at launch (also
	// SessionID). Durable results arrive through Git, not this conversation.
	UVMID                string `json:"uvm_id,omitempty"`
	CloudProjectID       string `json:"cloud_project_id,omitempty"`
	CloudProjectName     string `json:"cloud_project_name,omitempty"`
	ClientConversationID string `json:"client_conversation_id,omitempty"`
}

// DelegationNativePlan is private operational metadata retained with the admitted request.
type DelegationNativePlan struct {
	Cloud *CloudTarget `json:"cloud,omitempty"`
	// Env pins reviewed non-secret launcher selectors alongside the argv.
	Env            []string `json:"env,omitempty"`
	Argv           []string `json:"argv"`
	PromptDelivery string   `json:"prompt_delivery"`
	Permissions    string   `json:"permissions,omitempty"`
	// RecipeArgv is set on a follow-up turn, whose Argv already resumes a
	// native session. It keeps the original reviewed recipe so the next turn
	// is built from that recipe rather than from an argv that resumes.
	RecipeArgv []string `json:"recipe_argv,omitempty"`
}

// Recipe returns the prompt-free, session-free argv a follow-up turn starts from.
func (p DelegationNativePlan) Recipe() []string {
	if len(p.RecipeArgv) != 0 {
		return p.RecipeArgv
	}
	return p.Argv
}

type DelegationSettings struct {
	Speed             string `json:"speed,omitempty"`
	Effort            string `json:"effort,omitempty"`
	EffortWarning     string `json:"effort_warning,omitempty"`
	Access            string `json:"access,omitempty"`
	AutoCompactWindow string `json:"auto_compact_window,omitempty"`
}

type DelegationTarget struct {
	Harness   string             `json:"harness"`
	Family    string             `json:"family,omitempty"`
	Version   string             `json:"version,omitempty"`
	Model     string             `json:"model"`
	Host      string             `json:"host"`
	Authority Authority          `json:"authority"`
	Settings  DelegationSettings `json:"settings"`
}

func (b DelegationBinding) Validate() error {
	if !hashPattern.MatchString(b.RequestSHA256) || !hashPattern.MatchString(b.ConfigurationSHA256) {
		return errors.New("invalid delegation digest")
	}
	if b.RequestKey != "" && (utf8.RuneCountInString(b.RequestKey) > 256 || !utf8.ValidString(b.RequestKey) || strings.IndexFunc(b.RequestKey, unicode.IsControl) >= 0) {
		return errors.New("invalid delegation request key")
	}
	if len(b.Requested) == 0 || len(b.Requested) > 65536 || !json.Valid(b.Requested) || b.Requested[0] != '{' {
		return errors.New("invalid delegation selector")
	}
	request := append([]byte(`{"schema_version":1,"request_key":"stored","selector":`), b.Requested...)
	request = append(request, '}')
	if _, err := delegation.DecodeRequest(request); err != nil {
		return errors.New("invalid delegation selector")
	}
	if b.Resolved.Authority != AuthorityNative && b.Resolved.Authority != AuthorityMultica {
		return errors.New("invalid delegation authority")
	}
	if !adapterPattern.MatchString(b.Resolved.Harness) || b.Resolved.Model == "" || b.Resolved.Host == "" {
		return errors.New("incomplete delegation target")
	}
	for _, v := range []string{b.Resolved.Model, b.Resolved.Family, b.Resolved.Version, b.Resolved.Host, b.Resolved.Settings.Speed, b.Resolved.Settings.Effort, b.Resolved.Settings.EffortWarning, b.Resolved.Settings.Access, b.Resolved.Settings.AutoCompactWindow} {
		if utf8.RuneCountInString(v) > 256 || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return errors.New("invalid delegation target value")
		}
	}
	if b.Capacity != nil {
		if err := b.Capacity.validate(); err != nil {
			return err
		}
	}
	if c := b.Continuation; c != nil {
		if c.Mode != "native" && c.Mode != "carry_forward" {
			return errors.New("invalid continuation mode")
		}
		if c.NativeSessionReused != (c.Mode == "native") {
			return errors.New("continuation session claim disagrees with mode")
		}
		if c.Mode == "native" && c.PriorResult != nil {
			return errors.New("native continuation cannot carry a result")
		}
		if c.Mode == "carry_forward" {
			if c.PriorResult == nil || c.PriorResult.Source == "" || len(c.PriorResult.Source) > 128 || !hashPattern.MatchString(c.PriorResult.SHA256) || c.PriorResult.Bytes < 1 || c.PriorResult.Bytes > 64<<10 {
				return errors.New("invalid carry-forward provenance")
			}
		}
	}
	if r := b.RemotePlan; r != nil {
		if r.ProgressReminder && r.HandoffContract != delegation.HandoffContractDefault {
			return errors.New("invalid remote progress reminder")
		}
		if r.HandoffContract != "" && (b.Resolved.Harness != "codex-cloud" || b.Continuation != nil ||
			(r.HandoffContract != delegation.HandoffContractDefault && r.HandoffContract != delegation.HandoffContractNone)) {
			return errors.New("invalid remote handoff contract")
		}
		if b.NativePlan != nil || r.Host != b.Resolved.Host || r.SSHDestination == "" || len(r.SSHDestination) > 128 || strings.ContainsAny(r.SSHDestination, "\x00\r\n") {
			return errors.New("invalid delegation remote plan")
		}
		if _, err := ids.ParseExecutionID(r.ExecutionID.String()); err != nil {
			return err
		}
		if _, err := ids.ParseHostID(r.OriginHostID.String()); err != nil {
			return err
		}
	}
	if b.NativePlan != nil {
		if len(b.NativePlan.Argv) == 0 || len(b.NativePlan.Argv) > 64 || (b.NativePlan.PromptDelivery != "argv" && b.NativePlan.PromptDelivery != "stdin" && b.NativePlan.PromptDelivery != "stream") {
			return errors.New("invalid delegation native plan")
		}
		if len(b.NativePlan.Env) > 32 {
			return errors.New("invalid delegation native environment")
		}
		for _, entry := range b.NativePlan.Env {
			key, _, ok := strings.Cut(entry, "=")
			if !ok || key == "" || len(entry) > 4096 || strings.ContainsAny(entry, "\x00\r\n") {
				return errors.New("invalid delegation native environment")
			}
		}
		if len(b.NativePlan.RecipeArgv) > 64 {
			return errors.New("invalid delegation native plan")
		}
		for _, arg := range append(append([]string(nil), b.NativePlan.Argv...), b.NativePlan.RecipeArgv...) {
			if len(arg) > 4096 || strings.ContainsAny(arg, "\x00\r\n") {
				return errors.New("invalid delegation native argument")
			}
		}
	}
	if len(b.Defaulted) > 8 {
		return errors.New("too many delegation defaults")
	}
	for _, field := range b.Defaulted {
		switch field {
		case "harness", "family", "version", "model", "host", "settings.speed", "settings.effort", "settings.access", "speed", "effort":
		default:
			return errors.New("invalid delegation default field")
		}
	}
	return nil
}
