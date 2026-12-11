package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"
)

// Codex 0.175 removed `codex cloud exec`. `codex exec --cloud --json` streams
// JSONL until the cloud turn ends: thread.started names the cloud thread and
// turn.completed or turn.failed ends it.
var codexCloudThreadID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// cloudLifecycleLineLimit bounds one retained JSONL line. Lifecycle events are
// small; longer lines carry item output and are skipped.
const cloudLifecycleLineLimit = 64 << 10

func NewCodexCloud() Adapter {
	return newCloudAdapter("codex-cloud", "codex")
}

func newCloudAdapter(name, binary string) Adapter {
	m := baseManifest(name, "0.2.0", name+"_session", "cloud-receipt", []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported), sameProcessDecl(CapabilitySnapshot, CapabilityDegraded),
		sameProcessDecl(CapabilityEvents, CapabilitySupported), sameProcessDecl(CapabilityResult, CapabilitySupported),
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
	if a.Name() == "codex-cloud" && (len(req.Argv) < 3 || req.Argv[1] != "exec" || req.Argv[2] != "--cloud") {
		return LaunchResult{}, invalidRequest("codex-cloud requires exec --cloud")
	}
	return a.NativeAdapter.Launch(ctx, req)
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
	data := map[string]any{"terminal_source_state": "cloud_turn"}
	id, completed, failure := "", false, ""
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
		// The last lifecycle outcome wins: a retried error can precede turn.completed.
		case "turn.completed":
			completed, failure = true, ""
		case "turn.failed", "error":
			message, _ := codexErrorParts(event.Error)
			completed, failure = false, firstNonEmpty(message, strings.TrimSpace(event.Message), "cloud turn failed")
		}
	}
	if id == "" {
		data["diagnostic_code"] = "cloud_receipt_missing"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cloud launcher returned no recognized cloud thread", Data: data}
	}
	data["session_id"] = id
	switch {
	case failure != "":
		data["diagnostic_code"] = "cloud_turn_failed"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: boundedString(strings.TrimSpace(failure), 1024), Data: data}
	case !completed:
		data["diagnostic_code"] = "cloud_turn_incomplete"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cloud launcher exited before the cloud turn completed", Data: data}
	}
	return parsedObservation{Kind: "result", Terminal: true, Success: true, State: StateCompleted, Data: data}
}

// readCloudLifecycle drains the whole stream so the CLI never blocks on a full
// pipe, and keeps only lifecycle lines up to limit bytes. Item lines can carry
// command output of any size; the receipt never needs them.
func readCloudLifecycle(r io.Reader, limit int) []byte {
	reader := bufio.NewReaderSize(r, cloudLifecycleLineLimit)
	var kept bytes.Buffer
	for {
		line, partial, err := reader.ReadLine()
		if !partial && len(line) > 0 && cloudLifecycleLine(line) && kept.Len()+len(line)+1 <= limit {
			kept.Write(line)
			kept.WriteByte('\n')
		}
		for partial && err == nil {
			_, partial, err = reader.ReadLine()
		}
		if err != nil {
			return kept.Bytes()
		}
	}
}

func cloudLifecycleLine(line []byte) bool {
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &event) != nil {
		return false
	}
	switch event.Type {
	case "thread.started", "turn.started", "turn.completed", "turn.failed", "error":
		return true
	}
	return false
}
