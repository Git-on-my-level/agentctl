package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

var (
	forwarded     = errors.New("forwarded status has no authority revision; export status on the execution host")
	invalid       = errors.New("invalid or incomplete checkpoint input")
	stale         = errors.New("stale, superseded or inconsistent execution")
	stopped       = errors.New("cancelled execution")
	legacyCloudID = regexp.MustCompile(`^(?:task|session|cse)_[A-Za-z0-9_-]{1,200}$`)
	proof         = regexp.MustCompile(`^(sha256:[0-9a-f]{64}|git:([0-9a-f]{40}|[0-9a-f]{64}))$`)
	waiter        = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	sensitive     = regexp.MustCompile(`(?i)(://|-----BEGIN|\b(bearer\s+|(authorization|password|api[_ -]?key|secret|token|prompt|transcript|user|assistant|system)\s*[:=])|\b(sk-|gh[pousr]_|github_pat_|AKIA)[a-z0-9_-]{8})`)
)

// Explicit, redacted operator notes. Never inherit task text or commands from status.
type notes struct {
	ExecutionRef string    `json:"execution_ref"`
	Objective    string    `json:"objective"`
	Decisions    []string  `json:"decisions"`
	ProofRefs    []string  `json:"proof_refs"`
	OpenWork     []string  `json:"open_work"`
	Waiter       string    `json:"waiter"`
	Deadline     time.Time `json:"deadline_at"`
	Remaining    []string  `json:"remaining_actions"`
	Restrictions []string  `json:"restrictions"`
	DeliveryRef  string    `json:"delivery_ref"`
}

type snapshot struct {
	SubmissionOnly    bool            `json:"submission_only"`
	Authority         model.Authority `json:"authority"`
	Revision          uint64          `json:"revision"`
	State             model.State     `json:"state"`
	Liveness          model.Liveness  `json:"liveness"`
	Observed          time.Time       `json:"observed_at"`
	Updated           time.Time       `json:"updated_at"`
	ExecutionDeadline *time.Time      `json:"execution_deadline_at"`
	FreshFor          *int            `json:"fresh_for_seconds"`
	Issue             *ids.IssueID    `json:"issue_id,omitempty"`
	Run               *ids.RunID      `json:"run_id,omitempty"`
	// Bind the redacted snapshot to the exact source aliases and adapter.
	AttemptDigest string `json:"attempt_sha256"`
	BindingDigest string `json:"binding_sha256"`
	ReceiptDigest string `json:"receipt_sha256,omitempty"`
}

type body struct {
	Version   int      `json:"schema_version"`
	Notes     notes    `json:"handoff"`
	Execution snapshot `json:"execution"`
}

type packet struct {
	Body   body   `json:"checkpoint"`
	Digest string `json:"sha256"`
}

func digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
}

// JSON v1 otherwise accepts case-insensitive duplicates and silently replaces
// malformed UTF-8. Walk the bounded document before decoding typed fields.
func decode(data []byte, dst any, strict bool) error {
	if !utf8.Valid(data) || !json.Valid(data) {
		return invalid
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var walk func(int) bool
	walk = func(depth int) bool {
		t, err := d.Token()
		if err != nil || depth > 48 {
			return false
		}
		switch t {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, _ := d.Token()
				key := k.(string)
				if key != strings.ToLower(key) || strings.IndexFunc(key, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 || seen[key] || !walk(depth+1) {
					return false
				}
				seen[key] = true
			}
			_, err = d.Token()
		case json.Delim('['):
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			_, err = d.Token()
		}
		return err == nil
	}
	if !walk(0) {
		return invalid
	}
	d = json.NewDecoder(bytes.NewReader(data))
	if strict {
		d.DisallowUnknownFields()
	}
	if d.Decode(dst) != nil {
		return invalid
	}
	return nil
}

func bounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, invalid
	}
	return b, nil
}

func validText(s string) bool {
	return s != "" && len(s) <= 320 && strings.TrimSpace(s) == s &&
		strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 && !sensitive.MatchString(s)
}

func (n notes) valid() bool {
	uri, err := ids.ParseURI(n.ExecutionRef)
	if err != nil || uri.Scheme != "agentctl" || !validText(n.Objective) || !validText(n.Waiter) || !waiter.MatchString(n.Waiter) ||
		n.Deadline.IsZero() || len(n.Remaining) == 0 || len(n.Restrictions) == 0 {
		return false
	}
	receipt := n.DeliveryRef == "unknown"
	for i, list := range [][]string{n.ProofRefs, n.Decisions, n.OpenWork, n.Remaining, n.Restrictions} {
		if list == nil || len(list) > 16 {
			return false
		}
		seen := map[string]bool{}
		for _, s := range list {
			if seen[s] || !validText(s) {
				return false
			}
			seen[s] = true
			if i == 0 {
				if !proof.MatchString(s) {
					return false
				}
				if s == n.DeliveryRef && strings.HasPrefix(s, "sha256:") {
					receipt = true
				}
			}
		}
	}
	return receipt
}

// Use the existing execution validator. Only the narrow projection above can
// reach disk, even if the status renderer later adds private extensions.
func fromStatus(r io.Reader, n notes, now time.Time) (packet, error) {
	data, err := bounded(r, 1<<20)
	if err != nil || !n.valid() {
		return packet{}, invalid
	}
	var fields map[string]json.RawMessage
	if decode(data, &fields, false) != nil {
		return packet{}, invalid
	}
	// The envelope omits empty arrays; older releases print them.
	arrayOrAbsent := func(raw json.RawMessage) bool { return raw == nil || bytes.HasPrefix(raw, []byte("[")) }
	if fields["ok"] != nil || fields["result"] != nil {
		if string(fields["ok"]) != "true" || string(fields["schema_version"]) != "1" || fields["error"] != nil ||
			fields["id"] != nil || !arrayOrAbsent(fields["warnings"]) || !arrayOrAbsent(fields["next_actions"]) {
			return packet{}, invalid
		}
		data = fields["result"]
		fields = nil
		if json.Unmarshal(data, &fields) != nil {
			return packet{}, invalid
		}
	}
	for _, k := range []string{"parent_execution_id", "superseded_by", "promotion", "terminal_at"} {
		if fields[k] == nil {
			return packet{}, invalid
		}
	}
	var obs, caps map[string]json.RawMessage
	if json.Unmarshal(fields["observation"], &obs) != nil || obs["fresh_for_seconds"] == nil ||
		json.Unmarshal(fields["capabilities"], &caps) != nil || caps["backend_version"] == nil {
		return packet{}, invalid
	}
	var e model.Execution
	for _, key := range []string{"outcome", "error", "prompt", "transcript", "messages", "credentials", "content"} {
		if fields[key] != nil {
			return packet{}, invalid
		}
	}
	if json.Unmarshal(data, &e) != nil ||
		e.Validate() != nil || e.SourceBindings == nil || e.Supersedes == nil || e.Capabilities.Items == nil ||
		n.ExecutionRef != "agentctl://"+e.OriginHostID.String()+"/"+e.ID.String() {
		return packet{}, invalid
	}
	// The forwarding row has a local revision and statusRemote stamps each
	// read with local time. Neither identifies the remote observation.
	if e.RemoteForwarded() {
		return packet{}, forwarded
	}
	if e.State == model.StateCancelled {
		return packet{}, stopped
	}
	o := e.Observation
	// Dispatch captures its initial observation and capabilities together,
	// just before CreateExecution assigns the journal creation timestamp.
	prepared := e.Authority == model.AuthorityMultica && e.Adapter == "multica" &&
		e.Acquisition == model.AcquisitionLaunched && e.State == model.StateStarting &&
		e.Liveness == model.LivenessUnknown && e.SourceState != nil && *e.SourceState == "dispatch_prepared" &&
		o.Source == model.ObservationUnknown && o.ObservedAt.Equal(e.Capabilities.NegotiatedAt)
	if e.SupersededBy != nil || len(e.RecoveryChain) > 1 || e.OpenCodeRecovery != nil ||
		o.Integrity == model.IntegrityConflicted || (!prepared && o.ObservedAt.Before(e.CreatedAt)) || o.ObservedAt.After(now) ||
		e.UpdatedAt.After(now) || (e.TerminalAt != nil && (e.TerminalAt.Before(e.CreatedAt) || e.TerminalAt.After(e.UpdatedAt))) {
		return packet{}, stale
	}
	if e.StartedAt != nil && (e.StartedAt.Before(e.CreatedAt) || e.StartedAt.After(e.UpdatedAt)) {
		return packet{}, invalid
	}
	if e.State.Terminal() && (e.Liveness == model.LivenessAlive || e.Liveness == model.LivenessBlocked) {
		return packet{}, invalid
	}
	if !e.State.Terminal() && (len(n.OpenWork) == 0 || e.Liveness == model.LivenessExited) {
		return packet{}, invalid
	}
	s := snapshot{Authority: e.Authority, Revision: e.Revision, State: e.State, Liveness: e.Liveness, Observed: o.ObservedAt,
		Updated: e.UpdatedAt, ExecutionDeadline: e.DeadlineAt, FreshFor: o.FreshForSeconds}
	if e.State == model.StateCompleted && launchrecipe.CloudLaunch(e.Adapter) && e.CloudReceipt == nil {
		return packet{}, invalid
	}
	if c := e.CloudReceipt; c != nil {
		thread := adapter.IsCodexCloudThreadID(c.SessionID)
		cursorAgent := e.Adapter == "cursor-cloud" && cursorcloud.ValidAgentID(c.SessionID)
		if e.Authority != model.AuthorityNative || !launchrecipe.CloudLaunch(e.Adapter) || (e.Adapter == "cursor-cloud" && !cursorAgent) ||
			(!thread && !cursorAgent && !legacyCloudID.MatchString(c.SessionID)) || (c.Collection != "" && c.Collection != model.CloudCollectionAsyncSession) {
			return packet{}, invalid
		}
		// Modern Codex thread receipts and Cursor agent runs establish a
		// completed remote turn. Older task receipts and Claude sessions
		// establish submission alone.
		s.SubmissionOnly = !cursorAgent && (e.Adapter != "codex-cloud" || !thread || c.Collection == model.CloudCollectionAsyncSession)
		s.ReceiptDigest = digest(c)
		if s.SubmissionOnly && len(n.OpenWork) == 0 {
			return packet{}, invalid
		}
	}
	var issueFingerprint string
	for _, b := range e.SourceBindings {
		if b.OpaqueID != nil {
			return packet{}, invalid
		}
		switch b.Kind {
		case "multica_issue":
			// Attached sessions can repeat the configured issue as a source alias.
			if b.AliasID.Type() == ids.TypeSource && s.Issue != nil && issueFingerprint == b.Fingerprint {
				continue
			}
			issueFingerprint = b.Fingerprint
			id, err := ids.ParseIssueID(b.AliasID.String())
			if err != nil || s.Issue != nil || e.Authority != model.AuthorityMultica {
				return packet{}, invalid
			}
			s.Issue = &id
		case "multica_run":
			id, err := ids.ParseRunID(b.AliasID.String())
			if err != nil || s.Run != nil || e.Authority != model.AuthorityMultica {
				return packet{}, invalid
			}
			s.Run = &id
		}
	}
	if e.Authority == model.AuthorityMultica && s.Issue == nil && (s.Run != nil || e.State != model.StateStarting && e.State != model.StateCreated) {
		return packet{}, invalid
	}
	if prepared && (s.Issue != nil || n.DeliveryRef != "unknown") {
		return packet{}, invalid
	}
	// Never infer delivery from an exit status, acknowledgement or a remote timeout.
	if n.DeliveryRef != "unknown" && (o.Integrity != model.IntegrityVerified ||
		e.LastOperationFailure != nil && e.LastOperationFailure.RemoteCreationUncertain && s.Issue == nil) {
		return packet{}, invalid
	}
	s.AttemptDigest = digest([]any{e.Adapter, e.Acquisition, e.CreatedAt, e.ParentExecutionID, e.Supersedes})
	s.BindingDigest = digest([]any{e.SourceBindings, e.SourceState, e.TerminalAt, o, e.LastOperationFailure})
	b := body{1, n, s}
	if !b.fresh(now) {
		return packet{}, stale
	}
	return packet{b, digest(b)}, nil
}

func (b body) fresh(now time.Time) bool {
	s := b.Execution
	if !now.Before(b.Notes.Deadline) || now.Before(s.Observed) || now.Before(s.Updated) {
		return false
	}
	if s.State.Terminal() {
		return true
	}
	if s.ExecutionDeadline != nil && !now.Before(*s.ExecutionDeadline) {
		return false
	}
	age := now.Sub(s.Observed)
	return age < 24*time.Hour && (s.FreshFor == nil || int64(age/time.Second) < int64(*s.FreshFor))
}

func (b body) disposition() string {
	switch b.Execution.State {
	case model.StateFailed, model.StateOrphaned, model.StateAttention:
		return "reconcile_with_authority"
	}
	if b.Execution.SubmissionOnly {
		return "verify_remote_work_do_not_repeat"
	}
	if b.Notes.DeliveryRef == "unknown" {
		return "verify_delivery_do_not_repeat"
	}
	if b.Execution.State == model.StateCompleted {
		return "verify_acceptance"
	}
	return "observe_existing_execution"
}
