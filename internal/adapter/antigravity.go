package adapter

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
)

const antigravityFormat = "antigravity-stream-json"

func NewAntigravity() Adapter {
	return newNativeAdapter(nativeConfig{
		Manifest: antigravityManifest(), Binary: "agy", Parser: &antigravityParser{},
		LaunchKind: "antigravity_conversation",
	})
}

func antigravityManifest() Manifest {
	content := resultContentDecl(CapabilitySupported, "result")
	content.Constraints["required_output_mode"] = "stream-json"
	content.Constraints["required_argv"] = map[string]any{"flag": "--output-format", "kind": "value", "value": "stream-json"}
	m := baseManifest("antigravity", "0.1.0", "antigravity_conversation", antigravityFormat, []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported),
		sameProcessDecl(CapabilityAttach, CapabilityDegraded), sameProcessDecl(CapabilitySnapshot, CapabilityDegraded),
		sameProcessDecl(CapabilityEvents, CapabilitySupported), sameProcessDecl(CapabilityResult, CapabilitySupported),
		content, liveOwnerDecl(CapabilityCancel, CapabilitySupported), capDecl(CapabilityContextInjection, CapabilityDegraded),
	})
	m.ExecutableDiscovery = []ExecutableRule{
		{Kind: "path_lookup", Value: "agy", Required: true},
		{Kind: "home_relative", Value: ".local/bin/agy"},
	}
	m.StructuredOutput.DiscoveryKeys = []string{"conversation_id"}
	m.StructuredOutput.TerminalKeys = []string{"result"}
	return m
}

func AntigravityHomeLauncher(home string) string {
	return filepath.Join(home, ".local", "bin", "agy")
}

func resolveAntigravityExecutable(executable string) string {
	if executable != "agy" {
		return executable
	}
	if path, err := exec.LookPath(executable); err == nil {
		return path
	}
	if home, err := os.UserHomeDir(); err == nil {
		if path, err := exec.LookPath(AntigravityHomeLauncher(home)); err == nil {
			return path
		}
	}
	return executable
}

type antigravityInvocation struct {
	stream       bool
	conversation string
}

// Consume native option values so a prompt or a settings argument cannot
// masquerade as a flag establishing headless or streaming mode.
func parseAntigravityInvocation(argv []string) (antigravityInvocation, bool) {
	if len(argv) < 2 {
		return antigravityInvocation{}, false
	}
	values := map[string]string{}
	for i := 1; i < len(argv); i++ {
		flag, value, inline := strings.Cut(argv[i], "=")
		switch flag {
		case "-p", "--prompt":
			flag = "--print"
		case "-r", "--resume":
			flag = "--conversation"
		case "-c":
			flag = "--continue"
		}
		switch flag {
		case "--continue", "--disable-slash-commands", "--dangerously-skip-permissions", "--sandbox", "--new-project", "--remote-agent", "--remote-control":
			if inline {
				return antigravityInvocation{}, false
			}
			value = "true"
		case "--input-format", "--output-format", "--conversation", "--print", "--model", "--effort", "--mode",
			"--add-dir", "--agent", "--json-schema", "--log-file", "--print-timeout", "--project", "--settings":
			if !inline {
				i++
				if i == len(argv) {
					return antigravityInvocation{}, false
				}
				value = argv[i]
			}
			if value == "" {
				return antigravityInvocation{}, false
			}
		default:
			return antigravityInvocation{}, false
		}
		if values[flag] != "" && flag != "--add-dir" {
			return antigravityInvocation{}, false
		}
		values[flag] = value
	}
	stream := values["--input-format"] == "stream-json"
	print := values["--print"] != ""
	conversation := values["--conversation"]
	if values["--output-format"] != "stream-json" || stream == print ||
		(!stream && values["--input-format"] != "" && values["--input-format"] != "text") ||
		(conversation != "" && (values["--continue"] != "" || !antigravityConversationID.MatchString(conversation))) {
		return antigravityInvocation{}, false
	}
	return antigravityInvocation{stream: stream, conversation: conversation}, true
}

func validateAntigravityPrompt(argv []string, delivery string, promptBytes int) error {
	mode, ok := parseAntigravityInvocation(argv)
	if !ok {
		return invalidRequest("Antigravity requires --output-format stream-json and either -p <prompt> or --input-format stream-json")
	}
	if mode.stream && (delivery != PromptDeliveryStream || promptBytes == 0) {
		return invalidRequest("Antigravity streaming input requires a nonempty agentctl-managed stream prompt")
	}
	if !mode.stream && (delivery == PromptDeliveryStdin || delivery == PromptDeliveryStream) {
		return invalidRequest("Antigravity print mode takes its prompt from argv")
	}
	return nil
}

type antigravityStreamJSON struct{}

func antigravityLiveProtocol(argv []string) (liveProtocol, bool) {
	mode, ok := parseAntigravityInvocation(argv)
	if !ok || !mode.stream {
		return nil, false
	}
	return antigravityStreamJSON{}, true
}

func (antigravityStreamJSON) EncodeUserMessage(message []byte) ([]byte, error) {
	if !utf8.Valid(message) {
		return nil, invalidRequest("message must be valid UTF-8")
	}
	line, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": string(message)}})
	return append(line, '\n'), err
}

func (antigravityStreamJSON) Acknowledges(line []byte) bool {
	// The parser verifies the conversation and step index before ingest
	// calls this method, excluding history replay and duplicate updates.
	var frame antigravityFrame
	return json.Unmarshal(line, &frame) == nil && frame.Event == "step_update" &&
		frame.Step != nil && frame.Step.Type == "user_input" && frame.Step.State == "DONE"
}

func antigravityResumeArgv(base []string, sessionID, delivery string) ([]string, error) {
	mode, ok := parseAntigravityInvocation(base)
	if !ok || !mode.stream || delivery != PromptDeliveryStream {
		return nil, invalidRequest("Antigravity continuation requires the original managed stream invocation")
	}
	if argvHasFlag(base, "--continue", "-c", "--new-project") {
		return nil, invalidRequest("Antigravity continuation requires an exact conversation and cannot use --continue or --new-project")
	}
	base = withoutSessionSelection(base, "--conversation", "--resume", "-r")
	return append(base, "--conversation", sessionID), nil
}

var antigravityConversationID = regexp.MustCompile(`(?i)^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

type antigravityFrame struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Step           *struct {
		ConversationID string `json:"conversation_id"`
		Index          *int   `json:"step_index"`
		Type           string `json:"step_type"`
		State          string `json:"state"`
		TextDelta      string `json:"text_delta"`
	} `json:"step_update"`
	Result *struct {
		ConversationID string         `json:"conversation_id"`
		Status         string         `json:"status"`
		Response       string         `json:"response"`
		Error          string         `json:"error"`
		Usage          map[string]any `json:"usage"`
	} `json:"result"`
}

// One parser belongs to one process. Keep only a bounded answer candidate
// for the most recent assistant response step of the current turn.
type antigravityParser struct {
	sessionID       string
	userStep        *int
	answerStep      *int
	answer          strings.Builder
	answerTruncated bool
	fallbackInvalid bool
}

func (*antigravityParser) Name() string { return antigravityFormat }

func (p *antigravityParser) Parse(line []byte, stderr bool) parsedObservation {
	if stderr {
		return parsedObservation{}
	}
	var frame antigravityFrame
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	// Unmarshal requires one complete JSON record; use the decoder for
	// exact numeric usage without rounding through float64.
	if !json.Valid(line) || decoder.Decode(&frame) != nil {
		p.fallbackInvalid = true
		return parsedObservation{}
	}
	session := frame.ConversationID
	switch frame.Event {
	case "step_update":
		if frame.Step == nil {
			p.fallbackInvalid = true
			return parsedObservation{}
		}
		session = frame.Step.ConversationID
	case "result":
		if frame.Result == nil || frame.Result.Status == "" {
			return parsedObservation{}
		}
		session = frame.Result.ConversationID
	case "init":
	default:
		return parsedObservation{}
	}
	if !antigravityConversationID.MatchString(session) ||
		frame.ConversationID != "" && frame.ConversationID != session ||
		p.sessionID != "" && session != p.sessionID {
		return parsedObservation{}
	}
	p.sessionID = session
	obs := parsedObservation{SessionID: session, Kind: "progress", State: StateRunning, Liveness: LivenessAlive}
	switch frame.Event {
	case "init":
		obs.SourceState = "antigravity.init"
	case "step_update":
		step := frame.Step
		if step.Index == nil || *step.Index < 0 {
			return parsedObservation{}
		}
		switch step.Type {
		case "user_input":
			if step.State != "DONE" || p.userStep != nil && *step.Index <= *p.userStep {
				return parsedObservation{}
			}
			p.userStep = step.Index
			p.answerStep = nil
			p.resetAnswer()
			p.fallbackInvalid = false
			obs.SourceState = "antigravity.user_input"
		case "agent_response":
			if step.State != "ACTIVE" && step.State != "DONE" ||
				p.userStep != nil && *step.Index <= *p.userStep ||
				p.answerStep != nil && *step.Index < *p.answerStep {
				return parsedObservation{}
			}
			if p.answerStep == nil || *step.Index > *p.answerStep {
				p.answerStep = step.Index
				p.resetAnswer()
			}
			if !p.answerTruncated {
				remaining := (1 << 20) - p.answer.Len()
				prefix := ""
				if remaining > 0 {
					prefix = boundedUTF8Exact(step.TextDelta, remaining)
				}
				p.answer.WriteString(prefix)
				p.answerTruncated = len(prefix) < len(step.TextDelta)
			}
			obs.SourceState = "antigravity.assistant"
		case "tool":
			obs.SourceState = "antigravity.tool"
		default:
			return parsedObservation{}
		}
	case "result":
		return p.terminal(frame, obs)
	}
	return obs
}

func (p *antigravityParser) resetAnswer() {
	p.answer.Reset()
	p.answerTruncated = false
}

func (p *antigravityParser) terminal(frame antigravityFrame, obs parsedObservation) parsedObservation {
	result := frame.Result
	obs.Kind, obs.SourceState, obs.Terminal = "terminal", "antigravity.result", true
	obs.TokenUsage = antigravityTokenUsage(result.Usage)
	obs.Liveness = LivenessUnknown
	defer p.resetAnswer()
	if result.Status != "SUCCESS" {
		obs.State = StateFailed
		obs.Data = map[string]any{"failure_structured": true}
		obs.Error = "Antigravity reported a failed turn"
		// Error text may contain secrets or tool output. Keep only a fixed
		// classifier message when it supplies actionable evidence.
		if cause := diagnostic.FromStderrLine([]byte(result.Error), "antigravity"); cause != nil && cause.Message() != "" {
			obs.Error = cause.Message()
		}
		return obs
	}
	answer := result.Response
	obs.ContentSource = "assistant_terminal_result"
	if strings.TrimSpace(answer) == "" && !p.fallbackInvalid {
		answer = p.answer.String()
		obs.ContentTruncated = p.answerTruncated
		obs.ContentSource = "assistant_message_fallback"
	}
	if strings.TrimSpace(answer) == "" {
		obs.State = StateFailed
		obs.Error = "Antigravity completed without an assistant answer"
		obs.Data = map[string]any{"diagnostic_code": "empty_terminal_result", "failure_structured": true}
		return obs
	}
	obs.State, obs.Success = StateCompleted, true
	obs.Content = boundedUTF8Exact(answer, 1<<20)
	obs.ContentType = "text/plain"
	obs.ContentTruncated = obs.ContentTruncated || len(obs.Content) < len(answer)
	return obs
}

func antigravityTokenUsage(raw map[string]any) *TokenUsage {
	var usage TokenUsage
	fields := map[string]*int64{
		"input_tokens": &usage.Input, "output_tokens": &usage.Output,
		"thinking_tokens": &usage.Reasoning, "cache_read_tokens": &usage.CacheRead,
	}
	observed := false
	for key, dest := range fields {
		if count, ok := opencodeNonnegativeInt(raw[key]); ok {
			*dest = addTokenCounts(0, count, &usage.Saturated)
			observed = true
		}
	}
	if !observed {
		return nil
	}
	return &usage
}
