package adapter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
)

func NewGrok() Adapter {
	content := resultContentDecl(CapabilitySupported, "result")
	content.Constraints["required_output_mode"] = "json"
	content.Constraints["required_argv"] = map[string]any{"flag": "--output-format", "kind": "value", "value": "json"}
	manifest := baseManifest("grok", "0.1.0", "grok_session", "grok-json", []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported), sameProcessDecl(CapabilityAttach, CapabilityDegraded),
		sameProcessDecl(CapabilitySnapshot, CapabilityDegraded), sameProcessDecl(CapabilityEvents, CapabilitySupported),
		sameProcessDecl(CapabilityResult, CapabilitySupported), content, liveOwnerDecl(CapabilityCancel, CapabilitySupported),
		capDecl(CapabilityContextInjection, CapabilityDegraded),
	})
	return newNativeAdapter(nativeConfig{Manifest: manifest, Binary: "grok", Parser: grokParser{}, LaunchKind: "grok_session"})
}

// maxGrokArgBytes keeps the argv-delivered prompt under Linux's 128 KiB
// single-argument limit (MAX_ARG_STRLEN) so the real launch cannot fail with
// E2BIG after preflight and plan have accepted it. Grok's --prompt-file would
// need a temp file whose lifecycle agentctl does not own across resume.
const maxGrokArgBytes = 100 << 10

func validateGrokPrompt(argv []string) error {
	for _, arg := range argv {
		if len(arg) > maxGrokArgBytes {
			return &AdapterError{Code: ErrUsage, Message: fmt.Sprintf("grok takes its prompt as a command-line argument, limited to %d KiB", maxGrokArgBytes>>10), Details: map[string]any{"diagnostic_code": "grok_prompt_too_large"}}
		}
	}
	return nil
}

func grokResumeArgv(base []string, sessionID, delivery string) ([]string, error) {
	if delivery != PromptDeliveryArgv || len(base) < 2 || base[len(base)-1] != "-p" ||
		argvHasFlag(base, "--continue", "-c", "--session-id", "-s", "--fork-session", "--prompt-file") {
		return nil, fmt.Errorf("grok resume requires a single managed -p prompt and an exact session")
	}
	if strings.HasPrefix(sessionID, "-") || strings.ContainsAny(sessionID, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid grok session id")
	}
	base = withoutSessionSelection(base[:len(base)-1], "-r", "--resume")
	return append(base, "-r", sessionID, "-p"), nil
}

// Grok 1.0.112 pretty-prints JSON amid line-oriented hook notices.
// Track nesting across scanner reads so each byte is examined once and
// nested results never become independent frames. The scanner bounds each
// frame, while ingest applies the cumulative progress budget.
func splitGrokFrames() bufio.SplitFunc {
	var scanned, depth int
	var quoted, escaped bool
	return func(data []byte, atEOF bool) (int, []byte, error) {
		if scanned == 0 {
			body := bytes.TrimLeft(data, " \t\r\n")
			if len(body) == 0 {
				return len(data), nil, nil
			}
			if body[0] != '{' && body[0] != '[' {
				return bufio.ScanLines(data, atEOF)
			}
			scanned = len(data) - len(body)
		}
		for ; scanned < len(data); scanned++ {
			c := data[scanned]
			switch {
			case escaped:
				escaped = false
			case quoted && c == '\\':
				escaped = true
			case c == '"':
				quoted = !quoted
			case quoted:
				continue
			case c == '{' || c == '[':
				depth++
			case c == '}' || c == ']':
				depth--
				if depth == 0 {
					end := scanned + 1
					scanned = 0
					if !json.Valid(data[:end]) {
						return 0, nil, bufio.ErrFinalToken
					}
					return end, data[:end], nil
				}
			}
		}
		return 0, nil, nil
	}
}

type grokParser struct{}

func (grokParser) Name() string { return "grok-json" }

func (grokParser) Parse(line []byte, stderr bool) parsedObservation {
	// Grok can prefix JSON with hook warnings. Neither warnings nor stream
	// messages (including tool results) are evidence of a finished turn.
	obs := parsedObservation{Kind: "health", State: StateRunning, Liveness: LivenessAlive, SourceState: "grok.notice"}
	value, ok := decodeLine(line)
	if stderr || !ok {
		return obs
	}
	typ := firstString(value, "type")
	obs.SessionID = firstString(value, "session_id", "sessionId")
	obs.Data = map[string]any{"family": "grok"}
	if typ != "result" && typ != "error" {
		obs.Kind, obs.SourceState = "progress", "grok.event"
		return obs
	}
	obs.Kind, obs.SourceState, obs.Terminal, obs.Liveness = "terminal", "grok."+typ, true, LivenessExited
	failed, _ := boolValue(value, "is_error", "error")
	subtype := firstString(value, "subtype")
	result := firstString(value, "result", "text")
	if typ == "error" || failed || errorText(value) != "" || (subtype != "" && subtype != "success") {
		obs.State = StateFailed
		obs.Data["failure_structured"] = true
		// Classify the provider envelope, but never retain raw failure text
		// (it can include the prompt, credentials or request identifiers).
		obs.Error = diagnostic.FromStderrLine(line, "grok").Message()
		return obs
	}
	if strings.TrimSpace(result) == "" {
		obs.State, obs.Error = StateFailed, "grok returned no answer"
		obs.Data["diagnostic_code"] = "empty_terminal_result"
		return obs
	}
	obs.State, obs.Success = StateCompleted, true
	obs.Summary, obs.Content = boundedString(result, 2048), boundedUTF8Exact(result, 1<<20)
	obs.ContentType, obs.ContentSource = "text/plain", "terminal_result"
	obs.ContentTruncated = len(result) > len(obs.Content)
	return obs
}
