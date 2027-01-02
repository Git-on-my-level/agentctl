package adapter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
)

const (
	defaultOutputLimit         = 2 << 20
	maxStructuredRecordBytes   = 8 << 20
	opencodeReasoningOverLimit = 2 * maxStructuredRecordBytes
	nativeObservationFreshness = 30 * time.Second
)

const (
	diagnosticStreamLimitExceeded  = "structured_stream_limit_exceeded"
	diagnosticRecordTooLarge       = "structured_record_too_large"
	diagnosticResultFileUnreadable = "result_file_unreadable"
)

var (
	openCodeLogLine         = regexp.MustCompile(`^(DEBUG|INFO|WARN|WARNING|ERROR|FATAL|TRACE)\s+`)
	openCodeLogPayload      = regexp.MustCompile(`(?i)\b(?:prompt|answer|text|content|messages|body|payload|env(?:ironment)?|headers|authorization|bearer|api[_-]?key|password|secret|token)\s*["']?\s*[:=]`)
	secretAssignmentPattern = regexp.MustCompile(`(?i)\b(api[_-]?key|authorization|bearer|password|secret|token)(\s*[:=]?\s+|\s*=\s*)\S+`)
	urlCredentialPattern    = regexp.MustCompile(`(?i)(https?://)[^/@\s]+@`)
)

type parsedObservation struct {
	SessionID      string
	BackendVersion string
	Cursor         string
	// CursorAuthority marks a cursor supplied by the native authority rather
	// than the adapter's local observation counter.
	CursorAuthority  bool
	SourcePosition   string
	Kind             string
	SourceState      string
	State            State
	Liveness         Liveness
	Terminal         bool
	Success          bool
	Summary          string
	Content          string
	ContentType      string
	ContentSource    string
	ContentTruncated bool
	Error            string
	TokenUsage       *TokenUsage
	OccurredAt       *time.Time
	Data             map[string]any
	Page             *parsedPage

	// Private OpenCode part data, cleared before retaining the observation.
	openCodeMessageID string
	openCodePartID    string
	openCodeReasoning string
}

type parsedPage struct {
	Observations []parsedObservation
}

func safeFailureDiagnostic(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	value = secretAssignmentPattern.ReplaceAllString(value, "$1 [REDACTED]")
	value = urlCredentialPattern.ReplaceAllString(value, "$1[REDACTED]@")
	return boundedString(value, 1024)
}

type outputParser interface {
	Parse(line []byte, stderr bool) parsedObservation
	Name() string
}

type processRecord struct {
	reviewLastOutput       time.Time
	reviewTimeoutHint      bool
	reviewDebugBytes       int
	reviewLogError         *diagnostic.Stderr
	reviewLogFatal         bool
	reviewLogTransient     bool
	mu                     sync.Mutex
	cmd                    *exec.Cmd
	parser                 outputParser
	ref                    SourceRef
	binding                SourceBinding
	startedAt              time.Time
	updatedAt              time.Time
	done                   chan struct{}
	reaped                 chan struct{}
	exitCode               *int
	observations           []parsedObservation
	events                 []Event
	result                 *Result
	cloudSubmission        *Result
	finalContent           string
	acp                    *acpSession
	sawDevinPrint          bool
	devinPrintAnswer       string
	codexCommandDeclined   bool
	contentType            string
	contentSource          string
	contentTruncated       bool
	lastError              string
	stderrDiagnostic       *diagnostic.Stderr
	zcodeFailure           *zcodeFailureDiagnostic
	parseWarnings          []string
	metadataSeen           map[string]time.Time
	metadataState          State
	metadataCoalesceWindow time.Duration
	now                    func() time.Time
	stdoutBytes            int
	stderrBytes            int
	maxOutput              int
	cancelled              bool
	codexHome              string
	codexRolloutRequired   bool
	codexRolloutCheckpoint codexRolloutCheckpoint
	pipes                  sync.WaitGroup
	resultPath             string
	outputDir              string
	executionID            string
	outputPrefix           []byte
	outputTruncated        bool
	wholeStdout            bool
	stderrAuthRequired     bool
	// terminal marks a PTY launch whose driver owns the outcome.
	terminal bool

	sawOpenCode               bool
	opencodeText              strings.Builder
	opencodeTruncated         bool
	opencodeUnboundText       bool
	opencodeFinishReason      string
	opencodeStopReportedText  bool
	opencodeStep              openCodeStepID
	opencodeLastKnownStep     openCodeStepID
	opencodeStartPartID       string
	opencodeUnboundLateParts  bool
	opencodeEarlierSteps      map[openCodeStepID]struct{}
	opencodeReasoning         openCodeReasoning
	opencodeReasoningStep     openCodeStepID
	opencodeReasoningOverflow int
	streamTokenUsage          *TokenUsage
	opencodeHTTPStatus        int64
	opencodeRetryAfterMS      int64
	opencodeProviderErrorType string
	opencodeProviderError     bool

	// launch is retained without prompt bytes to rebuild a resume invocation.
	launch LaunchRequest
	// launchIdentity is captured once at Start and is never replaced when a
	// session id arrives in stdout.
	launchIdentity ProcessLaunch
	sessionKnown   bool
	live           *liveSession
	inputAcks      int
	// lastTurn is the most recent native terminal record that was demoted
	// because a live-input message is still pending. finish uses it when the
	// process exits without a later terminal, so a late steer cannot orphan a
	// completed answer that is already in the stdout pipe. It is dropped once
	// the native CLI takes the pending message: a new turn has begun, and an
	// earlier answer no longer stands in for the session's result.
	lastTurn *Result
}

// OpenCode logs can include request bodies and credentials after the diagnostic.
func OpenCodeDiagnosticPrefix(message string) string {
	if payload := openCodeLogPayload.FindStringIndex(message); payload != nil {
		return message[:payload[0]]
	}
	return message
}

func (p *processRecord) ingest(line []byte, stderr bool) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	p.mu.Lock()
	if p.launch.ReviewExit != nil {
		p.reviewLastOutput = time.Now()
		// Only inspect diagnostic frames. Answer text can discuss timeouts.
		if stderr || bytes.Contains(line, []byte(`"error"`)) {
			prefix := strings.ToLower(string(line[:min(len(line), 4096)]))
			p.reviewTimeoutHint = p.reviewTimeoutHint || strings.Contains(prefix, "timeout") || strings.Contains(prefix, "timed out")
		}
	}
	if p.maxOutput <= 0 {
		p.maxOutput = defaultOutputLimit
	}
	if stderr {
		p.stderrBytes += len(line)
	} else {
		p.stdoutBytes += len(line)
		if p.outputDir != "" && p.parser.Name() == "generic-process-json" {
			remaining := (64 << 10) - len(p.outputPrefix)
			part := append(append([]byte(nil), line...), '\n')
			if len(part) > remaining {
				part = part[:remaining]
				p.outputTruncated = true
			}
			p.outputPrefix = append(p.outputPrefix, part...)
		}
	}
	// Keep verbose logs outside the answer budget and normal stderr parser.
	if stderr && p.launch.ReviewEvent != nil {
		message := string(line[:min(len(line), 4096)])
		p.launch.ReviewEvent("stderr", message)
		if level := openCodeLogLine.FindStringSubmatch(message); level != nil {
			p.reviewDebugBytes += len(line)
			if level[1] == "ERROR" || level[1] == "FATAL" {
				prefix := OpenCodeDiagnosticPrefix(message)
				fatal := level[1] == "FATAL"
				if d := diagnostic.FromStderrLine([]byte(prefix), "opencode"); d.Code != "unclassified" && (p.reviewLogError == nil || p.reviewLogTransient || fatal && !p.reviewLogFatal) {
					p.reviewLogError = d
					p.reviewLogFatal = fatal
					// A provider may recover from a reset. A fatal log or a
					// persistent cause like permission denial survives progress.
					lowerPrefix := strings.ToLower(prefix)
					p.reviewLogTransient = !fatal && d.Code == "network" &&
						(strings.Contains(lowerPrefix, "connection reset") || strings.Contains(lowerPrefix, "econnreset"))
				}
			}
			p.mu.Unlock()
			return
		}
	}
	overLimit := p.stdoutBytes+p.stderrBytes-p.reviewDebugBytes > p.maxOutput
	if overLimit {
		p.addParseWarningLocked(diagnosticStreamLimitExceeded)
	}
	openCodeRetryPending := p.opencodeHTTPStatus == 429
	live := p.live
	p.mu.Unlock()
	var obs parsedObservation
	if stderr {
		// Stderr is diagnostic input, never a structured answer/code authority.
		// Only fixed attention classifications may cross the event boundary.
		obs = classifyUnstructured(line, firstNonEmpty(p.ref.Adapter, "process"))
		if obs.Kind == "" {
			obs = parsedObservation{Kind: "health", State: StateRunning, Liveness: LivenessAlive, SourceState: "stderr", Data: map[string]any{"stream": "stderr", "structured": false}}
		}
	} else {
		obs = p.parser.Parse(line, false)
		if p.launch.ReviewEvent != nil {
			switch obs.SourceState {
			case "opencode.step_start", "opencode.step_finish", "opencode.retry", "opencode.error", "malformed_output":
				p.launch.ReviewEvent(obs.SourceState, obs.Error)
			}
		}
		if p.parser != nil && p.parser.Name() == "codex-json" {
			if obs.TokenUsage != nil {
				p.mu.Lock()
				p.addStreamUsage(obs.TokenUsage)
				p.mu.Unlock()
			}
			if obs.SourceState == "thread.started" {
				p.observeCodexThreadID(obs.SessionID)
			}
			if p.codexRolloutRequired && obs.Terminal && obs.SourceState == "turn.completed" {
				obs = p.verifyCodexRollout(obs)
			}
		}
	}
	if live != nil && !stderr && (p.parser.Name() != antigravityFormat || obs.SourceState == "antigravity.user_input") && live.acknowledge(line) {
		// The native CLI took a user message into the session: sequence 1 is
		// the launch prompt, later ones are steering messages. Only this
		// metadata is reported; message text never enters the journal.
		obs = parsedObservation{Kind: "progress", SourceState: "input_acknowledged", State: StateRunning, Liveness: LivenessAlive, SessionID: obs.SessionID, Data: map[string]any{"phase": "input_acknowledged", "input_sequence": p.nextAcknowledgement()}}
	}
	if stderr {
		p.mu.Lock()
		// A launcher warning can precede Grok's actual failure or a Codex
		// disconnect. Keep the original correlation unless we recognize one.
		if h := p.ref.Adapter; (h == "grok" || h == "codex" || h == "codex-cloud") && p.stderrDiagnostic != nil && p.stderrDiagnostic.Code == "unclassified" {
			if d := diagnostic.FromStderrLine(line, h); d != nil && (d.Code == "stream_disconnected" || d.Code == "cloud_turn_active" || d.Code == "policy_refused" || h == "grok" && d.Code != "unclassified") {
				p.stderrDiagnostic = d
			}
		}
		if p.stderrDiagnostic == nil {
			harness := firstNonEmpty(p.ref.Adapter, strings.TrimSuffix(p.parser.Name(), "-json"))
			p.stderrDiagnostic = diagnostic.FromStderrLine(line, harness)
			if harness == "zcode" {
				if parsed := zcodeStderrFailure(string(line)); parsed != nil && parsed.Category == "capacity" {
					p.stderrDiagnostic.Code = "provider_capacity"
				}
			}
		}
		if !p.stderrAuthRequired {
			prefix := line
			if len(prefix) > 4096 {
				prefix = prefix[:4096]
			}
			if diagnostic.AuthenticationRequired(string(prefix)) {
				p.stderrAuthRequired = true
				if p.stderrDiagnostic != nil && (p.stderrDiagnostic.Code == "stream_disconnected" || p.stderrDiagnostic.Code == "cloud_turn_active") {
					harness := firstNonEmpty(p.ref.Adapter, strings.TrimSuffix(p.parser.Name(), "-json"))
					if authDiag := diagnostic.FromStderrLine(line, harness); authDiag != nil {
						p.stderrDiagnostic = authDiag
					}
				}
			}
		}
		if p.parser != nil && p.parser.Name() == "zcode-json" {
			diagnostic := zcodeStderrFailure(string(line))
			if diagnostic == nil {
				// Keep the first safe stderr cause for shared classification. The
				// final outcome is still allowlisted before it is persisted.
				message := boundedUTF8(safeFailureDiagnostic(string(line)), 200)
				if message != "" {
					diagnostic = &zcodeFailureDiagnostic{Message: message}
				}
			}
			if diagnostic != nil {
				p.zcodeFailure = mergeZCodeFailure(p.zcodeFailure, diagnostic)
			}
		}
		p.mu.Unlock()
	}
	if obs.Page != nil {
		for _, child := range obs.Page.Observations {
			p.ingestObservation(child)
		}
		return
	}
	if overLimit && obs.openCodeReasoning != "" {
		p.mu.Lock()
		eligible := p.collectableOpenCodeReasoning(obs)
		if eligible {
			// Allow a full live and reconciled frame beyond the ordinary stream
			// budget. Discard the fallback if remaining evidence cannot be read.
			if len(line) > opencodeReasoningOverLimit-p.opencodeReasoningOverflow {
				p.opencodeReasoningOverflow = opencodeReasoningOverLimit
				p.opencodeReasoning.ambiguous = true
				eligible = false
			} else {
				p.opencodeReasoningOverflow += len(line)
			}
		}
		p.mu.Unlock()
		if !eligible {
			obs.openCodeReasoning = ""
		}
	}
	if overLimit && !retainObservationAfterLimit(obs, openCodeRetryPending) {
		if strings.HasPrefix(obs.SourceState, "opencode.") {
			// Dropped for the output limit, but OpenCode did emit it: an early
			// exit after this point is not "exited before any event".
			p.mu.Lock()
			p.sawOpenCode = true
			p.mu.Unlock()
		}
		return
	}
	p.ingestObservation(obs)
}

func mergeZCodeFailure(current, next *zcodeFailureDiagnostic) *zcodeFailureDiagnostic {
	if current != nil && diagnostic.AuthenticationRequired(current.Message) {
		return current
	}
	if diagnostic.AuthenticationRequired(next.Message) {
		return next
	}
	if current != nil && current.Category != "capacity" && next.Category != "capacity" && diagnostic.NetworkFailure(next.Message) {
		return next
	}
	if current == nil || next.Category == "capacity" && current.Category != "capacity" {
		return next
	}
	if next.Category != "capacity" {
		if current.Category != "capacity" && current.NativeCode == "" && next.NativeCode != "" {
			merged := *current
			merged.NativeCode = next.NativeCode
			return &merged
		}
		return current
	}
	merged := *next
	if merged.NativeCode == "" {
		merged.NativeCode = current.NativeCode
	}
	if !strings.Contains(merged.Message, "; resets ") && strings.Contains(current.Message, "; resets ") {
		merged.Message = current.Message
	}
	return &merged
}

func (p *processRecord) nextAcknowledgement() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inputAcks++
	return p.inputAcks
}

// openCodeStatefulControl reports OpenCode controls whose position in the
// stream is itself evidence: a retry starts a provider wait, step_start resets
// the answer and completion state, and step_finish carries the terminal reason
// and token totals. They are low-frequency, so they must neither be coalesced
// as repeatable metadata nor dropped once the stdout budget is exhausted.
// Repeatable reasoning and tool-progress metadata keep both bounds.
func openCodeStatefulControl(sourceState string) bool {
	switch sourceState {
	case "opencode.retry", "opencode.step_start", "opencode.step_finish":
		return true
	default:
		return false
	}
}

// retainObservationAfterLimit keeps only evidence that the bounded stream
// budget cannot reconstruct. Content, errors, attention, terminal results and
// OpenCode step controls and completed answer candidates survive. A text frame
// after a structured 429 is retained to clear stale retry evidence.
func retainObservationAfterLimit(obs parsedObservation, openCodeRetryPending bool) bool {
	if obs.Terminal || obs.Content != "" || obs.openCodeReasoning != "" || obs.Error != "" || obs.State == StateAttention || obs.State == StateWaiting || obs.Kind == "attention" || obs.SourceState == "input_acknowledged" {
		return true
	}
	if openCodeStatefulControl(obs.SourceState) {
		return true
	}
	return obs.SourceState == "opencode.text" && openCodeRetryPending
}

func (p *processRecord) addParseWarningLocked(code string) {
	for _, existing := range p.parseWarnings {
		if existing == code {
			return
		}
	}
	p.parseWarnings = append(p.parseWarnings, code)
}

func (p *processRecord) addParseWarning(code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addParseWarningLocked(code)
}

func applyParseWarning(result *Result, warnings []string) {
	if result == nil || len(warnings) == 0 {
		return
	}
	if result.Data == nil {
		result.Data = map[string]any{}
	}
	if _, exists := result.Data["diagnostic_code"]; !exists {
		result.Data["diagnostic_code"] = warnings[0]
	} else {
		result.Data["parse_diagnostic_code"] = warnings[0]
	}
}

func (p *processRecord) ingestObservation(obs parsedObservation) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ingestObservationLocked(obs)
}

func nativePolicyFamily(name string) bool {
	switch name {
	case "antigravity", "codex", "codex-cloud", "claude-cloud", "antigravity-cloud", "cursor-cloud", "cursor", "claude-code", "grok", "omp", "openclaw", "opencode", "zcode", "devin", "devin-cloud", "hermes", "generic-process":
		return true
	default:
		return false
	}
}

// addStreamUsage accumulates per-turn or per-step counters under p.mu.
func (p *processRecord) addStreamUsage(next *TokenUsage) {
	if next == nil {
		return
	}
	if p.streamTokenUsage == nil {
		p.streamTokenUsage = &TokenUsage{}
	}
	p.streamTokenUsage.Add(*next)
}

// ingestObservationLocked is ingestObservation for a caller holding p.mu.
func (p *processRecord) ingestObservationLocked(obs parsedObservation) {
	if p.parser != nil && p.parser.Name() == "claude-stream-json" && obs.SourceState == "result" && obs.TokenUsage != nil {
		// Each result is a complete run total.
		p.streamTokenUsage = obs.TokenUsage
	}
	if p.parser != nil && p.parser.Name() == "codex-json" && obs.Data["diagnostic_code"] == "native_command_declined" {
		p.codexCommandDeclined = true
	}
	if nativePolicyFamily(p.ref.Adapter) && obs.State == StateAttention {
		kind, _ := obs.Data["attention_kind"].(string)
		if kind == "approval" || kind == "permission" {
			if obs.Data == nil {
				obs.Data = map[string]any{}
			}
			if _, exists := obs.Data["diagnostic_code"]; !exists {
				obs.Data["diagnostic_code"] = "native_approval_required"
			}
			obs.Data["repair_action"] = "Native permission policy needs intervention: cancel this execution, review the harness policy, then retry with a new request key; agentctl cannot approve a parked native prompt."
		}
	}

	openCode, isOpenCode := p.parser.(opencodeJSONParser)
	if isOpenCode && openCode.reasoningFallback && p.sessionKnown && obs.SessionID != "" && obs.SessionID != p.ref.OpaqueID {
		// The renderer follows one native session. An anonymous message ID
		// cannot authorize rebinding that session from another frame.
		return
	}
	step := openCodeStepID{session: obs.SessionID, message: obs.openCodeMessageID}
	_, earlierStep := p.opencodeEarlierSteps[step]
	if obs.SourceState == "opencode.step_start" && step.known() && step == p.opencodeStep && obs.openCodePartID != "" && obs.openCodePartID == p.opencodeStartPartID {
		return
	}
	if earlierStep && (obs.SourceState == "opencode.step_start" || obs.SourceState == "opencode.text") {
		// Reconciliation can print a missed part from a superseded step.
		return
	}
	if obs.SourceState == "opencode.text" && !p.opencodeStep.known() && step.known() && step == p.opencodeLastKnownStep &&
		p.opencodeReasoningStep.known() && step != p.opencodeReasoningStep {
		// An anonymous start and a candidate for a different message leave
		// the previous message's text unconfirmed. Wait for the typed stop.
		return
	}
	if p.opencodeStep.known() && step != p.opencodeStep {
		switch obs.SourceState {
		case "opencode.text":
			// An unbound frame cannot contribute bytes or replace the session
			// binding. A known foreign session cannot invalidate this answer.
			if step.session == "" || step.session == p.opencodeStep.session {
				p.opencodeUnboundText = p.opencodeUnboundText || obs.Content != ""
			}
			return
		case "opencode.step_finish":
			legacyTextStop := step.message == "" && step.session == p.opencodeStep.session && p.opencodeText.Len() != 0
			if !earlierStep && !legacyTextStop {
				p.opencodeFinishReason = ""
				return
			}
		}
	}
	if obs.SourceState == "opencode.reasoning" {
		if p.collectableOpenCodeReasoning(obs) {
			if step != p.opencodeReasoningStep {
				p.opencodeReasoning = openCodeReasoning{}
				p.opencodeReasoningStep = step
			}
			p.opencodeReasoning.observe(obs.openCodePartID, obs.openCodeReasoning)
		}
		// Reasoning cannot rebind a session or enter stored observations.
		obs.SessionID = ""
		obs.openCodeReasoning = ""
	}
	if obs.SessionID != "" && !earlierStep {
		// The session id replaces the launch binding's opaque id. The PID
		// recorded on launchIdentity stays the process the launcher started,
		// even when this value is numeric.
		p.ref.OpaqueID = obs.SessionID
		p.binding = p.ref.Binding()
		p.sessionKnown = true
	}
	if obs.BackendVersion != "" {
		p.ref.Endpoint = obs.BackendVersion
	}
	openCodeRetryAdvanced := obs.SourceState == "opencode.text" && p.opencodeHTTPStatus == 429
	if strings.HasPrefix(obs.SourceState, "opencode.") {
		p.sawOpenCode = true
		// Buffered stdout can arrive after a terminal stderr error. Only
		// transient network diagnostics can be cleared by progress.
		if p.reviewLogTransient &&
			(obs.SourceState == "opencode.retry" || obs.SourceState == "opencode.step_start" || obs.SourceState == "opencode.text") {
			p.reviewLogError = nil
			p.reviewLogTransient = false
		}
		switch obs.SourceState {
		case "opencode.retry", "opencode.error":
			p.opencodeHTTPStatus, _ = obs.Data["http_status"].(int64)
			p.opencodeRetryAfterMS, _ = obs.Data["retry_after_ms"].(int64)
			p.opencodeProviderErrorType, _ = obs.Data["provider_error_type"].(string)
			p.opencodeProviderError = obs.SourceState == "opencode.error"
		case "opencode.reasoning":
			// A reconciled reasoning frame can arrive after the provider error.
		default:
			if !earlierStep && !(obs.SourceState == "opencode.step_finish" && p.opencodeProviderError) {
				p.opencodeHTTPStatus = 0
				p.opencodeRetryAfterMS = 0
				p.opencodeProviderErrorType = ""
				p.opencodeProviderError = false
			}
		}
		switch obs.SourceState {
		case "opencode.step_start":
			p.beginOpenCodeStep(step)
			p.opencodeStartPartID = obs.openCodePartID
		case "opencode.retry":
			// The renderer may reuse an ID and omit the next step_start.
			if openCode.reasoningFallback {
				p.beginOpenCodeStep(p.opencodeStep)
			}
		case "opencode.text":
			if step.known() && !p.opencodeStep.known() {
				p.beginOpenCodeStep(step)
			}
			// Accept a first completed text part reconciled after its stop. With
			// earlier text, the renderer may be sending an ambiguous suffix under
			// a different part ID. Keep the existing incomplete-result behavior.
			if !step.known() || step != p.opencodeStep || p.opencodeText.Len() != 0 || p.opencodeUnboundLateParts {
				p.opencodeFinishReason = ""
			}
			if obs.Content != "" {
				p.opencodeReasoning = openCodeReasoning{}
			}
			if obs.Content != "" && !p.opencodeTruncated {
				part := obs.Content
				if p.opencodeText.Len() != 0 {
					part = "\n" + part
				}
				prefix := opencodeAnswerPrefix(part, opencodeAnswerLimit-p.opencodeText.Len())
				p.opencodeText.WriteString(prefix)
				p.opencodeTruncated = obs.ContentTruncated || len(prefix) < len(part)
			}
			// The bounded accumulator owns answer text. Retaining it again in
			// observations/finalContent would bypass the cumulative limit and
			// prevent metadata coalescing after the stream budget is exhausted.
			obs.Content = ""
		case "opencode.step_finish":
			p.addStreamUsage(obs.TokenUsage)
			if earlierStep {
				// Keep its usage without replacing the active step's finish.
				return
			}
			if p.opencodeProviderError && p.opencodeHTTPStatus == 429 {
				// Keep the pending failure separate from the native stop's data.
				obs.Data["provider_capacity_pending"] = true
			}
			if step.known() && !p.opencodeStep.known() {
				if p.opencodeText.Len() != 0 {
					p.opencodeUnboundText = true
					p.opencodeText.Reset()
					p.opencodeTruncated = false
				}
				// Preserve this identity for a part reconciled after the stop.
				p.bindOpenCodeStep(step)
			}
			p.opencodeFinishReason, _ = obs.Data["reason"].(string)
			// A combined completion count can be reported as output even when
			// every token was reasoning. Only split usage is text evidence.
			p.opencodeStopReportedText = obs.TokenUsage != nil && obs.TokenUsage.Output > 0 && obs.TokenUsage.Reasoning > 0
			if !step.known() && p.opencodeReasoning.finalAnswer() != "" && p.opencodeText.Len() == 0 {
				// An anonymous stop cannot validate a provisional answer.
				p.opencodeFinishReason = ""
			}
			if p.opencodeFinishReason != "stop" {
				p.opencodeText.Reset()
				p.opencodeTruncated = false
			}
			if p.opencodeFinishReason != "stop" || p.opencodeStopReportedText || !step.known() || p.opencodeReasoningStep != step {
				p.opencodeReasoning = openCodeReasoning{}
			}
		}
		obs.openCodeMessageID = ""
		obs.openCodePartID = ""
	}
	if obs.Content != "" {
		p.finalContent = obs.Content
		p.contentType = firstNonEmpty(obs.ContentType, "text/plain")
		p.contentSource = firstNonEmpty(obs.ContentSource, "terminal_result")
		p.contentTruncated = obs.ContentTruncated
	}
	if obs.Error != "" {
		p.lastError = obs.Error
	}
	if obs.Terminal && p.live != nil && !p.live.finishTurn() {
		// A message is still queued in the live input stream, so this record
		// ends one turn rather than the session. Keep the answer: the child
		// may already be exiting, in which case no later turn will arrive.
		p.lastTurn = p.resultFromObservation(obs)
		obs.Terminal = false
		obs.Kind = "progress"
		obs.SourceState = "turn_completed"
		obs.State = StateRunning
		obs.Data = map[string]any{"phase": "turn_completed"}
	}
	if obs.SourceState == "devin.print" && !obs.Terminal {
		p.sawDevinPrint = true
		if obs.Content != "" {
			p.devinPrintAnswer = obs.Content
		}
	}
	if obs.State != "" && p.metadataState != "" && obs.State != p.metadataState {
		// The same metadata signature after a real state transition is new
		// evidence, so start a fresh coalescing window.
		p.metadataSeen = nil
	}
	if obs.State != "" {
		p.metadataState = obs.State
	}
	if key, eligible := metadataObservationKey(obs); eligible && !openCodeRetryAdvanced {
		now := p.currentTime()
		if p.metadataSeen == nil {
			p.metadataSeen = map[string]time.Time{}
		}
		if last, seen := p.metadataSeen[key]; seen {
			// Native token and thinking streams can emit many thousands of observations
			// with the same bounded metadata. Coalesce burst duplicates within the
			// progress window so the journal never becomes a transcript-shaped counter,
			// while still letting periodic progress events (e.g. repeated Codex
			// item.updated frames) advance progress_at during long tool runs.
			if obs.Kind != "progress" || now.Sub(last) < p.coalesceWindow() {
				p.updatedAt = now
				return
			}
		}
		p.metadataSeen[key] = now
	}
	if obs.Kind != "" || obs.State != "" || obs.SourceState != "" || obs.Error != "" {
		p.observations = append(p.observations, obs)
	}
	if obs.Kind != "" {
		seq := int64(len(p.events) + 1)
		payload := map[string]any{}
		for k, v := range obs.Data {
			payload[k] = v
		}
		cursor := obs.Cursor
		if cursor == "" && !obs.CursorAuthority {
			cursor = strconv.FormatInt(seq, 10)
		}
		e := Event{
			Sequence:       seq,
			Cursor:         firstNonEmpty(obs.Cursor, cursor),
			SourcePosition: obs.SourcePosition,
			Kind:           obs.Kind,
			State:          obs.State,
			SourceState:    obs.SourceState,
			OccurredAt:     obs.OccurredAt,
			ObservedAt:     time.Now().UTC(),
			Ordering:       "source",
			Payload:        payload,
		}
		e.DedupeKey = Fingerprint(p.ref.Kind, p.ref.OpaqueID, obs.SourceState, string(marshalStable(payload)))
		p.events = append(p.events, e)
	}
	if obs.SourceState == "input_acknowledged" {
		// A new turn began; an earlier turn's answer no longer stands in for
		// the session's result.
		p.lastTurn = nil
	}
	if obs.Terminal {
		p.result = p.resultFromObservation(obs)
	}
	p.updatedAt = time.Now().UTC()
}

// collectableOpenCodeReasoning is called with p.mu held. After a marked answer,
// even an unmarked part can disprove completeness for this same step.
func (p *processRecord) collectableOpenCodeReasoning(obs parsedObservation) bool {
	step := openCodeStepID{session: obs.SessionID, message: obs.openCodeMessageID}
	bound := step == p.opencodeStep
	if !p.opencodeStep.known() {
		_, earlier := p.opencodeEarlierSteps[step]
		bound = !earlier && p.opencodeFinishReason == "" && (!p.sessionKnown || step.session == p.ref.OpaqueID)
	}
	if p.opencodeFinishReason == "stop" && (p.opencodeStopReportedText || p.opencodeUnboundLateParts && p.opencodeReasoning.answer == "") {
		return false
	}
	if p.opencodeUnboundLateParts && step == p.opencodeLastKnownStep {
		return false
	}
	pendingSameMessage := step == p.opencodeReasoningStep
	return step.known() && bound && p.opencodeText.Len() == 0 && !p.opencodeUnboundText &&
		obs.openCodePartID != "" && obs.openCodeReasoning != "" && (!pendingSameMessage || !p.opencodeReasoning.ambiguous) &&
		(pendingSameMessage && p.opencodeReasoning.answer != "" || strings.Contains(obs.openCodeReasoning, deepSeekThinkingEnd))
}

func (p *processRecord) bindOpenCodeStep(step openCodeStepID) {
	if step.known() {
		if p.opencodeLastKnownStep != step {
			p.opencodeUnboundLateParts = false
		}
		if p.opencodeLastKnownStep.known() && p.opencodeLastKnownStep != step {
			if p.opencodeEarlierSteps == nil {
				p.opencodeEarlierSteps = make(map[openCodeStepID]struct{})
			}
			p.opencodeEarlierSteps[p.opencodeLastKnownStep] = struct{}{}
		}
		p.opencodeLastKnownStep = step
	}
	p.opencodeStep = step
}

func (p *processRecord) beginOpenCodeStep(step openCodeStepID) {
	// An anonymous start resets the attempt, but the native renderer may
	// reuse the message ID. Retire it only after a different ID is bound.
	// A part reconciled after a stop cannot identify a step within a reused ID.
	p.opencodeUnboundLateParts = p.opencodeLastKnownStep.known() && (!step.known() || step == p.opencodeLastKnownStep)
	p.bindOpenCodeStep(step)
	p.opencodeStartPartID = ""
	p.opencodeText.Reset()
	p.opencodeStopReportedText = false
	p.opencodeTruncated = false
	p.opencodeUnboundText = false
	p.opencodeFinishReason = ""
	p.opencodeReasoning = openCodeReasoning{}
	p.opencodeReasoningStep = openCodeStepID{}
}

// resultFromObservation builds the session result from a native terminal
// record. The caller holds p.mu.
func (p *processRecord) resultFromObservation(obs parsedObservation) *Result {
	if p.codexCommandDeclined {
		return &Result{
			Success: false, State: StateFailed, Error: "Codex declined a command because headless approval is disabled.", SessionRef: p.ref,
			Data: map[string]any{
				"diagnostic_code":       "native_command_declined",
				"failure_category":      "permission",
				"failure_structured":    true,
				"terminal_source_state": "native_command_declined",
			},
		}
	}
	data := maps.Clone(obs.Data)
	if data == nil {
		data = map[string]any{}
	}
	// A structured failure is a diagnostic, not an answer. Do not keep an
	// earlier assistant message as the failed turn's content.
	structured, _ := data["failure_structured"].(bool)
	content, contentType, contentSource := "", "", ""
	summary := obs.Summary
	truncated := obs.ContentTruncated
	if !structured {
		content = firstNonEmpty(obs.Content, p.finalContent)
		contentType = firstNonEmpty(obs.ContentType, p.contentType)
		contentSource = firstNonEmpty(obs.ContentSource, p.contentSource)
		summary = firstNonEmpty(obs.Summary, boundedString(content, 2048))
		truncated = obs.ContentTruncated || p.contentTruncated
	}
	if data["diagnostic_code"] == "empty_terminal_result" && content != "" {
		data["result_content_source"] = "assistant_message_fallback"
		contentSource = "assistant"
	} else if content != "" {
		data["result_content_source"] = firstNonEmpty(contentSource, "terminal_result")
	}
	if obs.SourceState != "" {
		data["terminal_source_state"] = obs.SourceState
	}
	result := &Result{Success: obs.Success, State: obs.State, Summary: summary, Content: content, ContentType: contentType, ContentTruncated: truncated, Error: obs.Error, SessionRef: p.ref, Data: data, TokenUsage: obs.TokenUsage}
	applyParseWarning(result, p.parseWarnings)
	return result
}

const progressCoalesceInterval = 15 * time.Second

func (p *processRecord) coalesceWindow() time.Duration {
	if p.metadataCoalesceWindow > 0 {
		return p.metadataCoalesceWindow
	}
	return progressCoalesceInterval
}

func (p *processRecord) currentTime() time.Time {
	if p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

func metadataObservationKey(obs parsedObservation) (string, bool) {
	// OpenCode step controls are low-frequency state transitions. They must
	// reach the execution projection so a later step clears stale retry usage;
	// repeated step_start events are distinct evidence, not heartbeats.
	// Repeatable reasoning and tool-progress metadata still coalesces; a text
	// observation immediately after a 429 is retained by ingestObservationLocked
	// so the retry can be cleared.
	if openCodeStatefulControl(obs.SourceState) {
		return "", false
	}
	if (obs.Kind != "health" && obs.Kind != "progress") || obs.Terminal || obs.Content != "" || obs.Error != "" || obs.CursorAuthority || obs.SourcePosition != "" {
		return "", false
	}
	key := strings.Join([]string{obs.Kind, obs.SourceState, string(obs.State), string(obs.Liveness), string(marshalStable(obs.Data))}, "\x00")
	return key, true
}

func (p *processRecord) reapedChan() <-chan struct{} {
	if p.reaped != nil {
		return p.reaped
	}
	return p.done
}

func (p *processRecord) finish(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cloudSubmission != nil {
		p.result = p.cloudSubmission
		p.cloudSubmission = nil
	}
	if p.exitCode == nil {
		code := 0
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok && e.ProcessState != nil {
				code = e.ProcessState.ExitCode()
			} else {
				code = -1
			}
		}
		p.exitCode = &code
	}
	// One-shot adapters may print a JSON answer before a later process failure. The
	// owned process exit is authoritative for this one-shot command.
	if p.terminal {
		// The PTY handshake decided the outcome; agentctl hung up the
		// terminal, so a signal exit status is expected and not a failure.
		if p.result == nil {
			p.result = &Result{Success: false, State: StateFailed, Error: "terminal launcher exited without a receipt", SessionRef: p.ref, Data: map[string]any{"diagnostic_code": "cloud_receipt_missing"}}
		}
		p.result.ExitCode = p.exitCode
		if p.cancelled && !p.result.Success && p.result.State != StateCancelled {
			p.result.State = StateCancelled
			p.result.Error = "native process cancelled"
		}
	} else if p.parser != nil && p.parser.Name() == "grok-json" && p.result != nil {
		// A structured failure keeps its classified cause; a success frame
		// followed by a nonzero exit is not an answer.
		p.result.ExitCode = p.exitCode
		if p.cancelled || (p.exitCode != nil && *p.exitCode != 0) {
			failedCause := ""
			if !p.result.Success && p.result.State == StateFailed {
				failedCause = p.result.Error
			}
			p.result.Success = false
			p.result.Content = ""
			p.result.Summary = ""
			p.result.ContentType = ""
			p.result.ContentTruncated = false
			delete(p.result.Data, "result_content_source")
			if p.cancelled {
				p.result.State = StateCancelled
				p.result.Error = "native process cancelled"
			} else {
				p.result.State = StateFailed
				p.result.Error = firstNonEmpty(failedCause, p.stderrDiagnostic.Message(), p.result.Error, "native agent exited unsuccessfully")
			}
		}
	} else if p.parser != nil && (p.parser.Name() == antigravityFormat || p.parser.Name() == "openclaw-json" || p.parser.Name() == "hermes-stream-json" || p.parser.Name() == "zcode-json" || p.parser.Name() == "cloud-receipt" || p.parser.Name() == claudeCloudReceiptParserName || p.parser.Name() == cursorCloudReceiptParserName) && p.result != nil {
		p.result.ExitCode = p.exitCode
		if p.cancelled || (p.exitCode != nil && *p.exitCode != 0) {
			p.result.Success = false
			p.result.Content = ""
			p.result.Summary = ""
			p.result.ContentType = ""
			p.result.ContentTruncated = false
			delete(p.result.Data, "result_content_source")
			if p.cancelled {
				p.result.State = StateCancelled
				p.result.Error = "native process cancelled"
			} else {
				p.result.State = StateFailed
				p.result.Error = firstNonEmpty(p.stderrDiagnostic.Message(), p.result.Error, "native agent exited unsuccessfully")
			}
		}
	} else if p.result != nil && p.result.Success && (p.cancelled || *p.exitCode != 0) {
		// Codex exits nonzero when a turn that reported completion also hit a
		// fatal error. No harness's success frame outranks its own exit code.
		p.result.ExitCode = p.exitCode
		p.result.Success = false
		p.result.State = StateFailed
		p.result.Content = ""
		p.result.Summary = ""
		p.result.ContentType = ""
		p.result.ContentTruncated = false
		delete(p.result.Data, "result_content_source")
		if p.cancelled {
			p.result.State = StateCancelled
			p.result.Error = "native process cancelled"
		} else {
			p.result.Error = firstNonEmpty(p.lastError, p.stderrDiagnostic.Message(), "native agent exited unsuccessfully")
		}
	}
	if p.result == nil && p.sawDevinPrint && !p.cancelled && p.exitCode != nil && *p.exitCode == 0 {
		if strings.TrimSpace(p.devinPrintAnswer) == "" {
			p.result = &Result{Success: false, State: StateFailed, ExitCode: p.exitCode, SessionRef: p.ref, Error: "devin print exited without an answer", Data: map[string]any{"diagnostic_code": "empty_terminal_result", "terminal_source_state": "devin.print"}}
		} else {
			content := p.devinPrintAnswer
			p.result = &Result{Success: true, State: StateCompleted, Summary: boundedString(content, 2048), Content: content, ContentType: "text/plain", ExitCode: p.exitCode, SessionRef: p.ref, Data: map[string]any{"result_content_source": "assistant_terminal_result", "terminal_source_state": "devin.print"}}
		}
	}
	if p.result == nil && p.sawOpenCode && !p.cancelled && p.exitCode != nil && *p.exitCode == 0 {
		content := p.opencodeText.String()
		source := "assistant_terminal_result"
		truncated := p.opencodeTruncated
		if content == "" {
			content = p.opencodeReasoning.finalAnswer()
			source = openCodeReasoningFallbackSource
			truncated = p.opencodeReasoning.truncated
		}
		data := map[string]any{"terminal_source_state": "opencode.run"}
		switch {
		case p.lastError != "":
			p.result = &Result{Success: false, State: StateFailed, Error: p.lastError, ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
		case p.opencodeUnboundText && p.opencodeText.Len() == 0:
			data["diagnostic_code"] = "incomplete_terminal_result"
			p.result = &Result{Success: false, State: StateFailed, Error: "opencode run emitted text without a matching assistant message", ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
		case p.opencodeFinishReason != "stop":
			data["diagnostic_code"] = "incomplete_terminal_result"
			p.result = &Result{Success: false, State: StateFailed, Error: "opencode run exited without a final step_finish with reason stop", ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
		case strings.TrimSpace(content) == "":
			data["diagnostic_code"] = "empty_terminal_result"
			p.result = &Result{Success: false, State: StateFailed, Error: "opencode run exited without an assistant answer", ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
		default:
			data["result_content_source"] = source
			p.result = &Result{Success: true, State: StateCompleted, Summary: boundedString(content, 2048), Content: content, ContentType: "text/plain", ContentTruncated: truncated, ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
		}
	}
	if p.result == nil && p.resultPath != "" {
		limit := p.maxOutput
		if limit <= 0 {
			limit = defaultOutputLimit
		}
		info, statErr := os.Lstat(p.resultPath)
		switch {
		case statErr != nil:
			if !os.IsNotExist(statErr) {
				p.addParseWarningLocked(diagnosticResultFileUnreadable)
			}
		case info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular():
			p.addParseWarningLocked(diagnosticResultFileUnreadable)
		case info.Size() > int64(limit):
			p.addParseWarningLocked(diagnosticStreamLimitExceeded)
		default:
			if f, openErr := os.Open(p.resultPath); openErr != nil {
				if !os.IsNotExist(openErr) {
					p.addParseWarningLocked(diagnosticResultFileUnreadable)
				}
			} else {
				data, readErr := io.ReadAll(io.LimitReader(f, int64(limit)+1))
				_ = f.Close()
				if readErr != nil {
					p.addParseWarningLocked(diagnosticResultFileUnreadable)
				} else if len(data) > limit {
					p.addParseWarningLocked(diagnosticStreamLimitExceeded)
				} else {
					obs := p.parser.Parse(bytes.TrimSpace(data), false)
					if obs.Terminal {
						p.result = p.resultFromObservation(obs)
						p.result.ExitCode = p.exitCode
					}
				}
			}
		}
	}
	if p.parser != nil && p.parser.Name() == "zcode-json" && !p.cancelled && (p.result != nil && p.result.State == StateFailed || p.result == nil && p.exitCode != nil && *p.exitCode != 0) {
		// ZCode stderr may include request or trace identifiers. Store a
		// bounded generic reason when no safe classifier matched.
		if p.zcodeFailure != nil {
			p.result = p.zcodeFailureResultLocked()
		} else if p.result == nil || p.result.Error == "" {
			p.result = p.zcodeFailureResultLocked()
		} else if structured, _ := p.result.Data["failure_structured"].(bool); !structured {
			p.result = p.zcodeFailureResultLocked()
		}
	}
	// Use a recognized terminal log error as a fallback for ordinary stderr.
	if !p.cancelled && p.reviewLogError != nil && (*p.exitCode != 0 || p.result != nil && p.result.State == StateFailed) &&
		(p.stderrDiagnostic == nil || p.stderrDiagnostic.Code == "unclassified") {
		p.stderrDiagnostic = p.reviewLogError
	}
	// A recognized stderr cause (authentication, network, capacity) is more
	// actionable than "no events"; only unexplained early exits get this code.
	if p.result == nil && p.parser != nil && p.parser.Name() == "opencode-json" && !p.sawOpenCode && !p.cancelled && (p.stderrDiagnostic == nil || p.stderrDiagnostic.Code == "unclassified") {
		p.result = &Result{Success: false, State: StateFailed, Error: "opencode exited before emitting any event", ExitCode: p.exitCode, SessionRef: p.ref, Data: map[string]any{"diagnostic_code": "opencode_exited_before_any_event", "terminal_source_state": "opencode.run"}}
	}
	if p.result == nil {
		if p.cancelled {
			p.result = &Result{Success: false, State: StateCancelled, Error: "native process cancelled", ExitCode: p.exitCode, SessionRef: p.ref}
		} else if p.exitCode != nil && *p.exitCode != 0 {
			var data map[string]any
			errMsg := firstNonEmpty(p.lastError, p.stderrDiagnostic.Message(), "native process exited unsuccessfully")
			if (p.stderrDiagnostic != nil && p.stderrDiagnostic.Code == "policy_refused") || (p.ref.Adapter == "codex" && *p.exitCode == 3 && (p.stderrDiagnostic == nil || p.stderrDiagnostic.Code == "unclassified")) {
				data = map[string]any{"diagnostic_code": "policy_refused"}
				errMsg = (&diagnostic.Stderr{Code: "policy_refused"}).Message()
			}
			p.result = &Result{Success: false, State: StateFailed, Error: errMsg, ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
		} else if p.lastTurn != nil {
			result := *p.lastTurn
			result.ExitCode = p.exitCode
			result.SessionRef = p.ref
			p.result = &result
		} else {
			// A zero exit code does not establish domain success. Native adapters
			// require an explicit terminal result in their structured stream.
			state := StateOrphaned
			if p.parser != nil && p.parser.Name() == "generic-process-json" {
				state = StateFailed
			}
			p.result = &Result{Success: false, State: state, Error: "native process exited cleanly without an explicit structured terminal result", ExitCode: p.exitCode, SessionRef: p.ref, Data: map[string]any{"diagnostic_code": "result_extraction_failed"}}
			if state == StateFailed {
				p.captureFailedOutputLocked()
			}
		}
	}
	if p.parser != nil && p.parser.Name() == "opencode-json" && p.result != nil {
		p.opencodeReasoning = openCodeReasoning{}
		p.opencodeEarlierSteps = nil
		// Keep the explicit provider rejection without retaining provider text.
		if p.result.State == StateFailed && p.opencodeProviderError && p.opencodeProviderErrorType == "provider.invalid-request" && p.opencodeHTTPStatus != 429 {
			if p.result.Data == nil {
				p.result.Data = map[string]any{}
			}
			p.result.Data["diagnostic_code"] = "opencode_provider_invalid_request"
			p.result.Data["failure_structured"] = true
		}
		if p.result.State == StateFailed && p.opencodeHTTPStatus == 429 && p.opencodeProviderError {
			// A 429 is capacity evidence only while the unresolved terminal
			// cause is the provider error itself. When finish chose a local
			// completion/extraction diagnostic (for example
			// incomplete_terminal_result after a retry), keep that diagnostic;
			// the retry stays available as rate_limit metadata and events.
			if p.result.Data == nil {
				p.result.Data = map[string]any{}
			}
			p.result.Data["failure_structured"] = true
			p.result.Data["failure_category"] = "capacity"
			p.result.Data["http_status"] = p.opencodeHTTPStatus
			if p.opencodeRetryAfterMS > 0 {
				p.result.Data["retry_after_ms"] = p.opencodeRetryAfterMS
			}
			if p.opencodeProviderErrorType != "" {
				p.result.Data["provider_error_type"] = p.opencodeProviderErrorType
			}
		}
	}
	p.applyCloudAuthLocked()
	if p.result.State == StateFailed && p.stderrDiagnostic != nil {
		if p.result.Data == nil {
			p.result.Data = map[string]any{}
		}
		p.result.Data["stderr_diagnostic"] = p.stderrDiagnostic
		if p.ref.Adapter == "codex-cloud" {
			applyCodexCloudStderr(p.result, p.stderrDiagnostic)
		}
		if p.result.Error == "" {
			p.result.Error = p.stderrDiagnostic.Message()
		}
	}
	if p.streamTokenUsage != nil {
		usage := *p.streamTokenUsage
		p.result.TokenUsage = &usage
	}
	if p.codexHome != "" {
		threadID := p.ref.OpaqueID
		if !validCodexThreadID(threadID) {
			threadID = p.codexRolloutCheckpoint.ThreadID
		}
		if p.result.TokenUsage == nil && p.result.Data["terminal_source_state"] == "turn.failed" {
			p.result.UsageWindow, p.result.TokenUsage = codexRolloutUsage(p.codexHome, threadID, &p.codexRolloutCheckpoint)
		} else {
			p.result.UsageWindow = codexUsageWindow(p.codexHome, threadID)
		}
	}
	if p.launch.ReviewExit != nil {
		last := p.reviewLastOutput
		if last.IsZero() {
			last = p.startedAt
		}
		stream := ReviewDiagnostics{
			State: p.result.State, ExitCode: p.exitCode, ElapsedMS: time.Since(p.startedAt).Milliseconds(),
			LastOutputMS: last.Sub(p.startedAt).Milliseconds(), StdoutBytes: p.stdoutBytes, StderrBytes: p.stderrBytes,
			ProviderClass: p.opencodeProviderErrorType, TimeoutHint: p.reviewTimeoutHint || p.opencodeProviderErrorType == "provider.timeout", Cancelled: p.cancelled || *p.exitCode == 130 || *p.exitCode == 143,
		}
		if *p.exitCode == -1 && p.cmd != nil && p.cmd.ProcessState != nil {
			stream.Signal, _ = strings.CutPrefix(p.cmd.ProcessState.String(), "signal: ")
		}
		if p.stderrDiagnostic != nil {
			stream.StderrClass = p.stderrDiagnostic.Code
		}
		p.result.Review = &stream
		p.launch.ReviewExit(stream)
		p.launch.ReviewExit = nil
	}
	applyParseWarning(p.result, p.parseWarnings)
	p.updatedAt = time.Now().UTC()
	select {
	case <-p.done:
	default:
		close(p.done)
	}
}

func (p *processRecord) captureFailedOutputLocked() {
	if p.outputDir == "" {
		return
	}
	outputs, err := diagnostic.OpenOutputs(p.outputDir, true)
	if err == nil {
		defer outputs.Close()
		path, writeErr := outputs.Write(p.executionID, p.outputPrefix)
		if writeErr == nil {
			p.result.Data["output_ref"] = path
			p.result.Data["output_truncated"] = p.outputTruncated
			return
		}
	}
	p.result.Data["output_capture_error"] = "output_capture_failed"
}

func (p *processRecord) zcodeFailureResultLocked() *Result {
	message := "ZCode execution failed"
	data := map[string]any{"family": "zcode", "failure_structured": true}
	if p.zcodeFailure != nil {
		message = p.zcodeFailure.Message
		if p.zcodeFailure.Category != "" {
			data["failure_category"] = p.zcodeFailure.Category
		}
		if p.zcodeFailure.NativeCode != "" {
			data["native_code"] = p.zcodeFailure.NativeCode
		}
	}
	return &Result{Success: false, State: StateFailed, Error: message, ExitCode: p.exitCode, SessionRef: p.ref, Data: data}
}

type nativeConfig struct {
	Manifest      Manifest
	Binary        string
	Parser        outputParser
	StatusArgs    func(SourceRef) []string
	EventsArgs    func(SourceRef, string) []string
	ResultArgs    func(SourceRef) []string
	ResumeArgs    func(SourceRef, []string) []string
	CancelArgs    func(SourceRef, string) []string
	PollStatus    bool
	OutputLimit   int
	LaunchKind    string
	TransformArgv func([]string) []string
	// WholeStdout asks the adapter to parse stdout as one bounded JSON
	// document after EOF. Use this for finite CLIs that pretty-print a page
	// across several lines rather than emitting JSONL observations.
	WholeStdout bool
	// HardOneShotDeadline makes finite probe commands kill their process group
	// and return as soon as the caller context expires. The background waiter
	// still owns reaping; this avoids extending a read deadline with the normal
	// five-second graceful-cancellation window.
	HardOneShotDeadline bool
	// NewActivitySource declares a secondary activity signal for CLIs that stay
	// silent on stdout while working. It receives the child's environment and
	// returns a source bound to this launch plus environment entries that bind
	// the child to it. A nil source means no exclusive signal is available.
	NewActivitySource func(env []string) (activitySource, []string, error)
	// PrepareLaunch lays down launch-scoped state after the child's argv,
	// working directory and environment are final and before it starts. It may
	// return environment entries that override the child's. A refusal fails the
	// launch closed. The returned release runs exactly once: after the child is
	// reaped, or at once when the launch fails to start.
	PrepareLaunch func(cwd string, argv, env []string) (release func(), extraEnv []string, err error)
	// Terminal reports an invocation that needs a pseudo-terminal: the child
	// gets the PTY slave as stdin, stdout, stderr and controlling terminal,
	// and TerminalDriver reads and answers the master until it returns the
	// launch's terminal observation. agentctl then closes the PTY and the
	// child's exit status no longer decides the outcome.
	Terminal       func(argv []string) bool
	TerminalDriver func(ctx context.Context, terminal io.ReadWriter, argv []string) parsedObservation
	// TerminalRows and TerminalColumns size the PTY; zero keeps the default.
	TerminalRows, TerminalColumns uint16
}

// cloudSubmissionParser reads a finite cloud CLI's whole stdout and returns
// its receipt observation, published when the process exits.
type cloudSubmissionParser interface {
	outputParser
	parseSubmission(r io.Reader, limit int) parsedObservation
}

// cloudLiveSessionParser is a cloud submission parser that can name the
// remote session while the CLI still runs.
type cloudLiveSessionParser interface {
	parseSubmissionLive(r io.Reader, limit int, announce func(id string)) parsedObservation
}

func (p cloudReceiptParser) parseSubmission(r io.Reader, limit int) parsedObservation {
	return p.parseStream(readCloudStream(r, limit))
}

// NativeAdapter implements the common process/session behavior. Constructors
// below provide reviewed defaults for each supported runtime.
type NativeAdapter struct {
	config nativeConfig
	mu     sync.Mutex
	byKey  map[string]*processRecord
	byPID  map[int]*processRecord
}

func setEnvironment(env []string, values map[string]string) []string {
	filtered := env[:0]
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if _, replace := values[key]; ok && replace {
			continue
		}
		filtered = append(filtered, entry)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := values[key]
		filtered = append(filtered, key+"="+value)
	}
	return filtered
}

func newNativeAdapter(config nativeConfig) *NativeAdapter {
	if config.OutputLimit <= 0 {
		config.OutputLimit = defaultOutputLimit
	}
	if config.LaunchKind == "" {
		config.LaunchKind = config.Manifest.Adapter + "_session"
	}
	return &NativeAdapter{config: config, byKey: map[string]*processRecord{}, byPID: map[int]*processRecord{}}
}

func (a *NativeAdapter) Name() string       { return a.config.Manifest.Adapter }
func (a *NativeAdapter) Manifest() Manifest { return a.config.Manifest }

func (a *NativeAdapter) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	started := time.Now().UTC()
	path := req.Executable
	if path == "" {
		path = a.config.Binary
	}
	if path == "" {
		return ProbeResult{}, dependencyError("adapter has no executable discovery rule", nil)
	}
	if a.Name() == "antigravity" || a.Name() == "antigravity-cloud" {
		path = resolveAntigravityExecutable(path)
	}
	resolved, err := resolveExecutable(path)
	if err != nil {
		return ProbeResult{}, dependencyError("native executable is unavailable", err)
	}
	backendVersion := ""
	if len(a.config.Manifest.ProbeActions) != 0 {
		action := a.config.Manifest.ProbeActions[0]
		if action.SideEffectClass != "read_only" || action.WritesCache {
			return ProbeResult{}, capabilityError(CapabilitySnapshot, "declared probe action is not read-only")
		}
		probeArgs := append([]string(nil), action.Argv...)
		if len(probeArgs) == 0 {
			return ProbeResult{}, invalidRequest("declared probe action has empty argv")
		}
		for i, arg := range probeArgs {
			if arg == "{executable}" {
				probeArgs[i] = resolved
			}
		}
		probeTimeout := req.Timeout
		if probeTimeout <= 0 {
			probeTimeout = a.config.Manifest.VersionProbeTimeout()
			if probeTimeout <= 0 {
				probeTimeout = defaultVersionProbeTimeout
			}
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		cmd := exec.CommandContext(probeCtx, probeArgs[0], probeArgs[1:]...)
		cmd.Env = WithoutCallerDeclaration(os.Environ())
		// A launcher shim can fork a helper that inherits stdout; killing only
		// the direct child would leave Run waiting on that pipe past the probe
		// deadline. Kill the whole group, and stop waiting on output shortly after.
		prepareProcess(cmd)
		cmd.Cancel = func() error { return killProcess(cmd) }
		cmd.WaitDelay = 250 * time.Millisecond
		var out bytes.Buffer
		// os/exec serializes capture when both streams share the same writer.
		// Separate wrappers around out would race on the buffer and its limit.
		cmd.Stdout = &limitedWriter{w: &out, n: 8192}
		cmd.Stderr = cmd.Stdout
		probeStarted := time.Now()
		cmdErr := cmd.Run()
		// WaitDelay reports a clean exit whose output pipe a forked helper still
		// holds as ErrWaitDelay; the version was already printed, so keep it.
		if errors.Is(cmdErr, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
			cmdErr = nil
		}
		if cmdErr != nil {
			if probeCtx.Err() != nil {
				// A caller deadline (e.g. run --timeout) is reported as the caller's, not as the probe budget.
				if ctx.Err() != nil {
					return ProbeResult{}, nativeContextError(ctx, "native version probe")
				}
				if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
					return ProbeResult{}, nativeVersionProbeTimeoutError(a.Name(), probeTimeout, time.Since(probeStarted))
				}
				return ProbeResult{}, nativeContextError(probeCtx, "native version probe")
			}
			return ProbeResult{}, nativeProbeCommandError(out.String(), cmdErr)
		}
		backendVersion = firstLine(out.String())
	}
	var effectiveArgv []string
	if a.Name() == "opencode" && req.ManagedOpenCodePlan {
		effectiveArgv = OpenCodeLegacyRecipeArgv(req.Argv, backendVersion)
		if effectiveArgv != nil {
			req.Argv = effectiveArgv
		}
	}
	digest, digestErr := executableDigest(resolved)
	if digestErr != nil {
		digest = ""
	}
	capabilities := make([]Capability, 0, len(a.config.Manifest.Capabilities))
	for _, declaration := range a.config.Manifest.Capabilities {
		if declaration.Name == CapabilitySteer {
			capabilities = append(capabilities, NegotiateSteer(a.config.Manifest, req.Argv, req.PromptDelivery, req.PromptArgs))
			continue
		}
		if declaration.Name == CapabilityResume {
			resume := NegotiateResume(a.config.Manifest, req.Argv, req.PromptDelivery, req.PromptArgs)
			if a.Name() == "zcode" && backendVersion != "0.17.0" {
				resume.Status, resume.Reason = CapabilityUnavailable, "ZCode continuation is verified only for CLI 0.17.0"
			}
			if a.Name() == "opencode" && !OpenCodeResumeVersionSupported(backendVersion) {
				resume.Status, resume.Reason = CapabilityUnavailable, "OpenCode continuation is verified only for CLI 2.2.6 and 2.3.2"
			}
			capabilities = append(capabilities, resume)
			continue
		}
		capabilities = append(capabilities, NegotiateInvocation(a.config.Manifest, req.Argv, declaration.Name, InvocationPrompt{Delivery: req.PromptDelivery, Bytes: req.PromptBytes}))
	}
	invocationFingerprint := ""
	if len(req.Argv) != 0 {
		invocationFingerprint = Fingerprint(append(append([]string(nil), req.Argv...), req.PromptDelivery, strconv.Itoa(req.PromptBytes))...)
	}
	scope := Fingerprint(a.Name(), backendVersion, digest, req.Profile, req.Endpoint, req.Workspace, invocationFingerprint)
	return ProbeResult{AdapterVersion: a.config.Manifest.AdapterVersion, BackendVersion: backendVersion, Executable: resolved, ExecutableDigest: digest, ScopeFingerprint: scope, ProbedAt: started, FreshFor: time.Minute, ReadOnly: true, Capabilities: capabilities, EffectiveArgv: effectiveArgv}, nil
}

func invocationSatisfied(argv []string, constraints map[string]any) bool {
	if subcommand, _ := constraints["required_subcommand"].(string); subcommand != "" && (len(argv) < 2 || argv[1] != subcommand) {
		return false
	}
	return invocationRequirementSatisfied(argv, constraints)
}

func invocationRequirementSatisfied(argv []string, constraints map[string]any) bool {
	requirement, ok := constraints["required_argv"].(map[string]any)
	if !ok || len(requirement) == 0 {
		return true
	}
	flag, _ := requirement["flag"].(string)
	kind, _ := requirement["kind"].(string)
	want, _ := requirement["value"].(string)
	matchedPresence := false
	seenValue := false
	actualValue := ""
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			break
		}
		if kind == "presence" && arg == flag {
			matchedPresence = true
			continue
		}
		if kind != "value" {
			continue
		}
		if arg == flag {
			seenValue = true
			actualValue = ""
			if i+1 < len(argv) && argv[i+1] != "--" {
				actualValue = argv[i+1]
				i++
			}
			continue
		}
		if value, found := strings.CutPrefix(arg, flag+"="); found {
			seenValue = true
			actualValue = value
		}
	}
	if kind == "presence" {
		return matchedPresence
	}
	return seenValue && strings.EqualFold(actualValue, want)
}

func nativeProbeCommandError(output string, cause error) error {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "login keychain is locked") {
		return &AdapterError{
			Code:      ErrAuthenticationRequired,
			Message:   "native version probe requires an unlocked macOS login keychain",
			Retryable: true,
			Details: map[string]any{
				"attention_kind":  "authentication",
				"diagnostic_code": "macos_login_keychain_locked",
				"remediation":     "unlock the login keychain in an interactive macOS user session, then retry",
			},
			Cause: cause,
		}
	}
	details := map[string]any{"diagnostic_code": "native_version_probe_failed"}
	var exitErr *exec.ExitError
	if errors.As(cause, &exitErr) && exitErr.ProcessState != nil {
		details["native_exit_code"] = exitErr.ProcessState.ExitCode()
	}
	return &AdapterError{Code: ErrDependencyUnavailable, Message: "native version probe failed", Retryable: true, Details: details, Cause: cause}
}

func resolveExecutable(name string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		st, err := os.Stat(name)
		if err != nil {
			return "", err
		}
		if st.IsDir() {
			return "", fmt.Errorf("executable path is a directory")
		}
		return name, nil
	}
	return exec.LookPath(name)
}

func executableDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (a *NativeAdapter) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return LaunchResult{}, invalidRequest("launch requires a non-empty argv")
	}
	if err := ValidateInvocationPrompt(a.Name(), req.Argv, req.PromptDelivery, req.Stdin); err != nil {
		return LaunchResult{}, err
	}
	if req.Context != nil && req.Context.Required && !a.config.Manifest.ContextInjection.Guaranteed {
		return LaunchResult{}, capabilityError(CapabilityContextInjection, "required context cannot be guaranteed by this native adapter")
	}
	runCtx := ctx
	var timeoutCancel context.CancelFunc
	started := false
	if req.Timeout > 0 {
		runCtx, timeoutCancel = context.WithTimeout(ctx, req.Timeout)
		defer func() {
			// The timeout context remains owned by a StartOnly child; its timer
			// cancels the child at the requested deadline. All non-start-only
			// paths release it when this call returns.
			if timeoutCancel != nil && (!req.StartOnly || !started) {
				timeoutCancel()
			}
		}()
	}
	argv := append([]string(nil), req.Argv...)
	if a.Name() == "antigravity" || a.Name() == "antigravity-cloud" {
		argv[0] = resolveAntigravityExecutable(argv[0])
	}
	if a.config.TransformArgv != nil {
		argv = a.config.TransformArgv(argv)
	}
	if len(argv) == 0 || argv[0] == "" {
		return LaunchResult{}, invalidRequest("launch argv transform returned an empty argv")
	}
	codexEphemeral := a.config.Parser != nil && a.config.Parser.Name() == "codex-json" && argvHasFlag(argv, "--ephemeral")
	if codexEphemeral && req.ExecutionContext != nil && req.ExecutionContext.Delegated {
		return LaunchResult{}, codexEphemeralDelegationError()
	}
	if err := runCtx.Err(); err != nil {
		return LaunchResult{}, nativeContextError(runCtx, "native process launch")
	}
	var acp *acpSession
	if profile, ok := acpInvocation(a.Name(), argv); ok {
		session, err := newACPSession(profile, req, argv)
		if err != nil {
			return LaunchResult{}, &AdapterError{Code: ErrUsage, Message: err.Error(), Details: map[string]any{"diagnostic_code": "acp_config_invalid"}}
		}
		acp = session
		argv = acpExecArgv(argv)
	}
	// Keep the pinned recipe and parser invocation intact. These flags are
	// launch-only and precede the prompt and any continuation separator.
	execArgv := argv
	if req.ReviewEvent != nil && a.Name() == "opencode" && len(argv) > 1 && argv[1] == "run" {
		execArgv = append([]string{argv[0], "run", "--print-logs", "--log-level", "debug"}, argv[2:]...)
	}
	cmd := exec.Command(execArgv[0], execArgv[1:]...)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	// Account wrappers and explicit launch values choose the Codex home.
	// Inheriting the parent's home would silently override the routed account.
	cmd.Env = launchEnvironment(a.Name(), req.Env)
	if context := req.ExecutionContext; context != nil && context.Authority == "native" {
		cmd.Env = setEnvironment(cmd.Env, map[string]string{
			"AGENTCTL_EXECUTION_ID": context.ExecutionID,
			"AGENTCTL_ADAPTER":      context.Adapter,
			"AGENTCTL_HOST_ID":      context.HostID,
			"AGENTCTL_LABELS":       strings.Join(context.Labels, ","),
			"AGENTCTL_AUTHORITY":    context.Authority,
		})
	}
	var live *liveSession
	var preStartClosers []io.Closer
	defer func() {
		for _, c := range preStartClosers {
			_ = c.Close()
		}
	}()
	if acp != nil {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return LaunchResult{}, dependencyError("cannot open ACP stdin", err)
		}
		acp.stdin = stdin
		preStartClosers = append(preStartClosers, stdin)
	} else if req.PromptDelivery == PromptDeliveryStream {
		route := steerRoutes[a.Name()]
		var protocol liveProtocol
		if route.live != nil {
			protocol, _ = route.live(argv)
		}
		if protocol == nil {
			return LaunchResult{}, capabilityError(CapabilitySteer, "stream prompt delivery requires the adapter's live input argv")
		}
		if len(req.Stdin) == 0 {
			return LaunchResult{}, invalidRequest("stream prompt delivery requires a prompt")
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return LaunchResult{}, dependencyError("cannot open native stdin", err)
		}
		live = &liveSession{protocol: protocol, stdin: stdin}
		preStartClosers = append(preStartClosers, stdin)
	} else if req.Stdin != nil {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	var activity activitySource
	if a.config.NewActivitySource != nil {
		source, extra, err := a.config.NewActivitySource(cmd.Env)
		if err != nil {
			return LaunchResult{}, dependencyError("cannot prepare native activity source", err)
		}
		if source != nil {
			activity = source
			cmd.Env = mergeEnvironment(cmd.Env, extra)
			// Until the watcher owns the source, a failed launch removes it.
			defer func() {
				if activity != nil {
					activity.Close(0)
				}
			}()
		}
	}
	if req.Context != nil {
		// Handles are intentionally opaque; the child is not assumed to read
		// them. Required delivery was checked above.
		if req.Context.Path != "" {
			cmd.Env = append(cmd.Env, "AGENTCTL_CONTEXT_PATH="+req.Context.Path)
		}
		if req.Context.ArtifactRef != "" {
			cmd.Env = append(cmd.Env, "AGENTCTL_CONTEXT="+req.Context.ArtifactRef)
		}
		if req.Context.Instruction != "" {
			cmd.Env = setEnvironment(cmd.Env, map[string]string{"AGENTCTL_CONTEXT_FINGERPRINT": Fingerprint(a.Name(), req.Context.Instruction)})
		}
	}
	prepareProcess(cmd)
	var stdout, stderr io.ReadCloser
	var terminal, terminalSlave *os.File
	if a.config.Terminal != nil && a.config.TerminalDriver != nil && a.config.Terminal(argv) {
		if live != nil || cmd.Stdin != nil {
			return LaunchResult{}, invalidRequest("a terminal launch takes its prompt in argv")
		}
		var err error
		if terminal, terminalSlave, err = startTerminal(cmd, a.config.TerminalRows, a.config.TerminalColumns); err != nil {
			var adapterErr *AdapterError
			if errors.As(err, &adapterErr) {
				return LaunchResult{}, err
			}
			return LaunchResult{}, dependencyError("cannot allocate a pseudo-terminal", err)
		}
		if _, set := environmentLookup(cmd.Env, "TERM"); !set {
			cmd.Env = append(cmd.Env, "TERM=xterm-256color")
		}
		// Until the driver owns the terminal, a failed launch closes it.
		defer func() {
			if terminalSlave != nil {
				terminalSlave.Close()
			}
			if terminal != nil {
				terminal.Close()
			}
		}()
	} else {
		var err error
		stdout, err = cmd.StdoutPipe()
		if err != nil {
			return LaunchResult{}, dependencyError("cannot capture native stdout", err)
		}
		preStartClosers = append(preStartClosers, stdout)
		stderr, err = cmd.StderrPipe()
		if err != nil {
			return LaunchResult{}, dependencyError("cannot capture native stderr", err)
		}
		preStartClosers = append(preStartClosers, stderr)
	}
	release := func() {}
	if a.config.PrepareLaunch != nil {
		dir := cmd.Dir
		if dir == "" {
			var err error
			if dir, err = os.Getwd(); err != nil {
				return LaunchResult{}, dependencyError("cannot resolve the launch working directory", err)
			}
		}
		prepared, extra, err := a.config.PrepareLaunch(dir, argv, cmd.Env)
		if err != nil {
			return LaunchResult{}, err
		}
		cmd.Env = mergeEnvironment(cmd.Env, extra)
		if prepared != nil {
			var once sync.Once
			release = func() { once.Do(prepared) }
		}
		// Preparation may block (ZCode's version probe); never start a child
		// after the caller has cancelled or the deadline has passed.
		if runCtx.Err() != nil {
			release()
			return LaunchResult{}, nativeContextError(runCtx, "native process launch")
		}
	}
	var err error
	var codexHome string
	var codexRolloutRequired bool
	var rolloutCheckpoint codexRolloutCheckpoint
	if a.config.Parser != nil && a.config.Parser.Name() == "codex-json" && !codexEphemeral {
		codexHome, err = effectiveCodexHome(argv[0], cmd.Env, cmd.Dir)
	}
	if a.config.Parser != nil && a.config.Parser.Name() == "codex-json" && !codexEphemeral && req.ExecutionContext != nil && req.ExecutionContext.Delegated {
		codexRolloutRequired = true
		if err != nil {
			release()
			return LaunchResult{}, dependencyError("cannot resolve effective Codex home", err)
		}
		threadID := codexResumeThreadID(argv)
		if req.replaces != nil {
			req.replaces.mu.Lock()
			previousThreadID := req.replaces.ref.OpaqueID
			req.replaces.mu.Unlock()
			if validCodexThreadID(previousThreadID) {
				if threadID != "" && threadID != previousThreadID {
					rolloutCheckpoint = codexRolloutCheckpoint{ThreadID: threadID, Captured: true, Unavailable: true}
				} else {
					threadID = previousThreadID
				}
			}
		}
		if !rolloutCheckpoint.Unavailable {
			rolloutCheckpoint = codexRolloutCheckpointForLaunch(codexHome, threadID)
		}
	}
	if req.BeforeStart != nil {
		if err := req.BeforeStart(runCtx); err != nil {
			release()
			if runCtx.Err() != nil {
				return LaunchResult{}, nativeContextError(runCtx, "native process launch")
			}
			return LaunchResult{}, dependencyError("cannot prepare native process lease", err)
		}
		if runCtx.Err() != nil {
			release()
			return LaunchResult{}, nativeContextError(runCtx, "native process launch")
		}
	}
	if err := cmd.Start(); err != nil {
		release()
		// exec.CommandContext reports a context error from Start when the
		// caller is cancelled before the child is accepted. That is an
		// interruption, not an unavailable executable or other dependency.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return LaunchResult{}, nativeContextError(runCtx, "native process launch")
		}
		return LaunchResult{}, dependencyError("native process failed to start", err)
	}
	preStartClosers = nil
	startedAt := time.Now().UTC()
	if req.OnStarted != nil {
		if err := req.OnStarted(cmd.Process.Pid); err != nil {
			_ = killProcess(cmd)
			_ = cmd.Wait()
			release()
			return LaunchResult{}, dependencyError("cannot record native process lease", err)
		}
	}
	started = true
	if terminalSlave != nil {
		// The child holds its own copy; the master sees EOF once it exits.
		terminalSlave.Close()
		terminalSlave = nil
	}
	ref := SourceRef{Adapter: a.Name(), Kind: a.config.LaunchKind, OpaqueID: strconv.Itoa(cmd.Process.Pid), PID: cmd.Process.Pid}
	parser := a.config.Parser
	switch parser.(type) {
	case opencodeJSONParser:
		parser = opencodeJSONParser{reasoningFallback: openCodeReasoningFallbackEnabled(argv)}
	case *antigravityParser:
		mode, _ := parseAntigravityInvocation(argv)
		parser = &antigravityParser{sessionID: mode.conversation}
	}
	record := &processRecord{cmd: cmd, parser: parser, ref: ref, binding: ref.Binding(), startedAt: startedAt, updatedAt: startedAt, done: make(chan struct{}), reaped: make(chan struct{}), maxOutput: a.config.OutputLimit, resultPath: req.ResultPath, outputDir: req.OutputDir, wholeStdout: a.config.WholeStdout, live: live, codexHome: codexHome, codexRolloutRequired: codexRolloutRequired, codexRolloutCheckpoint: rolloutCheckpoint, launchIdentity: captureProcessLaunch(cmd.Process.Pid, startedAt)}
	if req.ExecutionContext != nil {
		record.executionID = req.ExecutionContext.ExecutionID
	}
	record.acp = acp
	record.launch = req
	record.launch.Stdin = nil
	record.launch.Argv = argv
	record.launch.replaces = nil
	if previous := req.replaces; previous != nil {
		// The resumed process continues the same observation stream, so the
		// owner's event cursor stays valid.
		previous.mu.Lock()
		record.events = append([]Event(nil), previous.events...)
		record.inputAcks = previous.inputAcks
		previous.mu.Unlock()
	}
	a.mu.Lock()
	a.byPID[cmd.Process.Pid] = record
	a.byKey[record.binding.Fingerprint] = record
	if previous := req.replaces; previous != nil {
		// Every reference that resolved to the interrupted process, by
		// fingerprint or by PID, now resolves to its continuation.
		for key, existing := range a.byKey {
			if existing == previous {
				a.byKey[key] = record
			}
		}
		for pid, existing := range a.byPID {
			if existing == previous {
				a.byPID[pid] = record
			}
		}
	}
	a.mu.Unlock()
	if activity != nil {
		go a.watchActivity(record, activity, a.Name(), activityPollInterval, activityEmitInterval)
		activity = nil
	}
	if terminal != nil {
		record.terminal = true
		record.pipes.Add(1)
		go a.driveTerminal(runCtx, record, terminal)
		terminal = nil
	} else {
		record.pipes.Add(2)
		if acp != nil {
			go acp.serve(record, stdout)
		} else {
			go a.readPipe(record, stdout, false)
		}
		go a.readPipe(record, stderr, true)
	}
	if live != nil {
		// Readers are already draining stdout, so a large prompt cannot wedge
		// against a child that is writing while it reads.
		if _, err := live.send(req.Stdin); err != nil {
			a.cancelRecord(record, "kill", 0)
			live.close()
			record.pipes.Wait()
			waitErr := cmd.Wait()
			close(record.reaped)
			release()
			record.finish(waitErr)
			started = false
			return LaunchResult{}, err
		}
	}
	go func() {
		// StdoutPipe/StderrPipe require all reads to complete before Wait. Calling
		// Wait concurrently may close a pipe while the final structured document
		// is still being drained, producing a false malformed/no-page result.
		record.pipes.Wait()
		err := cmd.Wait()
		close(record.reaped)
		release()
		if runCtx.Err() != nil {
			record.mu.Lock()
			record.cancelled = true
			record.mu.Unlock()
		}
		if live != nil {
			live.close()
		}
		record.finish(err)
	}()
	if req.StartOnly {
		// exec.Command deliberately leaves signal escalation under adapter
		// control. Preserve the caller/deadline ownership that CommandContext
		// previously supplied, while using the same TERM-then-KILL policy as an
		// explicit cancel request.
		ownedCancel := timeoutCancel
		timeoutCancel = nil
		go func() {
			if ownedCancel != nil {
				defer ownedCancel()
			}
			select {
			case <-runCtx.Done():
				a.cancelRecord(record, "term", 5*time.Second)
			case <-record.done:
			}
		}()
	}
	window := req.DiscoveryWindow
	if window <= 0 {
		window = 250 * time.Millisecond
	}
	timer := time.NewTimer(window)
	select {
	case <-record.done:
	case <-timer.C:
	case <-runCtx.Done():
	}
	timer.Stop()
	if !req.StartOnly {
		// A normal daemonless launch owns the child until it exits. This keeps
		// stdout/stderr pipes attached and guarantees Wait reaps the process
		// before the caller can return. Callers that intentionally supervise a
		// live process in-process must opt into StartOnly explicitly.
		if _, err := a.waitRecord(runCtx, record, true, req.hardContextDeadline); err != nil {
			return LaunchResult{Session: a.session(record), Result: a.currentResult(record)}, err
		}
	}
	return LaunchResult{Session: a.session(record), Result: a.currentResult(record)}, nil
}

func nativeContextError(ctx context.Context, operation string) *AdapterError {
	err := ctx.Err()
	if errors.Is(err, context.DeadlineExceeded) {
		return &AdapterError{Code: ErrTimeout, Message: operation + " timed out", Retryable: true, Cause: err}
	}
	return &AdapterError{Code: ErrExecutionCancelled, Message: operation + " cancelled", Retryable: false, Cause: err}
}

func nativeVersionProbeTimeoutError(adapterName string, timeout, elapsed time.Duration) *AdapterError {
	return &AdapterError{
		Code:      ErrTimeout,
		Message:   fmt.Sprintf("%s version probe timed out (timeout %s, elapsed %s); the host may be overloaded", adapterName, timeout, elapsed),
		Retryable: true,
		Details: map[string]any{
			"diagnostic_code":        "native_version_probe_timeout",
			"adapter":                adapterName,
			"timeout":                timeout.String(),
			"elapsed":                elapsed.String(),
			"host_may_be_overloaded": true,
		},
		Cause: context.DeadlineExceeded,
	}
}

func (a *NativeAdapter) readPipe(record *processRecord, r io.Reader, stderr bool) {
	defer record.pipes.Done()
	if record.wholeStdout && !stderr {
		limit := record.maxOutput
		if limit <= 0 {
			limit = defaultOutputLimit
		}
		if parser, cloud := record.parser.(cloudSubmissionParser); cloud {
			// Defer publishing the cloud outcome until the CLI has exited.
			var obs parsedObservation
			if live, ok := parser.(cloudLiveSessionParser); ok {
				// A long cloud run names its remote session before it ends.
				obs = live.parseSubmissionLive(r, limit, func(id string) {
					record.mu.Lock()
					defer record.mu.Unlock()
					if !record.sessionKnown {
						record.ref.OpaqueID = id
						record.binding = record.ref.Binding()
						record.sessionKnown = true
					}
				})
			} else {
				obs = parser.parseSubmission(r, limit)
			}
			record.mu.Lock()
			if id, _ := obs.Data["session_id"].(string); id != "" {
				// The cloud thread is the native session a follow-up turn resumes.
				record.ref.OpaqueID = id
				record.binding = record.ref.Binding()
				record.sessionKnown = true
			}
			record.cloudSubmission = record.resultFromObservation(obs)
			record.mu.Unlock()
			return
		}
		document, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
		if err != nil {
			record.addParseWarning(diagnosticRecordTooLarge)
			return
		}
		if len(document) > limit {
			record.addParseWarning(diagnosticStreamLimitExceeded)
			// Keep draining so the child can finish writing and exit.
			_, _ = io.Copy(io.Discard, r)
			return
		}
		record.ingest(document, false)
		return
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxStructuredRecordBytes)
	if _, grok := record.parser.(grokParser); grok && !stderr {
		scanner.Split(splitGrokFrames())
		// A malformed or oversized frame can stop scanning before EOF.
		defer io.Copy(io.Discard, r)
	}
	for scanner.Scan() {
		record.ingest(scanner.Bytes(), stderr)
	}
	if err := scanner.Err(); err != nil {
		record.addParseWarning(diagnosticRecordTooLarge)
	}
}

// driveTerminal runs the adapter's PTY handshake, records its receipt as the
// launch outcome, and closes the PTY. A launcher that does not exit after the
// hang-up is terminated, then killed; the remote session is unaffected.
func (a *NativeAdapter) driveTerminal(ctx context.Context, record *processRecord, terminal *os.File) {
	obs := a.config.TerminalDriver(ctx, terminal, record.launch.Argv)
	record.mu.Lock()
	if id, _ := obs.Data["session_id"].(string); id != "" {
		record.ref.OpaqueID = id
		record.binding = record.ref.Binding()
		record.sessionKnown = true
	}
	record.cloudSubmission = record.resultFromObservation(obs)
	cmd := record.cmd
	record.mu.Unlock()
	terminal.Close()
	record.pipes.Done()
	reaped := record.reapedChan()
	go func() {
		grace := time.NewTimer(claudeCloudHangupGrace)
		defer grace.Stop()
		select {
		case <-reaped:
			return
		case <-grace.C:
		}
		_ = terminateProcess(cmd)
		kill := time.NewTimer(5 * time.Second)
		defer kill.Stop()
		select {
		case <-reaped:
		case <-kill.C:
			_ = killProcess(cmd)
		}
	}()
}

func environmentLookup(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if name, value, ok := strings.Cut(env[i], "="); ok && name == key {
			return value, true
		}
	}
	return "", false
}

func (a *NativeAdapter) recordFor(ref SourceRef) *processRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ref.Fingerprint != "" {
		if record := a.byKey[ref.Fingerprint]; record != nil {
			return record
		}
	}
	if b := ref.Binding(); b.Fingerprint != "" {
		if record := a.byKey[b.Fingerprint]; record != nil {
			return record
		}
	}
	if ref.PID != 0 {
		return a.byPID[ref.PID]
	}
	if ref.OpaqueID != "" {
		for _, record := range a.byPID {
			record.mu.Lock()
			opaqueID := record.ref.OpaqueID
			record.mu.Unlock()
			if opaqueID == ref.OpaqueID {
				return record
			}
		}
	}
	return nil
}

// A streamed answer is provisional until finish reconciles the exit
// status and cancellation under the same lock. Keep the session observable
// while the child is still running, without publishing a stale success.
func (p *processRecord) resultReadyLocked() bool {
	return p.result != nil && (p.terminal || !p.result.Success || p.exitCode != nil)
}

func (a *NativeAdapter) session(record *processRecord) Session {
	record.mu.Lock()
	defer record.mu.Unlock()
	state, live := StateRunning, LivenessAlive
	if record.resultReadyLocked() {
		state = record.result.State
		live = LivenessExited
	} else {
		select {
		case <-record.done:
			state, live = StateFailed, LivenessExited
		default:
		}
	}
	if record.cancelled {
		state, live = StateCancelled, LivenessExited
	}
	session := Session{Ref: record.ref, Binding: record.binding, State: state, Liveness: live, ExitCode: cloneInt(record.exitCode), StartedAt: record.startedAt, UpdatedAt: record.updatedAt, Observation: Observation{Source: "native_stream", Integrity: "verified", ObservedAt: record.updatedAt, FreshFor: nativeObservationFreshness}}
	if record.launchIdentity.PID > 0 {
		launch := record.launchIdentity
		session.Launch = &launch
	}
	return session
}

func (a *NativeAdapter) currentResult(record *processRecord) *Result {
	record.mu.Lock()
	defer record.mu.Unlock()
	if !record.resultReadyLocked() {
		return nil
	}
	v := *record.result
	v.SessionRef = record.ref
	v.Data = maps.Clone(record.result.Data)
	return &v
}

// Wait blocks until a same-process session has a terminal result and confirms
// that the child has been reaped. It never discovers sessions from ambient
// native history after a process restart.
func (a *NativeAdapter) Wait(ctx context.Context, ref SourceRef) (Result, error) {
	if ref.Empty() {
		return Result{}, invalidRequest("wait requires a source reference")
	}
	record := a.recordFor(ref)
	if record == nil {
		return Result{}, &AdapterError{Code: ErrNotFound, Message: "native session is not known to this adapter"}
	}
	if _, err := a.waitRecord(ctx, record, true, false); err != nil {
		return Result{}, err
	}
	result := a.currentResult(record)
	if result == nil {
		return Result{}, &AdapterError{Code: ErrExecutionUnknown, Message: "native process ended without a result", Retryable: true}
	}
	return *result, nil
}

func (a *NativeAdapter) waitRecord(ctx context.Context, record *processRecord, killOnCancel, hardContextDeadline bool) (*Result, error) {
	select {
	case <-record.done:
		return a.currentResult(record), nil
	case <-ctx.Done():
		if killOnCancel {
			if hardContextDeadline {
				a.cancelRecord(record, "kill", 0)
			} else {
				a.cancelRecord(record, "term", 5*time.Second)
			}
		}
		// A hard finite-probe deadline returns after killing the process group;
		// the existing waiter continues to reap it. Normal native work preserves
		// the graceful cancel-and-reap contract.
		if !hardContextDeadline {
			<-record.done
		}
		code, message := ErrExecutionCancelled, "native process cancelled while waiting"
		if ctx.Err() == context.DeadlineExceeded {
			code, message = ErrTimeout, "native process timed out while waiting"
		}
		return a.currentResult(record), &AdapterError{Code: code, Message: message, Retryable: code == ErrTimeout, Cause: ctx.Err()}
	}
}

func (a *NativeAdapter) cancelRecord(record *processRecord, signal string, grace time.Duration) {
	record.mu.Lock()
	record.cancelled = true
	cmd := record.cmd
	record.mu.Unlock()
	if record.acp != nil && grace > 0 && signal != "kill" {
		go record.acp.cancel(record)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-record.done:
			return
		case <-timer.C:
		}
		_ = killProcess(cmd)
		return
	}
	reaped := record.reapedChan()
	select {
	case <-reaped:
		return
	default:
	}
	if cmd != nil && cmd.Process != nil {
		if signal == "kill" || grace <= 0 {
			_ = killProcess(cmd)
			return
		}
		_ = terminateProcess(cmd)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-reaped:
			return
		case <-timer.C:
			_ = killProcess(cmd)
		}
	}
}

func (a *NativeAdapter) Attach(ctx context.Context, req AttachRequest) (Attachment, error) {
	if req.Ref.Empty() {
		return Attachment{}, invalidRequest("attach requires a source reference")
	}
	if record := a.recordFor(req.Ref); record != nil {
		return Attachment{Session: a.session(record)}, nil
	}
	return Attachment{}, &AdapterError{Code: ErrNotFound, Message: "native session is not known to this adapter", Details: map[string]any{"fingerprint": req.Ref.Fingerprint}}
}

func (a *NativeAdapter) Snapshot(ctx context.Context, req SnapshotRequest) (Snapshot, error) {
	if req.Ref.Empty() {
		return Snapshot{}, invalidRequest("snapshot requires a source reference")
	}
	if record := a.recordFor(req.Ref); record != nil {
		return Snapshot{Session: a.session(record)}, nil
	}
	if a.config.StatusArgs == nil {
		return Snapshot{}, capabilityError(CapabilitySnapshot, "native status route is not verified")
	}
	return a.snapshotByCommand(ctx, req.Ref, req.Poll)
}

func (a *NativeAdapter) snapshotByCommand(ctx context.Context, ref SourceRef, poll PollOptions) (Snapshot, error) {
	poll = poll.normalized()
	var last Snapshot
	for attempt := 0; attempt < poll.Attempts; attempt++ {
		args := a.config.StatusArgs(ref)
		launch, err := a.runOneShot(ctx, args, ref)
		if err != nil {
			return Snapshot{}, err
		}
		last = Snapshot{Session: launch.Session}
		if isTerminal(launch.Session.State) || attempt+1 == poll.Attempts {
			return last, nil
		}
		if err := waitPoll(ctx, pollDelay(poll, attempt)); err != nil {
			return Snapshot{}, err
		}
	}
	return last, nil
}

func (a *NativeAdapter) Events(ctx context.Context, req EventsRequest) ([]Event, error) {
	if req.Ref.Empty() {
		return nil, invalidRequest("events requires a source reference")
	}
	if record := a.recordFor(req.Ref); record != nil {
		return record.eventsAfter(req.Cursor), nil
	}
	if a.config.EventsArgs != nil {
		args := a.config.EventsArgs(req.Ref, req.Cursor)
		launch, err := a.runOneShot(ctx, args, req.Ref)
		if err != nil {
			return nil, err
		}
		if record := a.recordFor(launch.Session.Ref); record != nil {
			return record.eventsAfter(req.Cursor), nil
		}
		return nil, nil
	}
	if a.config.PollStatus && a.config.StatusArgs != nil {
		// Polling only reconstructs observation order; it does not advertise a
		// durable stream or cross-restart history.
		snap, err := a.snapshotByCommand(ctx, req.Ref, req.Poll)
		if err != nil {
			return nil, err
		}
		e := Event{Sequence: 1, Cursor: "1", Kind: "health", State: snap.Session.State, SourceState: string(snap.Session.State), ObservedAt: time.Now().UTC(), Ordering: "observation", Payload: map[string]any{"source": "bounded_poll"}}
		e.DedupeKey = Fingerprint(req.Ref.Fingerprint, "poll", string(snap.Session.State))
		return []Event{e}, nil
	}
	return nil, capabilityError(CapabilityEvents, "native event stream and status fallback are unavailable")
}

func (p *processRecord) eventsAfter(cursor string) []Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := 0
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err == nil {
			start = n
		}
	}
	if start < 0 {
		start = 0
	}
	if start >= len(p.events) {
		return nil
	}
	out := make([]Event, len(p.events)-start)
	copy(out, p.events[start:])
	return out
}

func (a *NativeAdapter) Result(ctx context.Context, req ResultRequest) (Result, error) {
	if req.Ref.Empty() {
		return Result{}, invalidRequest("result requires a source reference")
	}
	if record := a.recordFor(req.Ref); record != nil {
		record.mu.Lock()
		defer record.mu.Unlock()
		if record.resultReadyLocked() {
			result := *record.result
			result.SessionRef = record.ref
			result.Data = maps.Clone(record.result.Data)
			return result, nil
		}
		return Result{Success: false, State: StateRunning, SessionRef: record.ref}, nil
	}
	if a.config.ResultArgs == nil {
		return Result{}, capabilityError(CapabilityResult, "native result route is not verified")
	}
	launch, err := a.runOneShot(ctx, a.config.ResultArgs(req.Ref), req.Ref)
	if err != nil {
		return Result{}, err
	}
	if launch.Result == nil {
		return Result{}, &AdapterError{Code: ErrExecutionUnknown, Message: "native result did not include an explicit terminal result", Retryable: true}
	}
	return *launch.Result, nil
}

func (a *NativeAdapter) Resume(ctx context.Context, req ResumeRequest) (LaunchResult, error) {
	if req.Ref.Empty() {
		return LaunchResult{}, invalidRequest("resume requires a source reference")
	}
	if a.config.ResumeArgs != nil {
		args := a.config.ResumeArgs(req.Ref, req.Argv)
		if len(args) == 0 {
			return LaunchResult{}, invalidRequest("native resume route returned empty argv")
		}
		return a.Launch(ctx, LaunchRequest{Argv: args, Cwd: req.Cwd, Context: req.Context, ExecutionContext: req.ExecutionContext, Timeout: req.Timeout, DiscoveryWindow: req.DiscoveryWindow})
	}
	// The same verified route that the resume capability is negotiated from.
	if len(req.Prompt) == 0 {
		return LaunchResult{}, invalidRequest("resume requires the next prompt")
	}
	base, err := steerBaseArgv(req.Argv, req.PromptDelivery, req.PromptArgs)
	if err != nil {
		return LaunchResult{}, capabilityError(CapabilityResume, err.Error())
	}
	argv, err := ContinuationArgv(a.Name(), base, req.PromptDelivery, req.Ref.OpaqueID)
	if err != nil {
		return LaunchResult{}, err
	}
	next := LaunchRequest{Cwd: req.Cwd, Context: req.Context, ExecutionContext: req.ExecutionContext, Timeout: req.Timeout, DiscoveryWindow: req.DiscoveryWindow, PromptDelivery: req.PromptDelivery}
	if next.Argv, next.PromptArgs, next.Stdin, err = attachPrompt(argv, req.PromptDelivery, req.Prompt); err != nil {
		return LaunchResult{}, err
	}
	return a.Launch(ctx, next)
}

// attachPrompt delivers prompt to a prompt-free argv the way delivery names:
// as trailing argv, or as native stdin.
func attachPrompt(argv []string, delivery string, prompt []byte) ([]string, int, []byte, error) {
	if delivery != PromptDeliveryArgv {
		return argv, 0, prompt, nil
	}
	if !utf8.Valid(prompt) || bytes.IndexByte(prompt, 0) >= 0 {
		return nil, 0, nil, invalidRequest("an argv prompt must be valid UTF-8 without NUL bytes")
	}
	args := 1
	if prompt[0] == '-' {
		argv = append(argv, "--")
		args = 2
	}
	return append(argv, string(prompt)), args, nil, nil
}

// Steer delivers one message to a session this adapter launched in this
// process. It never discovers a session from ambient native history.
func (a *NativeAdapter) Steer(ctx context.Context, req SteerRequest) (SteerResult, error) {
	if req.Ref.Empty() {
		return SteerResult{}, invalidRequest("steer requires a source reference")
	}
	if len(req.Message) == 0 || len(req.Message) > MaxSteerMessageBytes {
		return SteerResult{}, invalidRequest("steer message must be between 1 byte and 1 MiB")
	}
	record := a.recordFor(req.Ref)
	if record == nil {
		return SteerResult{}, capabilityError(CapabilitySteer, "native session is not owned by this process")
	}
	record.mu.Lock()
	live, terminal, sessionKnown, launch, sessionID := record.live, record.result != nil, record.sessionKnown, record.launch, record.ref.OpaqueID
	record.mu.Unlock()
	select {
	case <-record.done:
		terminal = true
	default:
	}
	if terminal {
		return SteerResult{}, &AdapterError{Code: ErrInvalidState, Message: "native session already reported its final result"}
	}
	if live != nil {
		sequence, err := live.send(req.Message)
		if err != nil {
			return SteerResult{}, err
		}
		return SteerResult{Delivery: SteerLiveInput, Session: a.session(record), InputSequence: sequence}, nil
	}
	route := steerRoutes[a.Name()]
	if route.resume == nil || !route.interruptible {
		return SteerResult{}, capabilityError(CapabilitySteer, firstNonEmpty(route.unavailable, "adapter has no verified steering route"))
	}
	if !req.AllowInterrupt {
		return SteerResult{}, capabilityError(CapabilitySteer, "this invocation can only be steered by interrupting and resuming the native session")
	}
	base, err := steerBaseArgv(launch.Argv, launch.PromptDelivery, launch.PromptArgs)
	if err != nil {
		return SteerResult{}, capabilityError(CapabilitySteer, err.Error())
	}
	if !sessionKnown {
		// Interrupting before the native session id is known would strand
		// the work: there would be nothing exact to resume.
		return SteerResult{}, &AdapterError{Code: ErrInvalidState, Message: "native session id has not been reported yet", Retryable: true}
	}
	argv, err := route.resume(base, sessionID, launch.PromptDelivery)
	if err != nil {
		return SteerResult{}, capabilityError(CapabilitySteer, err.Error())
	}
	next := launch
	// The interrupted process owns the review log. Avoid requesting debug
	// output for a closed sink on the replacement process.
	next.ReviewEvent, next.ReviewExit = nil, nil
	next.StartOnly = true
	if next.Argv, next.PromptArgs, next.Stdin, err = attachPrompt(argv, launch.PromptDelivery, req.Message); err != nil {
		return SteerResult{}, err
	}
	a.cancelRecord(record, "term", 5*time.Second)
	<-record.done
	next.replaces = record
	launched, err := a.Launch(ctx, next)
	if err != nil {
		record.mu.Lock()
		record.cancelled = false
		record.result = &Result{Success: false, State: StateFailed, Error: "steering interrupted the native session but its resume launch failed", ExitCode: record.exitCode, SessionRef: record.ref, Data: map[string]any{"diagnostic_code": "steer_resume_failed"}}
		record.mu.Unlock()
		return SteerResult{}, &AdapterError{Code: ErrExecutionFailed, Message: "steering interrupted the native session but its resume launch failed", Cause: err, Details: map[string]any{"diagnostic_code": "steer_resume_failed"}}
	}
	return SteerResult{Delivery: SteerInterruptResume, Session: launched.Session}, nil
}

func (a *NativeAdapter) Cancel(ctx context.Context, req CancelRequest) error {
	if req.Ref.Empty() {
		return invalidRequest("cancel requires a source reference")
	}
	if record := a.recordFor(req.Ref); record != nil {
		select {
		case <-record.done:
			return nil
		default:
		}
		a.cancelRecord(record, req.Signal, req.Grace)
		<-record.done
		return nil
	}
	if a.config.CancelArgs == nil {
		return capabilityError(CapabilityCancel, "native cancellation route is not verified")
	}
	_, err := a.runOneShot(ctx, a.config.CancelArgs(req.Ref, req.Signal), req.Ref)
	return err
}

func (a *NativeAdapter) runOneShot(ctx context.Context, argv []string, ref SourceRef) (LaunchResult, error) {
	if len(argv) == 0 || argv[0] == "" {
		return LaunchResult{}, invalidRequest("native command route returned empty argv")
	}
	return a.Launch(ctx, LaunchRequest{Argv: argv, DiscoveryWindow: 250 * time.Millisecond, StartOnly: false, hardContextDeadline: a.config.HardOneShotDeadline})
}

func isTerminal(state State) bool {
	return state == StateCompleted || state == StateFailed || state == StateCancelled || state == StateOrphaned
}

func waitPoll(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return &AdapterError{Code: ErrTimeout, Message: "bounded poll cancelled", Retryable: true, Cause: ctx.Err()}
	case <-t.C:
		return nil
	}
}

func pollDelay(options PollOptions, attempt int) time.Duration {
	options = options.normalized()
	delay := options.Interval
	for i := 0; i < attempt && delay < options.MaxInterval; i++ {
		if delay > options.MaxInterval/2 {
			delay = options.MaxInterval
			break
		}
		delay *= 2
	}
	if delay > options.MaxInterval {
		return options.MaxInterval
	}
	return delay
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.n <= 0 {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.ErrShortWrite
	}
	truncated := len(p) > w.n
	chunk := p
	if truncated {
		chunk = p[:w.n]
	}
	n, err := w.w.Write(chunk)
	w.n -= n
	if err != nil {
		return n, err
	}
	if truncated {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return boundedString(line, 256)
		}
	}
	return ""
}

func cloneInt(in *int) *int {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

// decodeLine is shared by the native parsers. Non-JSON lines are represented
// as a bounded diagnostic only; they are never stored as a transcript.
func decodeLine(line []byte) (map[string]any, bool) {
	var value map[string]any
	dec := json.NewDecoder(bytes.NewReader(line))
	if err := dec.Decode(&value); err != nil || value == nil {
		return nil, false
	}
	return value, true
}
