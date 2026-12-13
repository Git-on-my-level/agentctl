package adapter

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
)

const cursorAgent = "bc-11111111-2222-4333-8444-555555555555"

func cursorStream(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

var (
	cursorStarted   = `{"type":"thread.started","thread_id":"` + cursorAgent + `","run_id":"run-1","url":"https://cursor.com/agents/` + cursorAgent + `"}`
	cursorTurn      = `{"type":"turn.started","run_id":"run-1"}`
	cursorAnswer    = `{"type":"item.completed","item":{"type":"agent_message","text":"FINAL ANSWER"}}`
	cursorCompleted = `{"type":"turn.completed","run_id":"run-1","status":"FINISHED","branches":[{"repoUrl":"github.com/o/r","branch":"cursor/fix","prUrl":"https://github.com/o/r/pull/7"}]}`
)

func parseCursor(t *testing.T, stdout string) parsedObservation {
	t.Helper()
	return cursorCloudParser{}.parseSubmission(strings.NewReader(stdout), 1<<20)
}

func TestCursorCloudParserReceipt(t *testing.T) {
	obs := parseCursor(t, cursorStream(cursorStarted, cursorTurn, cursorAnswer, cursorCompleted))
	want := map[string]any{"terminal_source_state": "cloud_turn", "session_id": cursorAgent, "session_url": "https://cursor.com/agents/" + cursorAgent,
		"run_id": "run-1", "run_status": "FINISHED", "branch": "cursor/fix", "pr_url": "https://github.com/o/r/pull/7"}
	if !obs.Success || obs.State != StateCompleted || obs.Content != "FINAL ANSWER" || !reflect.DeepEqual(obs.Data, want) {
		t.Fatalf("receipt %+v", obs)
	}
}

func TestCursorCloudParserFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		stdout, code string
		session      bool
	}{
		"auth before agent":  {cursorStream(`{"type":"error","diagnostic_code":"cursor_cloud_auth_required","message":"create agent: Invalid API key"}`), CursorCloudAuthRequired, false},
		"repo refused":       {cursorStream(`{"type":"error","diagnostic_code":"cursor_cloud_repo_not_connected","api_code":"repository_access","message":"create agent: no access"}`), cursorcloud.DiagnosticRepoNotConnected, false},
		"nothing":            {"", "cloud_receipt_missing", false},
		"run error":          {cursorStream(cursorStarted, cursorTurn, `{"type":"turn.failed","run_id":"run-1","status":"ERROR","diagnostic_code":"cursor_cloud_run_failed","message":"cursor cloud run ended with status ERROR"}`), cursorcloud.DiagnosticRunFailed, true},
		"helper died":        {cursorStream(cursorStarted, cursorTurn), "cloud_turn_incomplete", true},
		"answer then quit":   {cursorStream(cursorStarted, cursorTurn, cursorAnswer), "cloud_turn_incomplete", true},
		"auth while polling": {cursorStream(cursorStarted, cursorTurn, `{"type":"turn.failed","run_id":"run-1","diagnostic_code":"cursor_cloud_auth_required","api_status":401}`), CursorCloudAuthRequired, true},
	} {
		obs := parseCursor(t, tc.stdout)
		if obs.Success || obs.State != StateFailed || obs.Data["diagnostic_code"] != tc.code || (obs.Data["session_id"] != nil) != tc.session || obs.Content != "" {
			t.Errorf("%s: %+v", name, obs)
		}
	}
	cancelled := parseCursor(t, cursorStream(cursorStarted, cursorTurn, `{"type":"turn.failed","run_id":"run-1","status":"CANCELLED","diagnostic_code":"cursor_cloud_run_cancelled","remote_cancel":"requested"}`))
	if cancelled.Data["remote_cancel"] != "requested" || cancelled.Data["session_id"] != cursorAgent || cancelled.Data["run_status"] != "CANCELLED" {
		t.Fatalf("cancel receipt %+v", cancelled)
	}
}

func TestCursorCloudParserKeepsTheFirstAgent(t *testing.T) {
	other := strings.ReplaceAll(cursorStarted, cursorAgent, "bc-99999999-2222-4333-8444-555555555555")
	obs := parseCursor(t, cursorStream(cursorStarted, other, cursorTurn, cursorAnswer, cursorCompleted))
	if obs.Data["session_id"] != cursorAgent || !obs.Success {
		t.Fatalf("receipt adopted another agent: %+v", obs)
	}
	if obs := parseCursor(t, cursorStream(`{"type":"thread.started","thread_id":"not-an-agent","run_id":"run-1"}`, cursorTurn, cursorAnswer, cursorCompleted)); obs.Success || obs.Data["diagnostic_code"] != "cloud_receipt_missing" {
		t.Fatalf("accepted a malformed agent ID: %+v", obs)
	}
}

func TestCursorCloudLiveAnnouncement(t *testing.T) {
	var announced []string
	obs := cursorCloudParser{}.parseSubmissionLive(strings.NewReader(cursorStream(cursorStarted, cursorTurn, cursorAnswer, cursorCompleted)), 1<<20, func(id string) { announced = append(announced, id) })
	if !obs.Success || !reflect.DeepEqual(announced, []string{cursorAgent}) {
		t.Fatalf("announced %v for %+v", announced, obs)
	}
}

func TestCursorCloudArgvAndResume(t *testing.T) {
	base := []string{"/home/u/.local/bin/cursor-2", cursorcloud.HelperFlag, cursorcloud.OpLaunch, "--repo", "https://github.com/o/r", "--ref", "main", "--model", "grok-4.7", "-"}
	if !cursorCloudArgv(base) {
		t.Fatal("refused a launch argv")
	}
	got, err := cursorCloudResumeArgv(base, cursorAgent, PromptDeliveryStdin)
	want := []string{"/home/u/.local/bin/cursor-2", cursorcloud.HelperFlag, cursorcloud.OpFollowUp, "--agent", cursorAgent, "-"}
	if err != nil || !reflect.DeepEqual(got, want) || !cursorCloudArgv(got) {
		t.Fatalf("resume %v %v", got, err)
	}
	for _, bad := range [][]string{{"cursor-agent", "-p", "task"}, {"agentctl", cursorcloud.HelperFlag, cursorcloud.OpSnapshot, "--agent", cursorAgent}, {"agentctl", cursorcloud.HelperFlag, cursorcloud.OpLaunch, "--repo", "https://github.com/o/r"}} {
		if cursorCloudArgv(bad) {
			t.Errorf("accepted %v", bad)
		}
	}
	if _, err := cursorCloudResumeArgv(base, "--repo", PromptDeliveryStdin); err == nil {
		t.Fatal("resumed a non-agent session")
	}
	if _, err := cursorCloudResumeArgv(base, cursorAgent, PromptDeliveryArgv); err == nil {
		t.Fatal("resumed with argv prompt delivery")
	}
	if resolved := resolveCursorCloudArgv([]string{cursorcloud.SelfExecutable, cursorcloud.HelperFlag}); resolved[0] == cursorcloud.SelfExecutable || resolved[0] == "" {
		t.Fatalf("self sentinel not resolved: %v", resolved)
	}
	if resolved := resolveCursorCloudArgv(base); resolved[0] != base[0] {
		t.Fatalf("launcher rewritten: %v", resolved)
	}
	if env := CursorCloudEnv(); len(env) != 1 || !strings.HasPrefix(env[0], cursorcloud.RealEnv+"=") {
		t.Fatalf("launcher env %v", env)
	}
}

func TestCursorCloudManifest(t *testing.T) {
	m := NewCursorCloud().Manifest()
	if m.Placement != PlacementCloud || m.Adapter != "cursor-cloud" {
		t.Fatalf("manifest %+v", m)
	}
	status := map[CapabilityName]CapabilityStatus{}
	for _, capability := range m.Capabilities {
		status[capability.Name] = capability.Implementation
	}
	for name, want := range map[CapabilityName]CapabilityStatus{CapabilityLaunch: CapabilitySupported, CapabilityCancel: CapabilitySupported, CapabilityResultContent: CapabilitySupported, CapabilitySteer: CapabilityUnavailable} {
		if status[name] != want {
			t.Errorf("%s = %s want %s", name, status[name], want)
		}
	}
	if CloudAuthRequiredCode("cursor-cloud") != CursorCloudAuthRequired {
		t.Fatal("auth code")
	}
}
