package cursorcloud

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

const testKey = "crsr_test_secret_key_0123456789"

type helperRun struct {
	code   int
	events []Event
	stdout string
	stderr string
}

func runHelper(t *testing.T, ctx context.Context, api *testutil.CursorAPI, key, stdin string, args ...string) helperRun {
	t.Helper()
	env := map[string]string{KeyEnv: key, PollEnv: "10ms"}
	if api != nil {
		env[BaseURLEnv] = api.Server.URL
	}
	var stdout, stderr bytes.Buffer
	h := &Helper{Getenv: func(k string) string { return env[k] }, Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr,
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	code := h.Run(ctx, args)
	run := helperRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout.String()), "\n") {
		var event Event
		if line != "" {
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatalf("helper printed a non-JSON line %q", line)
			}
			run.events = append(run.events, event)
		}
	}
	if strings.Contains(run.stdout+run.stderr, testKey) {
		t.Fatalf("helper output leaked the API key: %s %s", run.stdout, run.stderr)
	}
	return run
}

func (r helperRun) types() []string {
	types := make([]string, len(r.events))
	for i, event := range r.events {
		types[i] = event.Type
	}
	return types
}

func (r helperRun) last() Event {
	if len(r.events) == 0 {
		return Event{}
	}
	return r.events[len(r.events)-1]
}

var launchArgs = []string{OpLaunch, "--repo", "https://github.com/owner/project", "--ref", "feat/x", "--model", "grok-4.7[effort=high]", "-"}

func TestHelperLaunchFollowsRunToItsFinalReply(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	api.RunningPolls, api.Branch, api.PRURL = 2, "cursor/fix-1234", "https://github.com/owner/project/pull/7"
	run := runHelper(t, context.Background(), api, testKey, "PRIVATE PROMPT", launchArgs...)
	if run.code != 0 || !reflect.DeepEqual(run.types(), []string{"thread.started", "turn.started", "item.completed", "turn.completed"}) {
		t.Fatalf("launch %d %v %s", run.code, run.types(), run.stderr)
	}
	started := run.events[0]
	ids := api.AgentIDs()
	if len(ids) != 1 || started.ThreadID != ids[0] || !ValidAgentID(started.ThreadID) || started.RunID != "run-1" || started.URL != "https://cursor.com/agents/"+ids[0] {
		t.Fatalf("receipt %+v for agents %v", started, ids)
	}
	if run.events[2].Item.Text != "FINAL ANSWER" || run.last().Status != RunFinished || run.last().Branches[0].Branch != "cursor/fix-1234" || run.last().Branches[0].PRURL == "" {
		t.Fatalf("completion %+v %+v", run.events[2], run.last())
	}
	create := api.Requests()[0]
	want := map[string]any{"agentId": ids[0], "prompt": map[string]any{"text": "PRIVATE PROMPT"},
		"model": map[string]any{"id": "grok-4.7", "params": []any{map[string]any{"id": "effort", "value": "high"}}},
		"repos": []any{map[string]any{"url": "https://github.com/owner/project", "startingRef": "feat/x"}}}
	if create.Method != http.MethodPost || create.Authorization != "Bearer "+testKey || !reflect.DeepEqual(create.Body, want) {
		t.Fatalf("create request %+v", create)
	}
	if strings.Contains(run.stdout, "PRIVATE PROMPT") {
		t.Fatal("helper echoed the prompt")
	}
}

func TestHelperCreateRetryNeverDuplicatesAnAgent(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	api.DropCreateResponse = true
	run := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
	if run.code != 0 || len(api.AgentIDs()) != 1 || api.Count(http.MethodPost, "/v1/agents") != 2 || run.events[0].ThreadID != api.AgentIDs()[0] {
		t.Fatalf("retry %d %v agents=%v posts=%d", run.code, run.types(), api.AgentIDs(), api.Count(http.MethodPost, "/v1/agents"))
	}
	creates := 0
	agentIDs := map[any]bool{}
	for _, request := range api.Requests() {
		if request.Method == http.MethodPost && request.Path == "/v1/agents" {
			creates++
			agentIDs[request.Body["agentId"]] = true
		}
	}
	if creates != 2 || len(agentIDs) != 1 {
		t.Fatalf("retries must reuse one client agent ID: %v", agentIDs)
	}
}

// A create Cursor accepted but answered unreadably is recovered by the
// launch's own agent ID, never left running untracked or created twice.
func TestHelperRecoversAnUnreadableCreateReceipt(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "garbled": "{not json", "html": "<html>gateway</html>"} {
		api := testutil.NewCursorAPI(t, testKey)
		api.CreateBody = &body
		run := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
		if run.code != 0 || len(api.AgentIDs()) != 1 || run.events[0].Type != "thread.started" || run.events[0].ThreadID != api.AgentIDs()[0] || run.last().Type != "turn.completed" {
			t.Errorf("%s: %d %+v agents=%v", name, run.code, run.events, api.AgentIDs())
		}
	}
	// When the agent cannot be read back, the failure names the chosen ID.
	api := testutil.NewCursorAPI(t, testKey)
	body := ""
	api.CreateBody = &body
	api.ReadError = &testutil.CursorAPIError{Status: 503, Code: "upstream_error", Message: "down"}
	run := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
	if run.code == 0 || len(api.AgentIDs()) != 1 || !strings.Contains(run.last().Message, api.AgentIDs()[0]) {
		t.Fatalf("unrecoverable create %d %+v", run.code, run.events)
	}
}

func TestHelperClassifiesAPIRefusals(t *testing.T) {
	for _, tc := range []struct {
		failure testutil.CursorAPIError
		code    string
		exit    int
		posts   int
	}{
		{testutil.CursorAPIError{Status: 400, Code: "repository_access", Message: "Cursor cannot access owner/project"}, DiagnosticRepoNotConnected, 1, 1},
		{testutil.CursorAPIError{Status: 400, Code: "integration_not_connected", Message: "connect GitHub"}, DiagnosticRepoNotConnected, 1, 1},
		{testutil.CursorAPIError{Status: 429, Code: "usage_limit_exceeded", Message: "usage limit reached"}, DiagnosticQuotaExhausted, 1, 1},
		{testutil.CursorAPIError{Status: 403, Code: "plan_required", Message: "free plan"}, DiagnosticAccessUnavailable, 1, 1},
		{testutil.CursorAPIError{Status: 400, Code: "invalid_model", Message: "unknown model"}, DiagnosticModelInvalid, 1, 1},
		{testutil.CursorAPIError{Status: 401, Code: "unauthorized", Message: "revoked key " + testKey}, DiagnosticAuthRequired, ExitAuthRequired, 1},
		{testutil.CursorAPIError{Status: 503, Code: "upstream_error", Message: "down"}, DiagnosticUpstreamError, 1, createAttempts},
	} {
		api := testutil.NewCursorAPI(t, testKey)
		for range createAttempts {
			api.CreateErrors = append(api.CreateErrors, tc.failure)
		}
		run := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
		if run.code != tc.exit || run.last().Type != "error" || run.last().DiagnosticCode != tc.code || run.last().APICode != tc.failure.Code || api.Count(http.MethodPost, "/v1/agents") != tc.posts {
			t.Errorf("%s: exit %d posts %d events %+v", tc.failure.Code, run.code, api.Count(http.MethodPost, "/v1/agents"), run.events)
		}
		if strings.Contains(run.last().Message, testKey) || (tc.code == DiagnosticAuthRequired && !strings.Contains(run.last().Message, "[redacted]")) {
			t.Errorf("%s: message not redacted: %q", tc.failure.Code, run.last().Message)
		}
	}
}

func TestHelperMissingKeyAndBadArguments(t *testing.T) {
	if run := runHelper(t, context.Background(), nil, "", "task", launchArgs...); run.code != ExitAuthRequired || run.last().DiagnosticCode != DiagnosticAuthRequired {
		t.Fatalf("missing key %d %+v", run.code, run.events)
	}
	if run := runHelper(t, context.Background(), nil, "", "", OpAuthStatus); run.code != ExitAuthRequired || run.last().Status != "auth_required" || run.last().Reason != "missing_api_key" {
		t.Fatalf("missing key status %d %+v", run.code, run.events)
	}
	for _, args := range [][]string{
		{OpLaunch, "--repo", "http://github.com/o/r", "-"},
		{OpLaunch, "--repo", "https://github.com/o/r"},
		{OpLaunch, "--repo", "https://github.com/o/r", "--repo", "https://github.com/o/r", "-"},
		{OpFollowUp, "--agent", "agent-1", "-"},
		{OpSnapshot, "--agent", "bc-00000000-0000-4000-8000-000000000001", "--run", "../x"},
		{"delete", "--agent", "bc-00000000-0000-4000-8000-000000000001"},
	} {
		if run := runHelper(t, context.Background(), nil, testKey, "task", args...); run.code != 2 || len(run.events) != 0 {
			t.Errorf("%v: %d %+v", args, run.code, run.events)
		}
	}
	if run := runHelper(t, context.Background(), nil, testKey, "  ", launchArgs...); run.code != 2 {
		t.Errorf("empty prompt %d", run.code)
	}
}

func TestHelperRunFailureAndRemoteCancel(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	api.FinalStatus = RunError
	run := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
	if run.code != 1 || run.events[0].Type != "thread.started" || run.last().Type != "turn.failed" || run.last().DiagnosticCode != DiagnosticRunFailed || run.last().Status != RunError {
		t.Fatalf("run error %d %+v", run.code, run.events)
	}

	api = testutil.NewCursorAPI(t, testKey)
	api.RunningPolls = 1000
	ctx, cancel := context.WithCancel(context.Background())
	api.OnRunPoll = func(poll int) {
		if poll == 2 {
			cancel()
		}
	}
	run = runHelper(t, ctx, api, testKey, "task", launchArgs...)
	if run.code != 130 || run.last().Status != RunCancelled || run.last().RemoteCancel != "requested" || api.Count(http.MethodPost, "/cancel") != 1 {
		t.Fatalf("cancel %d %+v cancels=%d", run.code, run.events, api.Count(http.MethodPost, "/cancel"))
	}
}

func TestHelperFollowUpStartsOneNewRun(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	api.Results = []string{"first", "second"}
	first := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
	agent := first.events[0].ThreadID
	run := runHelper(t, context.Background(), api, testKey, "next step", OpFollowUp, "--agent", agent, "-")
	if run.code != 0 || run.events[0].ThreadID != agent || run.events[0].RunID != "run-2" || run.events[2].Item.Text != "second" {
		t.Fatalf("follow-up %d %+v", run.code, run.events)
	}
	var body map[string]any
	for _, request := range api.Requests() {
		if request.Method == http.MethodPost && strings.HasSuffix(request.Path, "/runs") {
			body = request.Body
		}
	}
	if !reflect.DeepEqual(body, map[string]any{"prompt": map[string]any{"text": "next step"}}) {
		t.Fatalf("follow-up body %v", body)
	}

	api.Set(func(api *testutil.CursorAPI) {
		api.FollowUpError = &testutil.CursorAPIError{Status: 409, Code: "agent_busy", Message: "busy"}
	})
	if run := runHelper(t, context.Background(), api, testKey, "again", OpFollowUp, "--agent", agent, "-"); run.code != 1 || run.last().DiagnosticCode != DiagnosticAgentBusy {
		t.Fatalf("busy %d %+v", run.code, run.events)
	}
	api.Set(func(api *testutil.CursorAPI) {
		api.FollowUpError = &testutil.CursorAPIError{Status: 502, Code: "upstream_error", Message: "lost"}
	})
	if run := runHelper(t, context.Background(), api, testKey, "again", OpFollowUp, "--agent", agent, "-"); run.code != 1 || run.last().DiagnosticCode != DiagnosticFollowUpUncertain || api.Count(http.MethodPost, "/runs") != 3 {
		t.Fatalf("ambiguous follow-up must not be resent %d %+v", run.code, run.events)
	}
}

// Cancelling during a follow-up POST Cursor already accepted still finds the
// new run and cancels it inside the owner's 5s grace.
func TestHelperCancelledFollowUpCancelsTheAcceptedRun(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	agent := runHelper(t, context.Background(), api, testKey, "task", launchArgs...).events[0].ThreadID
	api.Set(func(api *testutil.CursorAPI) { api.HoldFollowUp, api.RunningPolls = true, 1000 })
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for api.Count(http.MethodPost, "/runs") == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	started := time.Now()
	run := runHelper(t, ctx, api, testKey, "next", OpFollowUp, "--agent", agent, "-")
	if elapsed := time.Since(started); elapsed > 4500*time.Millisecond {
		t.Fatalf("cancellation took %s", elapsed)
	}
	if run.code != 130 || run.last().RemoteCancel != "requested" || run.last().RunID != "run-2" || api.Count(http.MethodPost, "/run-2/cancel") != 1 {
		t.Fatalf("cancelled follow-up %d %+v", run.code, run.events)
	}
}

func TestHelperSnapshotAndAuthStatus(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	api.Branch = "cursor/fix"
	first := runHelper(t, context.Background(), api, testKey, "task", launchArgs...)
	run := runHelper(t, context.Background(), api, testKey, "", OpSnapshot, "--agent", first.events[0].ThreadID)
	if run.code != 0 || run.last().Type != "snapshot" || run.last().Status != RunFinished || run.last().AgentStatus != "IDLE" || run.last().Branches[0].Branch != "cursor/fix" {
		t.Fatalf("snapshot %d %+v", run.code, run.events)
	}
	if strings.Contains(run.stdout, "FINAL ANSWER") {
		t.Fatal("snapshot carried the answer")
	}
	if run := runHelper(t, context.Background(), api, testKey, "", OpAuthStatus); run.code != 0 || run.last().Status != "ok" || run.last().KeyKind != "user" || strings.Contains(run.stdout, "owner@example.com") {
		t.Fatalf("auth ok %d %s", run.code, run.stdout)
	}
	if run := runHelper(t, context.Background(), api, "crsr_wrong", "", OpAuthStatus); run.code != ExitAuthRequired || run.last().Reason != "invalid_api_key" {
		t.Fatalf("auth invalid %d %+v", run.code, run.events)
	}
}

func TestParseModelAndBaseURL(t *testing.T) {
	for model, want := range map[string]*ModelSelection{
		"":                      nil,
		"grok-4.7":              {ID: "grok-4.7"},
		"composer-2[fast=true]": {ID: "composer-2", Params: []ModelParam{{ID: "fast", Value: "true"}}},
		"claude-4.6-sonnet[context=1m, effort=high]": {ID: "claude-4.6-sonnet", Params: []ModelParam{{ID: "context", Value: "1m"}, {ID: "effort", Value: "high"}}},
	} {
		if got, err := ParseModel(model); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v %v", model, got, err)
		}
	}
	for _, model := range []string{"--flag", "a[b]", "a[b=c", "a[=c]", "a b"} {
		if _, err := ParseModel(model); err == nil {
			t.Errorf("accepted %q", model)
		}
	}
	for raw, ok := range map[string]bool{"https://api.cursor.com": true, "http://127.0.0.1:8080": true, "http://localhost:1": true, "http://api.example.com": false, "https://u:p@x.com": false, "https://x.com/path": false} {
		if allowedBaseURL(raw) != ok {
			t.Errorf("%s allowed=%v", raw, !ok)
		}
	}
}

func TestHelperRecoversCreatedAgentAfterAmbiguousThenNonAmbiguousFailure(t *testing.T) {
	api := testutil.NewCursorAPI(t, testKey)
	api.DropCreateResponse = true
	var postCount int
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/agents" {
			postCount++
			if postCount == 2 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"code":"usage_limit_exceeded","message":"limit reached"}`))
				return
			}
		}
		target := api.Server.URL + r.URL.RequestURI()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	var stdout, stderr bytes.Buffer
	env := map[string]string{KeyEnv: testKey, BaseURLEnv: proxy.URL, PollEnv: "10ms"}
	h := &Helper{
		Getenv: func(k string) string { return env[k] },
		Stdin:  strings.NewReader("task"),
		Stdout: &stdout,
		Stderr: &stderr,
		Sleep:  func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	code := h.Run(context.Background(), launchArgs)
	if code != 0 {
		t.Fatalf("expected recovery after ambiguous attempt + 429 retry, got code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if ids := api.AgentIDs(); len(ids) != 1 || !strings.Contains(stdout.String(), ids[0]) {
		t.Fatalf("expected single recovered agent, ids=%v stdout=%s", ids, stdout.String())
	}
}
