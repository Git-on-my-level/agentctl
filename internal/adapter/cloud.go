package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
)

// Codex 0.175 removed `codex cloud exec`. `codex exec --cloud --json` streams
// JSONL until the cloud turn ends: thread.started names the cloud thread and
// turn.completed or turn.failed ends it.
var codexCloudThreadID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// cloudLifecycleLineLimit bounds one retained JSONL lifecycle record.
// Dropping lifecycle evidence precludes both success and incomplete-turn recovery.
const cloudLifecycleLineLimit = 64 << 10

// cloudAnswerLineLimit bounds the one JSONL line buffered to read the final
// agent_message; longer lines are skipped without being held. The answer
// itself is cut to cloudAnswerLimit, the result-content bound.
const (
	cloudAnswerLineLimit = 4 << 20
	cloudAnswerLimit     = 1 << 20
)

func NewCodexCloud() Adapter {
	return newCloudAdapter("codex-cloud", "codex")
}

func newCloudAdapter(name, binary string) Adapter {
	// The final agent_message of the turn is the answer, as for local codex.
	resultContent := resultContentDecl(CapabilitySupported, "agent_message")
	resultContent.Constraints["required_output_mode"] = "json"
	resultContent.Constraints["required_argv"] = map[string]any{"flag": "--json", "kind": "presence"}
	m := baseManifest(name, "0.3.0", name+"_session", "cloud-receipt", []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported), sameProcessDecl(CapabilitySnapshot, CapabilityDegraded),
		sameProcessDecl(CapabilityEvents, CapabilitySupported), sameProcessDecl(CapabilityResult, CapabilitySupported), resultContent,
	})
	m.Placement = PlacementCloud
	m.ExecutableDiscovery[0].Value = binary
	m.ProbeActions = []ProbeAction{} // Executable discovery suffices. Plans never start the cloud CLI.
	m.StructuredOutput.DiscoveryKeys = []string{"session_id"}
	m.StructuredOutput.TerminalKeys = []string{"cloud_turn"}
	return &cloudAdapter{NativeAdapter: newNativeAdapter(nativeConfig{
		Manifest: m, Binary: binary, LaunchKind: name + "_session",
		Parser: cloudReceiptParser{id: codexCloudThreadID}, WholeStdout: true,
	})}
}

type cloudAdapter struct{ *NativeAdapter }

func (a *cloudAdapter) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	if a.Name() == "codex-cloud" && !codexCloudArgv(req.Argv) {
		return LaunchResult{}, invalidRequest("codex-cloud requires exec --cloud or exec resume --cloud")
	}
	return a.NativeAdapter.Launch(ctx, req)
}

// codexCloudArgv accepts a first turn (`exec --cloud`) or a follow-up turn on
// the same cloud thread (`exec resume --cloud`).
func codexCloudArgv(argv []string) bool {
	switch {
	case len(argv) >= 3 && argv[1] == "exec" && argv[2] == "--cloud":
		return true
	case len(argv) >= 4 && argv[1] == "exec" && argv[2] == "resume" && argv[3] == "--cloud":
		return true
	}
	return false
}

// codexCloudResumeArgv continues a recorded cloud thread with
// `codex exec resume --cloud`. Codex 0.176+ refuses --env and -m on resume:
// the thread keeps its saved environment and model. The prompt arrives on
// stdin, as for the first turn.
func codexCloudResumeArgv(base []string, sessionID, delivery string) ([]string, error) {
	if delivery != PromptDeliveryStdin {
		return nil, fmt.Errorf("codex-cloud resume requires stdin prompt delivery")
	}
	if !codexCloudArgv(base) || !argvHasFlag(base, "--json") {
		return nil, fmt.Errorf("codex-cloud resume requires exec --cloud --json")
	}
	return []string{base[0], "exec", "resume", "--cloud", "--skip-git-repo-check", "--json", sessionID, "-"}, nil
}

// Apply only after both pipes have drained and auth evidence has been checked.
// Stderr can explain a missing completion, never establish a thread receipt.
func applyCodexCloudStderr(result *Result, stderr *diagnostic.Stderr) {
	switch result.Data["diagnostic_code"] {
	case "cloud_receipt_missing", "cloud_turn_incomplete":
		switch stderr.Code {
		case "stream_disconnected":
			result.Error = diagnostic.CodexCloudDisconnectMessage
		case "cloud_turn_active":
			result.Error = stderr.Message()
		default:
			return
		}
		result.Data["diagnostic_code"] = stderr.Code
	}
}

type cloudReceiptParser struct{ id *regexp.Regexp }

func (p cloudReceiptParser) Name() string { return "cloud-receipt" }

// IsCodexCloudThreadID reports whether id is a Codex Cloud thread ID from
// `codex exec --cloud`, as opposed to a legacy `codex cloud exec` task ID.
func IsCodexCloudThreadID(id string) bool { return codexCloudThreadID.MatchString(id) }

type cloudEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Error    any    `json:"error"`
}

// Parse reads the retained lifecycle lines of one `codex exec --cloud --json`
// run. The receipt keeps the cloud thread ID even when the turn failed, so the
// caller can find work the cloud may still hold.
func (p cloudReceiptParser) Parse(document []byte, stderr bool) parsedObservation {
	if stderr {
		return parsedObservation{}
	}
	return p.parseSubmission(bytes.NewReader(document), len(document)+1)
}

// parseStream reads the retained lifecycle lines and attaches the turn's last
// agent_message as the answer of a completed turn only.
func (p cloudReceiptParser) parseStream(stream cloudStream) parsedObservation {
	document := stream.lifecycle
	data := map[string]any{"terminal_source_state": "cloud_turn"}
	id, completed, failure := stream.codexThreadID, false, ""
	for line := range bytes.SplitSeq(document, []byte("\n")) {
		var event cloudEvent
		if json.Unmarshal(bytes.TrimSpace(line), &event) != nil {
			continue
		}
		switch event.Type {
		case "thread.started":
			if id == "" && p.id.MatchString(event.ThreadID) {
				id = event.ThreadID
			}
		case "turn.started":
			// Never attach this turn's answer to a previous turn's completion.
			completed, failure = false, ""
		case "turn.completed":
			// The last lifecycle outcome wins: a retried error can precede turn.completed.
			completed, failure = true, ""
		case "turn.failed", "error":
			message, _ := codexErrorParts(event.Error)
			completed, failure = false, firstNonEmpty(message, strings.TrimSpace(event.Message), "cloud turn failed")
		}
	}
	if id != "" {
		data["session_id"] = id
	}
	if failure != "" && diagnostic.AuthenticationRequired(failure) {
		// An expired or revoked login fails before or during the turn,
		// often before thread.started. The launcher's scoped sign-in
		// command joins the result when the process finishes.
		data["diagnostic_code"] = CodexCloudAuthRequired
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "codex-cloud needs a fresh ChatGPT login for this launcher's account", Data: data}
	}
	if stream.lifecycleDropped {
		// A missing record could itself be a completion or failure. Only
		// an intact stream ending before completion qualifies for resume.
		data["diagnostic_code"] = "cloud_lifecycle_dropped"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cloud launcher lifecycle evidence was lost", Data: data}
	}
	if id == "" {
		data["diagnostic_code"] = "cloud_receipt_missing"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cloud launcher returned no recognized cloud thread", Data: data}
	}
	switch {
	case failure != "":
		data["diagnostic_code"] = "cloud_turn_failed"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: boundedString(strings.TrimSpace(failure), 1024), Data: data}
	case !completed || stream.answerPending:
		data["diagnostic_code"] = "cloud_turn_incomplete"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cloud launcher exited before the cloud turn completed", Data: data}
	}
	obs := parsedObservation{Kind: "result", Terminal: true, Success: true, State: StateCompleted, Data: data}
	if stream.answer != "" {
		obs.Content, obs.ContentType, obs.ContentSource, obs.ContentTruncated = stream.answer, "text/plain", "assistant", stream.answerTruncated
	}
	return obs
}

// cloudStream is what one `codex exec --cloud --json` run leaves behind: its
// lifecycle lines and the last agent_message of the last turn.
type cloudStream struct {
	lifecycle        []byte
	codexThreadID    string // the first valid receipt survives lifecycle retention limits
	lifecycleDropped bool
	answerPending    bool // an agent_message still needs a subsequent turn.completed
	answer           string
	answerTruncated  bool
}

// readCloudStream drains the whole stream so the CLI never blocks on a full
// pipe. It keeps lifecycle lines up to limit bytes and the text of the latest
// agent_message, replacing any earlier one. Other item lines can carry command
// output of any size and are dropped as they are read, so memory stays bounded
// by one line of at most cloudAnswerLineLimit bytes.
func readCloudStream(r io.Reader, limit int) cloudStream {
	return readCloudStreamObserved(r, limit, nil)
}

// readCloudStreamObserved is readCloudStream that also hands each kept
// lifecycle line to observe as it arrives.
func readCloudStreamObserved(r io.Reader, limit int, observe func([]byte)) cloudStream {
	reader := bufio.NewReaderSize(r, cloudLifecycleLineLimit)
	var stream cloudStream
	var kept bytes.Buffer
	var line []byte
	var large *cloudEventShape
	for {
		// ReadLine hides a read error returned with a final fragment. Only
		// EOF is evidence that we drained the launcher normally.
		chunk, err := reader.ReadSlice('\n')
		partial := err == bufio.ErrBufferFull
		if err == nil {
			chunk = bytes.TrimSuffix(chunk[:len(chunk)-1], []byte("\r"))
		}
		if large == nil && len(line)+len(chunk) <= cloudAnswerLineLimit {
			line = append(line, chunk...)
		} else {
			if large == nil {
				large = &cloudEventShape{}
				large.feed(line)
				line = line[:0]
			}
			large.feed(chunk)
		}
		if !partial {
			if large != nil {
				stream.observeOversized(large.data)
				large = nil
			} else if len(line) > 0 {
				if stream.observe(line, &kept, limit) && observe != nil {
					observe(line)
				}
				line = line[:0]
			}
		}
		if err != nil && !partial {
			if err != io.EOF {
				stream.lifecycleDropped = true
			}
			stream.lifecycle = kept.Bytes()
			return stream
		}
	}
}

// Keep a bounded JSON skeleton for oversized events. Replace long strings
// with empty strings, honoring escaped quotes across read boundaries. This
// lets encoding/json determine the actual event and item types even when
// their keys follow megabytes of command output. An incomplete skeleton or
// too much structure is never evidence for skipping a possible failure.
type cloudEventShape struct {
	data                      []byte
	start                     int
	quoted, escaped, dropping bool
}

func (s *cloudEventShape) feed(chunk []byte) {
	for _, c := range chunk {
		if len(s.data) >= cloudLifecycleLineLimit {
			return
		}
		if !s.quoted {
			s.data = append(s.data, c)
			if c == '"' {
				s.start, s.quoted = len(s.data), true
			}
			continue
		}
		if s.escaped {
			s.escaped = false
		} else if c == '\\' {
			s.escaped = true
		} else if c == '"' {
			s.quoted, s.dropping = false, false
		}
		if !s.dropping {
			s.data = append(s.data, c)
			if s.quoted && len(s.data)-s.start > 256 {
				s.data, s.dropping = s.data[:s.start], true
			}
		}
	}
}

func (s *cloudStream) rememberCodexThread(line []byte) {
	if s.codexThreadID != "" {
		return
	}
	var receipt struct {
		ThreadID string `json:"thread_id"`
	}
	if json.Unmarshal(line, &receipt) == nil && IsCodexCloudThreadID(receipt.ThreadID) {
		s.codexThreadID = receipt.ThreadID
	}
}

func (s *cloudStream) observeOversized(shape []byte) {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
		} `json:"item"`
	}
	if len(shape) >= cloudLifecycleLineLimit || json.Unmarshal(shape, &event) != nil {
		s.lifecycleDropped = true
		return
	}
	switch event.Type {
	case "thread.started":
		s.rememberCodexThread(shape)
		s.lifecycleDropped = true
	case "item.started", "item.updated":
		// Command output never supplies a terminal event or final answer.
	case "item.completed":
		switch event.Item.Type {
		case "":
			s.lifecycleDropped = true
		case "agent_message":
			// An oversized final answer invalidates earlier drafts.
			s.answer, s.answerTruncated, s.answerPending = "", false, true
		}
	default:
		s.lifecycleDropped = true
	}
}

// observe records one line and reports whether it was kept as lifecycle.
func (s *cloudStream) observe(line []byte, kept *bytes.Buffer, limit int) bool {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
	}
	if json.Unmarshal(line, &event) != nil {
		if len(line) > cloudLifecycleLineLimit {
			s.lifecycleDropped = true
		}
		return false
	}
	switch event.Type {
	case "thread.started":
		s.rememberCodexThread(line)
	case "turn.started":
		// An answer belongs to the turn that produced it.
		s.answer, s.answerTruncated = "", false
	case "turn.completed":
		s.answerPending = false
	case "item.completed":
		if event.Item.Type == "agent_message" {
			s.answerPending = true
			s.answer, s.answerTruncated = boundedCloudAnswer(event.Item.Text, cloudAnswerLimit)
		}
		return false
	}
	switch event.Type {
	case "thread.started", "turn.started", "turn.completed", "turn.failed", "error":
		if len(line) <= cloudLifecycleLineLimit && kept.Len()+len(line)+1 <= limit {
			kept.Write(line)
			kept.WriteByte('\n')
			return true
		}
		// A skipped start or failure can invalidate an earlier completion.
		s.lifecycleDropped = true
	}
	return false
}

// boundedCloudAnswer preserves exact text (including surrounding whitespace and
// trailing newlines) up to limit bytes on a UTF-8 rune boundary, reporting
// truncated only when bytes were actually dropped.
func boundedCloudAnswer(text string, limit int) (string, bool) {
	if limit <= 0 || len(text) <= limit {
		return text, false
	}
	cut := limit
	for cut > 0 && (text[cut]&0xc0) == 0x80 {
		cut--
	}
	return text[:cut], true
}
