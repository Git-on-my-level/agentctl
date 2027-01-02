package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

const cursorTestKey = "crsr_cli_secret_0123456789abcdef"

// cursorCloudTest runs delegations whose native process is this test binary
// acting as the Cloud Agents API helper against a fake API.
type cursorCloudTest struct {
	delegateFixture
	api *testutil.CursorAPI
}

func newCursorCloudTest(t *testing.T, pool bool) cursorCloudTest {
	t.Helper()
	api := testutil.NewCursorAPI(t, cursorTestKey)
	t.Setenv(cursorcloud.KeyEnv, cursorTestKey)
	t.Setenv(cursorcloud.BaseURLEnv, api.Server.URL)
	t.Setenv(cursorcloud.PollEnv, "10ms")
	f := cloudFixture(t, "cursor-cloud", "git@github.com:owner/project.git", "exit 5", pool)
	return cursorCloudTest{delegateFixture: f, api: api}
}

func (f cursorCloudTest) execution(t *testing.T, id string) model.Execution {
	t.Helper()
	parsed, err := ids.ParseExecutionID(id)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	execution, err := journal.GetExecution(context.Background(), parsed)
	if err != nil {
		t.Fatal(err)
	}
	return execution
}

// assertJournalPrivate checks every journal file for the key and prompt.
func (f cursorCloudTest) assertJournalPrivate(t *testing.T, secrets ...string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(f.journal), "*"))
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, secret := range append(secrets, cursorTestKey) {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("journal file %s holds %q", path, secret)
			}
		}
	}
}

func TestCursorCloudDelegatePlanStaysOffline(t *testing.T) {
	f := newCursorCloudTest(t, false)
	code, out := f.invoke("PRIVATE PROMPT", "--plan")
	want := `"argv":["agentctl","--agentctl-cursor-cloud","launch","--repo","https://github.com/owner/project","--ref","fixture/main","--model","fixture-model","-"]`
	if code != 0 || !strings.Contains(out, want) || !strings.Contains(out, `"prompt_delivery":"stdin"`) || !strings.Contains(out, `"repo":"owner/project"`) || !strings.Contains(out, `"branch":"fixture/main"`) || !strings.Contains(out, "final reply after the cloud run ends") || strings.Contains(out, "PRIVATE PROMPT") {
		t.Fatalf("plan %d %s", code, out)
	}
	if len(f.api.Requests()) != 0 {
		t.Fatalf("plan called the API: %+v", f.api.Requests())
	}
	f.selectRequest(t, `{"harness":"cursor-cloud","model":"fixture-model","settings":{"branch":"review/one","repo":"project"}}`)
	if code, out := f.invoke("task", "--plan"); code != 0 || !strings.Contains(out, `"--ref","review/one"`) {
		t.Fatalf("branch override %d %s", code, out)
	}
	for _, tc := range []struct{ selector, diagnostic string }{
		{`{"harness":"cursor-cloud","model":"fixture-model","settings":{"repo":"other/project"}}`, "delegate_cloud_repo_mismatch"},
		{`{"harness":"cursor-cloud","model":"fixture-model","settings":{"handoff_contract":"none"}}`, "delegate_handoff_contract_unavailable"},
		{`{"harness":"cursor-cloud","model":"fixture-model","settings":{"effort":"high"}}`, "cloud_settings_unavailable"},
	} {
		f.selectRequest(t, tc.selector)
		if code, out := f.invoke("task", "--plan"); code == 0 || !strings.Contains(out, tc.diagnostic) {
			t.Errorf("%s: %d %s", tc.selector, code, out)
		}
	}
	assertDelegateNoExecutionSideEffects(t, f.delegateFixture)
}

func TestCursorCloudDelegateWaitReturnsReplyAndReceipt(t *testing.T) {
	f := newCursorCloudTest(t, true)
	f.api.Set(func(api *testutil.CursorAPI) {
		api.RunningPolls, api.Branch, api.PRURL = 2, "cursor/fix-1234", "https://github.com/owner/project/pull/7"
	})
	f.selectRequest(t, `{"pool":"cloud"}`)
	code, answer := f.invoke("PRIVATE PROMPT", "--wait", "--content")
	if code != 0 || answer != "FINAL ANSWER" {
		t.Fatalf("content %d %q", code, answer)
	}
	agents := f.api.AgentIDs()
	if len(agents) != 1 {
		t.Fatalf("agents %v", agents)
	}
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 || !strings.Contains(out, `"reused":true`) {
		t.Fatalf("replay %d %s", code, out)
	}
	if len(f.api.AgentIDs()) != 1 {
		t.Fatalf("a replay created another agent: %v", f.api.AgentIDs())
	}
	execution := f.execution(t, resultID(t, out))
	receipt := execution.CloudReceipt
	if execution.State != model.StateCompleted || receipt == nil || receipt.SessionID != agents[0] || receipt.SessionURL != "https://cursor.com/agents/"+agents[0] || receipt.RunID != "run-1" ||
		receipt.RunStatus != "FINISHED" || receipt.Branch != "cursor/fix-1234" || receipt.PRURL != "https://github.com/owner/project/pull/7" || receipt.Repo != "owner/project" || receipt.Account != "primary" {
		t.Fatalf("receipt %+v state %s", receipt, execution.State)
	}
	for _, want := range []string{`"cloud_receipt":`, `"agentctl","result","` + execution.ID.String() + `","--content"`, `"agentctl","continue","` + execution.ID.String() + `"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
	for _, request := range f.api.Requests() {
		if request.Authorization != "Bearer "+cursorTestKey {
			t.Fatalf("request without the key: %+v", request)
		}
	}
	f.assertJournalPrivate(t, "PRIVATE PROMPT")
}

func TestCursorCloudContinueSendsFollowUpRun(t *testing.T) {
	f := newCursorCloudTest(t, false)
	f.api.Set(func(api *testutil.CursorAPI) { api.Results = []string{"first reply", "second reply"} })
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 {
		t.Fatalf("launch %d %s", code, out)
	}
	first := resultID(t, out)
	agent := f.execution(t, first).CloudReceipt.SessionID
	code, plan := f.command(t, "next step", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--plan")
	if code != 0 || !strings.Contains(plan, `"follow-up","--agent","<native-session>","-"`) || strings.Contains(plan, "next step") {
		t.Fatalf("continue plan %d %s", code, plan)
	}
	code, answer := f.command(t, "next step", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait", "--content")
	if code != 0 || answer != "second reply" {
		t.Fatalf("continue %d %q", code, answer)
	}
	if f.api.Count(http.MethodPost, "/v1/agents/"+agent+"/runs") != 1 || len(f.api.AgentIDs()) != 1 {
		t.Fatalf("follow-up requests %+v", f.api.Requests())
	}
	f.assertJournalPrivate(t, "PRIVATE PROMPT", "next step")
}

func TestCursorCloudAuthPreflightRefusesBeforeAdmission(t *testing.T) {
	f := newCursorCloudTest(t, false)
	t.Setenv(cursorcloud.KeyEnv, "")
	code, out := f.invoke("task")
	if code != 7 || !strings.Contains(out, `"diagnostic_code":"cursor_cloud_auth_required"`) || !strings.Contains(out, `"reason":"missing_api_key"`) {
		t.Fatalf("missing key %d %s", code, out)
	}
	t.Setenv(cursorcloud.KeyEnv, "crsr_revoked")
	code, out = f.invoke("task")
	if code != 7 || !strings.Contains(out, `"reason":"invalid_api_key"`) || strings.Contains(out, "crsr_revoked") {
		t.Fatalf("revoked key %d %s", code, out)
	}
	if f.api.Count(http.MethodPost, "/v1/agents") != 0 {
		t.Fatal("preflight failure created an agent")
	}
	assertDelegateNoExecutionSideEffects(t, f.delegateFixture)
}

func TestCursorCloudAccountLauncherSuppliesTheKey(t *testing.T) {
	f := newCursorCloudTest(t, true)
	t.Setenv(cursorcloud.KeyEnv, "crsr_wrong_ambient_key")
	launcher := filepath.Join(f.root, "cursor-7")
	// Like hostctl's cursor-account: export the account's key, exec the real binary.
	script := "#!/bin/sh\nCURSOR_API_KEY=" + cursorTestKey + "\nexport CURSOR_API_KEY\nexec \"$CURSOR_ACCOUNT_REAL\" \"$@\"\n"
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["test"]
	pool := profile.Capacity.Pools["cloud"]
	pool.Candidates[0].Executable, pool.Candidates[0].Account = launcher, "cursor-7"
	profile.Capacity.Pools["cloud"] = pool
	cfg.Profiles["test"] = profile
	if err := config.Save(f.config, cfg, true); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"pool":"cloud"}`)
	code, out := f.invoke("task", "--wait")
	if code != 0 || !strings.Contains(out, `"account":"cursor-7"`) {
		t.Fatalf("launcher %d %s", code, out)
	}
	if f.api.Count(http.MethodPost, "/v1/agents") != 1 {
		t.Fatalf("requests %+v", f.api.Requests())
	}
	// A launcher without its key file exits 78 before any request.
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\necho 'cursor-7: no API key' >&2\nexit 78\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"pool":"cloud","harness":"cursor-cloud"}`)
	code, out = f.command(t, "task", "delegate", "--cwd", f.root, "--request-json", `{"schema_version":1,"request_key":"second","selector":{"pool":"cloud"}}`, "--prompt-stdin")
	if code != 7 || !strings.Contains(out, `"refresh_argv":["hostctl","secrets","set","--ref","cursor-7-api-key","--overwrite","--attended"]`) || !strings.Contains(out, `"reason":"missing_api_key"`) {
		t.Fatalf("keyless launcher %d %s", code, out)
	}
}

func TestCursorCloudRuntimeFailuresAreTyped(t *testing.T) {
	f := newCursorCloudTest(t, false)
	f.api.Set(func(api *testutil.CursorAPI) {
		api.CreateErrors = []testutil.CursorAPIError{{Status: 400, Code: "repository_access", Message: "Cursor cannot access owner/project"}}
	})
	code, out := f.invoke("task", "--wait")
	if code == 0 || !strings.Contains(out, `"code":"cursor_cloud_repo_not_connected"`) {
		t.Fatalf("repo refusal %d %s", code, out)
	}
	f.api.Set(func(api *testutil.CursorAPI) { api.FinalStatus = "ERROR" })
	f.selectRequest(t, `{"harness":"cursor-cloud","model":"fixture-model"}`)
	code, out = f.command(t, "task", "delegate", "--cwd", f.root, "--request-json", `{"schema_version":1,"request_key":"errored","selector":{"harness":"cursor-cloud","model":"fixture-model"}}`, "--prompt-stdin", "--wait")
	if code == 0 || !strings.Contains(out, `"code":"cursor_cloud_run_failed"`) {
		t.Fatalf("run error %d %s", code, out)
	}
	failed := executionIDFromError(t, out)
	execution := f.execution(t, failed)
	if execution.CloudReceipt == nil || execution.CloudReceipt.RunStatus != "ERROR" || !cursorcloud.ValidAgentID(execution.CloudReceipt.SessionID) {
		t.Fatalf("failed run keeps its receipt: %+v", execution.CloudReceipt)
	}
	// The agent outlives its failed run: a follow-up run continues it.
	f.api.Set(func(api *testutil.CursorAPI) { api.FinalStatus, api.Results = "FINISHED", []string{"recovered"} })
	code, answer := f.command(t, "retry", "continue", failed, "--request-key", "after-error", "--prompt-stdin", "--wait", "--content")
	if code != 0 || answer != "recovered" || f.api.Count(http.MethodPost, "/v1/agents/"+execution.CloudReceipt.SessionID+"/runs") != 1 {
		t.Fatalf("continue after ERROR %d %q %+v", code, answer, f.api.Requests())
	}
}

func TestCursorCloudCancellationStopsTheRemoteRun(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse  *testutil.CursorAPIError
		outcome string
		warned  bool
	}{
		"accepted": {nil, "requested", false},
		"refused":  {&testutil.CursorAPIError{Status: 401, Code: "error", Message: "Invalid API key"}, "failed", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCursorCloudTest(t, false)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.api.Set(func(api *testutil.CursorAPI) {
				api.RunningPolls, api.CancelError = 100000, tc.refuse
				api.OnRunPoll = func(poll int) {
					if poll == 3 {
						cancel()
					}
				}
			})
			var stdout, stderr bytes.Buffer
			a := testApp(&stdout, &stderr)
			a.stdin = strings.NewReader("task")
			code := a.run(ctx, []string{"--config", f.config, "--journal", f.journal, "--output", "json", "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--wait"})
			if code != output.ExitCodeFor(output.CodeExecutionCancelled) || !strings.Contains(stdout.String(), `"remote_cancel":"`+tc.outcome+`"`) {
				t.Fatalf("cancelled run %d %s", code, stdout.String())
			}
			if f.api.Count(http.MethodPost, "/cancel") != 1 {
				t.Fatalf("remote run was not cancelled: %+v", f.api.Requests())
			}
			execution := f.execution(t, executionIDFromError(t, stdout.String()))
			receipt := execution.CloudReceipt
			if execution.State != model.StateCancelled || receipt == nil || receipt.RemoteCancel != tc.outcome || receipt.RunID != "run-1" || !cursorcloud.ValidAgentID(receipt.SessionID) {
				t.Fatalf("cancel receipt %s %+v", execution.State, receipt)
			}
			if warned := len(remoteCancelWarnings(execution)) == 1; warned != tc.warned {
				t.Fatalf("unconfirmed-cancel warning %v want %v", warned, tc.warned)
			}
		})
	}
}

type cursorWatchDocument struct {
	OK     bool              `json:"ok"`
	Result remoteWatchResult `json:"result"`
	Error  struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func (f cursorCloudTest) watch(t *testing.T, id string, flags ...string) (int, cursorWatchDocument) {
	t.Helper()
	code, out := f.command(t, "", append([]string{"--output", "json", "await", id, "--watch-remote", "--poll-interval", "20ms"}, flags...)...)
	var document cursorWatchDocument
	if err := json.Unmarshal([]byte(out), &document); err != nil {
		t.Fatalf("watch output %d %q: %v", code, out, err)
	}
	return code, document
}

func TestCursorCloudWatchRemote(t *testing.T) {
	f := newCursorCloudTest(t, false)
	f.api.Set(func(api *testutil.CursorAPI) {
		api.Branch, api.PRURL = "cursor/fix", "https://github.com/owner/project/pull/9"
	})
	code, out := f.invoke("task", "--wait")
	if code != 0 {
		t.Fatalf("launch %d %s", code, out)
	}
	id := resultID(t, out)
	code, doc := f.watch(t, id)
	if code != 0 || doc.Result.WatchState != watchDone || doc.Result.RunStatus != "FINISHED" || doc.Result.Branch != "cursor/fix" || doc.Result.PRURL != f.api.PRURL || doc.Result.Correlation != correlationCursorAgent || doc.Result.BaselineStatus != baselineNotApplicable || doc.Result.RunID != "run-1" {
		t.Fatalf("done watch %d %+v", code, doc)
	}

	// The account key stops working: the watch names the key replacement.
	f.api.Set(func(api *testutil.CursorAPI) { api.Key = "rotated" })
	if code, doc := f.watch(t, id); code != 7 || doc.Error.Details["diagnostic_code"] != "cursor_cloud_auth_required" {
		t.Fatalf("auth watch %d %+v", code, doc)
	}
	f.api.Set(func(api *testutil.CursorAPI) { api.Key = cursorTestKey })

	// An unreadable API trips --stall-timeout.
	f.api.Set(func(api *testutil.CursorAPI) {
		api.ReadError = &testutil.CursorAPIError{Status: 503, Code: "upstream_error", Message: "down"}
	})
	if code, doc := f.watch(t, id, "--stall-timeout", "300ms"); code != 9 || doc.Error.Details["diagnostic_code"] != "cloud_watch_stall_timeout" {
		t.Fatalf("stall watch %d %+v", code, doc)
	}
	f.api.Set(func(api *testutil.CursorAPI) { api.ReadError = nil })

	f.api.Set(func(api *testutil.CursorAPI) { api.FinalStatus = "ERROR" })
	code, out = f.command(t, "task", "delegate", "--cwd", f.root, "--request-json", `{"schema_version":1,"request_key":"blocked","selector":{"harness":"cursor-cloud","model":"fixture-model"}}`, "--prompt-stdin", "--wait")
	if code == 0 {
		t.Fatalf("errored run succeeded: %s", out)
	}
	if code, doc := f.watch(t, executionIDFromError(t, out)); code != 0 || doc.Result.WatchState != watchBlocked || doc.Result.RunStatus != "ERROR" {
		t.Fatalf("blocked watch %d %+v", code, doc)
	}
}

func TestCursorCloudWatchSeesAPushWhileTheRunWorks(t *testing.T) {
	f := newCursorCloudTest(t, false)
	f.api.Set(func(api *testutil.CursorAPI) { api.RunningPolls, api.Branch = 100000, "cursor/live" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan string, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.stdin = strings.NewReader("task")
		a.run(ctx, []string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--wait"})
		done <- stdout.String()
	}()
	var id string
	deadline := time.Now().Add(10 * time.Second)
	for id == "" && time.Now().Before(deadline) {
		if journal, err := store.Open(f.journal, store.Options{ReadOnly: true}); err == nil {
			if executions, err := journal.ListExecutions(context.Background(), true); err == nil && len(executions) == 1 && cursorcloud.ValidAgentID(nativeSessionID(executions[0])) {
				id = executions[0].ID.String()
			}
			journal.Close()
		}
		time.Sleep(20 * time.Millisecond)
	}
	if id == "" {
		t.Fatal("the running execution never journaled its agent")
	}
	code, doc := f.watch(t, id, "--until", "first-push")
	if code != 0 || doc.Result.WatchState != watchFirstPush || doc.Result.Branch != "cursor/live" || doc.Result.RunStatus != "RUNNING" {
		t.Fatalf("live watch %d %+v", code, doc)
	}
	cancel()
	<-done
}

func executionIDFromError(t *testing.T, out string) string {
	t.Helper()
	var doc struct {
		Error struct {
			Details struct {
				ExecutionID string `json:"execution_id"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Error.Details.ExecutionID == "" {
		t.Fatalf("no execution ID in %s", out)
	}
	return doc.Error.Details.ExecutionID
}

func TestConfigDoctorLiveCursorCloudAuth(t *testing.T) {
	f := newCursorCloudTest(t, true)
	good, keyless := filepath.Join(f.root, "cursor-2"), filepath.Join(f.root, "cursor-1")
	if err := os.WriteFile(good, []byte("#!/bin/sh\nCURSOR_API_KEY="+cursorTestKey+" exec \"$CURSOR_ACCOUNT_REAL\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyless, []byte("#!/bin/sh\nexit 78\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["test"]
	profile.Capacity.Pools["cloud"] = config.CapacityPool{Policy: "drain_before_reset", Candidates: []config.CapacityCandidate{
		{Harness: "cursor-cloud", Model: "fixture-model", Account: "cursor-2", Executable: good, Windows: []string{"cursor"}},
		{Harness: "cursor-cloud", Model: "fixture-model", Account: "cursor-1", Executable: keyless, Windows: []string{"cursor"}},
	}}
	cfg.Profiles["test"] = profile
	if err := config.Save(f.config, cfg, true); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := testApp(&stdout, &stderr).run(context.Background(), []string{"--config", f.config, "config", "doctor", "--live"})
	out := stdout.String()
	doc := decodeCloudAuth(t, out)
	required := doc.warning("cloud_auth_account_required")
	if code != 0 || !strings.Contains(string(doc.Result.CloudAuth), `"status":"degraded"`) || !strings.Contains(string(doc.Result.CloudAuth), `"auth_method":"api_key_user"`) ||
		required == nil || required["account"] != "cursor-1" || required["refresh_command"] != "hostctl secrets set --ref cursor-1-api-key --overwrite --attended" || strings.Contains(out, cursorTestKey) {
		t.Fatalf("doctor %d %s", code, out)
	}
	if f.api.Count(http.MethodGet, "/v1/me") != 2 || f.api.Count(http.MethodPost, "/v1/agents") != 0 {
		t.Fatalf("doctor requests %+v", f.api.Requests())
	}
}

// --until update stops on a branch or PR change, never on a run-status change.
func TestCursorCloudWatchUpdateIgnoresStatusOnlyChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		snapshots []cursorSnapshot
		state     string
		polls     int
	}{
		"branch appears": {[]cursorSnapshot{{RunStatus: "CREATING"}, {RunStatus: "RUNNING"}, {RunStatus: "RUNNING", Branch: "cursor/a"}}, watchFirstPush, 3},
		"pr opens": {[]cursorSnapshot{{RunStatus: "CREATING", Branch: "cursor/a"}, {RunStatus: "RUNNING", Branch: "cursor/a"},
			{RunStatus: "WAITING_FOR_BACKGROUND_WORK", Branch: "cursor/a"}, {RunStatus: "RUNNING", Branch: "cursor/a", PRURL: "https://github.com/o/r/pull/1"}}, watchCommitUpdate, 4},
	} {
		polls := 0
		snapshot := func(context.Context, []string, string) (cursorSnapshot, *cursorcloud.Event, error) {
			current := tc.snapshots[min(polls, len(tc.snapshots)-1)]
			polls++
			return current, nil, nil
		}
		var result remoteWatchResult
		opts := remoteWatchOptions{pollInterval: time.Millisecond, firstPushTimeout: time.Minute, stallTimeout: time.Minute, until: "update"}
		if failure := watchCursorRun(context.Background(), snapshot, nil, "", opts, &result); failure != nil || result.WatchState != tc.state || polls != tc.polls {
			t.Errorf("%s: state %q after %d polls (%+v)", name, result.WatchState, polls, failure)
		}
	}
}

// A continuation journals its reused agent before the follow-up POST lands;
// the agent's latest run is then still the previous, finished one, which the
// watch must not report as this turn's outcome.
func TestCursorCloudWatchWaitsForTheContinuationsOwnRun(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(map[bool]string{false: "run lands", true: "follow-up refused"}[refused], func(t *testing.T) {
			f := newCursorCloudTest(t, false)
			f.api.Set(func(api *testutil.CursorAPI) { api.Results = []string{"first", "second"} })
			code, out := f.invoke("task", "--wait")
			if code != 0 {
				t.Fatalf("launch %d %s", code, out)
			}
			first := resultID(t, out)
			gate := make(chan struct{})
			f.api.Set(func(api *testutil.CursorAPI) { api.FollowUpGate = gate })
			continued := make(chan string, 1)
			go func() {
				_, answer := f.command(t, "next", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait", "--content")
				continued <- answer
			}()
			id := f.waitForContinuation(t, first, gate)
			type watched struct {
				code int
				doc  cursorWatchDocument
			}
			result := make(chan watched, 1)
			go func() {
				code, doc := f.watch(t, id, "--until", "done")
				result <- watched{code, doc}
			}()
			reads := f.api.Count(http.MethodGet, "/runs/run-1")
			for deadline := time.Now().Add(10 * time.Second); f.api.Count(http.MethodGet, "/runs/run-1") < reads+3 && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
			}
			select {
			case got := <-result:
				close(gate)
				t.Fatalf("watch ended on the previous run: %d %+v", got.code, got.doc)
			default:
			}
			if refused {
				f.api.Set(func(api *testutil.CursorAPI) {
					api.FollowUpError = &testutil.CursorAPIError{Status: 409, Code: "agent_busy", Message: "busy"}
				})
			}
			close(gate)
			got := <-result
			answer := <-continued
			if refused {
				if got.code == 0 || got.doc.Error.Details["diagnostic_code"] != diagnosticCursorRunUnrecorded {
					t.Fatalf("refused continuation watch %d %+v", got.code, got.doc)
				}
				// A watch started after the turn ended refuses the same way.
				if code, doc := f.watch(t, id); code == 0 || doc.Error.Details["diagnostic_code"] != diagnosticCursorRunUnrecorded {
					t.Fatalf("ended continuation watch %d %+v", code, doc)
				}
				return
			}
			if got.code != 0 || got.doc.Result.WatchState != watchDone || got.doc.Result.RunID != "run-2" || got.doc.Result.RunStatus != "FINISHED" {
				t.Fatalf("continuation watch %d %+v", got.code, got.doc)
			}
			if answer != "second" {
				t.Fatalf("continuation answer %q", answer)
			}
		})
	}
}

// waitForContinuation returns the running continuation of first once it has
// journaled its agent.
func (f cursorCloudTest) waitForContinuation(t *testing.T, first string, gate chan struct{}) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if journal, err := store.Open(f.journal, store.Options{ReadOnly: true}); err == nil {
			executions, _ := journal.ListExecutions(context.Background(), true)
			journal.Close()
			for _, execution := range executions {
				if execution.ID.String() != first && !execution.State.Terminal() && cursorcloud.ValidAgentID(nativeSessionID(execution)) {
					return execution.ID.String()
				}
			}
		}
	}
	close(gate)
	t.Fatal("the continuation never journaled its agent")
	return ""
}
