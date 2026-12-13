package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
)

// CursorCloudAuthRequired is the cursor-cloud auth diagnostic.
const CursorCloudAuthRequired = cursorcloud.DiagnosticAuthRequired

const cursorCloudReceiptParserName = "cursor-cloud-receipt"

// NewCursorCloud runs Cursor Cloud Agents through the Cloud Agents API. The
// native process is agentctl's own helper (cursorcloud.HelperFlag), started
// directly or through the account launcher that exports CURSOR_API_KEY. It
// creates the agent, polls its run until it ends and prints codex-shaped
// lifecycle lines plus the run's final reply.
func NewCursorCloud() Adapter {
	resultContent := resultContentDecl(CapabilitySupported, "agent_message")
	resultContent.Constraints["required_argv"] = map[string]any{"flag": cursorcloud.HelperFlag, "kind": "presence"}
	m := baseManifest("cursor-cloud", "0.1.0", "cursor-cloud_session", "cloud-receipt", []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported), sameProcessDecl(CapabilitySnapshot, CapabilityDegraded),
		sameProcessDecl(CapabilityEvents, CapabilitySupported), sameProcessDecl(CapabilityResult, CapabilitySupported), resultContent,
		liveOwnerDecl(CapabilityCancel, CapabilitySupported),
	})
	m.Placement = PlacementCloud
	m.ExecutableDiscovery[0].Value = cursorcloud.SelfExecutable
	m.ProbeActions = []ProbeAction{} // Plans never call the API.
	m.StructuredOutput.DiscoveryKeys = []string{"session_id", "run_id"}
	m.StructuredOutput.TerminalKeys = []string{"cloud_turn"}
	return &cursorCloudAdapter{NativeAdapter: newNativeAdapter(nativeConfig{
		Manifest: m, Binary: cursorcloud.SelfExecutable, LaunchKind: "cursor-cloud_session",
		Parser: cursorCloudParser{}, WholeStdout: true,
		TransformArgv: resolveCursorCloudArgv, PrepareLaunch: prepareCursorCloudLaunch,
	})}
}

type cursorCloudAdapter struct{ *NativeAdapter }

func (a *cursorCloudAdapter) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	if !cursorCloudArgv(req.Argv) {
		return LaunchResult{}, invalidRequest("cursor-cloud requires " + cursorcloud.HelperFlag + " launch or follow-up with the prompt on stdin")
	}
	return a.NativeAdapter.Launch(ctx, req)
}

func (a *cursorCloudAdapter) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	if req.Executable == "" || req.Executable == cursorcloud.SelfExecutable {
		req.Executable = selfExecutable()
	}
	return a.NativeAdapter.Probe(ctx, req)
}

// cursorCloudArgv accepts a first turn or a follow-up turn of the helper.
func cursorCloudArgv(argv []string) bool {
	if len(argv) < 4 || argv[0] == "" || argv[1] != cursorcloud.HelperFlag || argv[len(argv)-1] != "-" {
		return false
	}
	return argv[2] == cursorcloud.OpLaunch || argv[2] == cursorcloud.OpFollowUp
}

// cursorCloudResumeArgv sends a follow-up run to the same agent with the
// same launcher, so a pooled agent stays on its account.
func cursorCloudResumeArgv(base []string, sessionID, delivery string) ([]string, error) {
	if delivery != PromptDeliveryStdin {
		return nil, fmt.Errorf("cursor-cloud follow-up requires stdin prompt delivery")
	}
	if !cursorCloudArgv(base) {
		return nil, fmt.Errorf("cursor-cloud follow-up requires the %s helper argv", cursorcloud.HelperFlag)
	}
	if sessionID == "" || strings.HasPrefix(sessionID, "-") {
		return nil, fmt.Errorf("cursor-cloud follow-up requires the agent ID")
	}
	// The helper refuses anything but a bc-<uuid> agent ID before any request.
	return []string{base[0], cursorcloud.HelperFlag, cursorcloud.OpFollowUp, "--agent", sessionID, "-"}, nil
}

// CursorCloudSnapshotArgv reads an agent's latest (or named) run once.
func CursorCloudSnapshotArgv(executable, agentID, runID string) []string {
	argv := []string{executable, cursorcloud.HelperFlag, cursorcloud.OpSnapshot, "--agent", agentID}
	if runID != "" {
		argv = append(argv, "--run", runID)
	}
	return argv
}

func selfExecutable() string {
	if path, err := os.Executable(); err == nil && path != "" {
		return path
	}
	return cursorcloud.SelfExecutable
}

// CursorCloudExecutable resolves argv[0] of a cursor-cloud invocation: the
// launcher as given, or the running agentctl for the self sentinel.
func CursorCloudExecutable(argv0 string) string {
	if argv0 == "" || argv0 == cursorcloud.SelfExecutable {
		return selfExecutable()
	}
	return argv0
}

// CursorCloudEnv is the environment entry a launcher needs to exec this
// agentctl's helper instead of cursor-agent.
func CursorCloudEnv() []string {
	return []string{cursorcloud.RealEnv + "=" + selfExecutable()}
}

func resolveCursorCloudArgv(argv []string) []string {
	out := append([]string(nil), argv...)
	if len(out) > 0 {
		out[0] = CursorCloudExecutable(out[0])
	}
	return out
}

func prepareCursorCloudLaunch(_ string, _ []string, _ []string) (func(), []string, error) {
	return func() {}, CursorCloudEnv(), nil
}

// cursorCloudParser reads the helper's lifecycle lines. It shares the codex
// cloud stream reader, so only lifecycle lines and the final agent_message
// are kept.
type cursorCloudParser struct{}

func (cursorCloudParser) Name() string { return cursorCloudReceiptParserName }

func (p cursorCloudParser) Parse(document []byte, stderr bool) parsedObservation {
	if stderr {
		return parsedObservation{}
	}
	return p.parseStream(cloudStream{lifecycle: document})
}

func (p cursorCloudParser) parseSubmission(r io.Reader, limit int) parsedObservation {
	return p.parseStream(readCloudStream(r, limit))
}

// parseSubmissionLive announces the agent ID as soon as the helper reports
// it, so the journal names the remote agent while its run works.
func (p cursorCloudParser) parseSubmissionLive(r io.Reader, limit int, announce func(string)) parsedObservation {
	return p.parseStream(readCloudStreamObserved(r, limit, func(line []byte) {
		var event cursorcloud.Event
		if json.Unmarshal(line, &event) == nil && event.Type == "thread.started" && cursorcloud.ValidAgentID(event.ThreadID) {
			announce(event.ThreadID)
		}
	}))
}

func (p cursorCloudParser) parseStream(stream cloudStream) parsedObservation {
	data := map[string]any{"terminal_source_state": "cloud_turn"}
	var id, url, runID, status, failure, code string
	var branches []cursorcloud.GitBranch
	completed := false
	for line := range strings.SplitSeq(string(stream.lifecycle), "\n") {
		var event cursorcloud.Event
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &event) != nil {
			continue
		}
		switch event.Type {
		case "thread.started":
			// Every turn names the same agent; a different one is not ours.
			if !cursorcloud.ValidAgentID(event.ThreadID) || (id != "" && event.ThreadID != id) {
				continue
			}
			id, runID = event.ThreadID, event.RunID
			if event.URL != "" {
				url = event.URL
			}
		case "turn.started":
			completed, failure, code = false, "", ""
		case "turn.completed":
			completed, failure, code, status, branches = true, "", "", event.Status, event.Branches
		case "turn.failed", "error":
			completed, status = false, firstNonEmpty(event.Status, status)
			failure = firstNonEmpty(strings.TrimSpace(event.Message), "cursor cloud run failed")
			code = firstNonEmpty(event.DiagnosticCode, "cloud_turn_failed")
			if len(event.Branches) != 0 {
				branches = event.Branches
			}
			if event.RemoteCancel != "" {
				data["remote_cancel"] = event.RemoteCancel
			}
		}
	}
	if id != "" {
		data["session_id"] = id
		if strings.HasPrefix(url, "https://") {
			data["session_url"] = url
		}
		if cursorcloud.ValidRunID(runID) {
			data["run_id"] = runID
		}
	}
	if status := cursorcloud.SafeStatus(status); status != "" {
		data["run_status"] = status
	}
	if branch := firstBranch(branches); cursorcloud.SafeBranch(branch.Branch) != "" {
		data["branch"] = branch.Branch
		if strings.HasPrefix(branch.PRURL, "https://") {
			data["pr_url"] = branch.PRURL
		}
	}
	switch {
	case code == CursorCloudAuthRequired:
		data["diagnostic_code"] = code
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cursor-cloud needs a valid CURSOR_API_KEY for this launcher's account", Data: data}
	case id == "" && failure != "":
		data["diagnostic_code"] = code
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: boundedString(failure, 1024), Data: data}
	case id == "":
		data["diagnostic_code"] = "cloud_receipt_missing"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cursor-cloud helper returned no recognized agent", Data: data}
	case failure != "":
		data["diagnostic_code"] = code
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: boundedString(failure, 1024), Data: data}
	case !completed || stream.lifecycleDropped || stream.answerPending:
		data["diagnostic_code"] = "cloud_turn_incomplete"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cursor-cloud helper exited before the run finished", Data: data}
	}
	obs := parsedObservation{Kind: "result", Terminal: true, Success: true, State: StateCompleted, Data: data}
	if stream.answer != "" {
		obs.Content, obs.ContentType, obs.ContentSource, obs.ContentTruncated = stream.answer, "text/plain", "assistant", stream.answerTruncated
	}
	return obs
}

func firstBranch(branches []cursorcloud.GitBranch) cursorcloud.GitBranch {
	for _, branch := range branches {
		if branch.Branch != "" {
			return branch
		}
	}
	return cursorcloud.GitBranch{}
}
