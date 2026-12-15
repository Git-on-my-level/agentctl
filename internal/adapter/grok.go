package adapter

import (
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
	return newNativeAdapter(nativeConfig{Manifest: manifest, Binary: "grok", Parser: grokParser{}, WholeStdout: true, LaunchKind: "grok_session"})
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

// Grok 1.0.112 pretty-prints its result. Keep top-level values intact so
// a nested tool result can never become a terminal frame. Hook notices
// remain line-oriented, and older compact JSON frames still work.
func (p *processRecord) ingestGrokDocument(document []byte) {
	for len(document) > 0 {
		document = bytes.TrimLeft(document, " \r\n\t")
		if len(document) == 0 {
			return
		}
		if document[0] != '{' && document[0] != '[' {
			line, rest, _ := bytes.Cut(document, []byte("\n"))
			p.ingest(line, false)
			document = rest
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(document))
		var frame json.RawMessage
		if err := dec.Decode(&frame); err != nil {
			// Never resynchronize inside a broken or incomplete object.
			return
		}
		p.ingest(frame, false)
		document = document[dec.InputOffset():]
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
