package main

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

func cloudFixture(t *testing.T, harness, origin, body string, pool bool) delegateFixture {
	t.Helper()
	f := newDelegateFixture(t, body)
	for _, args := range [][]string{{"init", "--quiet", "-b", "fixture/main"}, {"remote", "add", "origin", origin}} {
		if out, err := exec.Command("git", append([]string{"-C", f.root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	profile := config.Profile{AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{
		{Agent: harness, Model: "fixture-model", Family: "cloud-family"},
	}}}
	if harness != "cursor-cloud" {
		profile.Adapters = map[string]config.Adapter{harness: {Executable: filepath.Join(f.root, "cursor-agent"), Environment: "default-env"}}
	}
	if pool {
		profile.Capacity = &config.Capacity{Pools: map[string]config.CapacityPool{"cloud": {
			Policy: "drain_before_reset", Candidates: []config.CapacityCandidate{{Harness: harness, Model: "fixture-model", Account: "primary"}},
		}}}
	}
	cfg := config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": profile}}
	bodyJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, bodyJSON, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"`+harness+`","model":"fixture-model"}`)
	return f
}

// codexCloudJSONL is what `codex exec --cloud --json` prints for one completed cloud turn.
const codexCloudThread = "6b1b323c-e9dc-83ec-afaf-28589cd60159"

const codexCloudJSONL = `printf '%s\n' '{"type":"thread.started","thread_id":"` + codexCloudThread + `"}' '{"type":"turn.started"}' '{"type":"item.completed","item":{"type":"agent_message","text":"PRIVATE ANSWER"}}' '{"type":"turn.completed","usage":{}}'`

func TestCodexCloudLegacyPlanReplay(t *testing.T) {
	var plan model.DelegationNativePlan
	if err := json.Unmarshal([]byte(`{"argv":["codex","exec","--cloud","--json","-"],"prompt_delivery":"stdin","cloud":{"handoff_contract":"default"}}`), &plan); err != nil {
		t.Fatal(err)
	}
	binding := model.DelegationBinding{NativePlan: &plan}
	binding.Resolved.Harness = "codex-cloud"
	var buf bytes.Buffer
	if problem := writeDelegatePlan(output.Renderer{Mode: output.JSON, Writer: &buf}, binding, nil, "exec-abandon-abandon-abandon-abandon-abandon-aisle"); problem != nil {
		t.Fatal(problem)
	}
	const original = "\n\n---\nagentctl handoff contract:\n" +
		"Codex Cloud mounts .git read-only. Do not rely on git push or gh pr create.\n" +
		"In your final assistant message, summarize changes, verification and test results, and any patch or diff guidance needed to apply the work. agentctl returns this message via result --content or --wait --content.\n"
	footer, _ := json.Marshal(original)
	if !strings.Contains(buf.String(), `"handoff_footer":`+string(footer)) {
		t.Fatalf("legacy footer changed: %s", buf.String())
	}
}

func TestCodexCloudHandoffOptOut(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", "cat > prompt-stdin\n"+codexCloudJSONL, false)
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"handoff_contract":"none"}}`)
	if code, plan := f.invoke("exact prompt", "--plan"); code != 0 || !strings.Contains(plan, `"handoff_contract":"none"`) || strings.Contains(plan, "handoff_footer") {
		t.Fatalf("plan %d %s", code, plan)
	}
	code, out := f.invoke("exact prompt", "--wait")
	if code != 0 || string(mustRead(t, filepath.Join(f.root, "prompt-stdin"))) != "exact prompt" || !strings.Contains(out, `"requested":{"harness":"codex-cloud","model":"fixture-model"}`) || !strings.Contains(out, `"handoff_contract":"none"`) {
		t.Fatalf("opt-out %d %s", code, out)
	}
}

func TestCodexCloudHandoffChecksComposedSizeBeforeAdmission(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", "exit 3", false)
	prompt := strings.Repeat("x", maxPromptBytes-len(codexCloudHandoffFooter)+1)
	if code, out := f.invoke(prompt, "--detach"); code != 2 || !strings.Contains(out, "delegate_cloud_prompt_too_large") {
		t.Fatalf("oversized launch %d %.400s", code, out)
	}
	assertDelegateNoExecutionSideEffects(t, f)
}

func TestCloudOverridesExplainOmissionBeforeCatalogMatching(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", "exit 3", false)
	for _, field := range []string{"effort", "speed", "branch"} {
		f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"`+field+`":"high"}}`)
		code, out := f.invoke("task", "--plan")
		if code != 5 || !strings.Contains(out, "codex exec --cloud") || !strings.Contains(out, "selector.settings."+field) {
			t.Errorf("%s: %d %s", field, code, out)
		}
	}
	assertDelegateNoExecutionSideEffects(t, f)
}

func TestCodexCloudDelegation(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", `[ "$1/$2/$3/$4/$5/$6/$7/$8/$9/$#" = 'exec/--cloud/--env/override-env/--skip-git-repo-check/--json/-m/fixture-model/-/9' ] || exit 3
cat > prompt-stdin
`+codexCloudJSONL, false)
	code, plan := f.invoke("PRIVATE PROMPT", "--plan")
	if code != 0 || !strings.Contains(plan, `"exec","--cloud","--env","default-env","--skip-git-repo-check","--json","-m","fixture-model","-"`) || !strings.Contains(plan, `"prompt_delivery":"stdin"`) ||
		!strings.Contains(plan, `"cloud":{"repo":"owner/project","environment_id":"default-env","environment_key":"environment","handoff_contract":"default","progress_reminder":true}`) || !strings.Contains(plan, codexCloudCollection) {
		t.Fatalf("default plan %d %s", code, plan)
	}
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"environment":"override-env","branch":"review/one"}}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, "delegate_cloud_branch_unavailable") {
		t.Fatalf("branch override %d %s", code, out)
	}
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"environment":"override-env"}}`)
	code, plan = f.invoke("PRIVATE PROMPT", "--plan", "--detach")
	if code != 0 || !strings.Contains(plan, `"--env","override-env","--skip-git-repo-check","--json"`) || !strings.Contains(plan, "after the cloud turn ends") || strings.Contains(plan, "PRIVATE PROMPT") {
		t.Fatalf("plan %d %s", code, plan)
	}
	for _, path := range []string{f.journal, f.count, f.probe} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("plan created %s or stat failed: %v", path, err)
		}
	}
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 || !strings.Contains(out, `"session_id":"`+codexCloudThread+`"`) || strings.Contains(out, "PRIVATE PROMPT") || !strings.Contains(out, "PRIVATE ANSWER") ||
		!strings.Contains(out, `"environment_id":"override-env"`) || !strings.Contains(out, `"repo":"owner/project"`) {
		t.Fatalf("wait %d %s", code, out)
	}
	assertResultMatchesSchemaShape(t, plan, "delegate-result.schema.json", "cloud")
	var preview struct {
		Result struct {
			Contract string `json:"handoff_contract"`
			Footer   string `json:"handoff_footer"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(plan), &preview); err != nil || preview.Result.Contract != "default" || !strings.Contains(preview.Result.Footer, ".git read-only") || !strings.Contains(preview.Result.Footer, "git push or gh pr create") || !strings.Contains(preview.Result.Footer, "3 minutes (openai/codex#71581)") {
		t.Fatalf("handoff preview: %v %s", err, plan)
	}
	if got := string(mustRead(t, filepath.Join(f.root, "prompt-stdin"))); got != "PRIVATE PROMPT"+preview.Result.Footer {
		t.Fatalf("stdin differs from plan: %q", got)
	}
	assertCloudActions(t, out, codexCloudThread)
	if !strings.Contains(out, `"agentctl","continue"`) || !strings.Contains(out, `"--content"`) {
		t.Fatalf("completed cloud turn offers no continue or answer action: %s", out)
	}
	id, err := ids.ParseExecutionID(resultID(t, out))
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	execution, err := journal.GetExecution(context.Background(), id)
	journal.Close()
	if err != nil || execution.Workspace != nil || execution.CloudReceipt == nil || execution.CloudReceipt.SessionID != codexCloudThread || execution.CloudReceipt.SessionURL != "" {
		t.Fatalf("cloud execution = %+v, error = %v", execution, err)
	}
	if string(execution.Delegation.Requested) != `{"harness":"codex-cloud","model":"fixture-model"}` {
		t.Fatalf("rollback decoder would see new selector fields: %s", execution.Delegation.Requested)
	}
	frozen := execution.Delegation.NativePlan
	if frozen.Cloud == nil || *frozen.Cloud != (model.CloudTarget{Repo: "owner/project", EnvironmentID: "override-env", EnvironmentKey: explicitEnvironmentKey, HandoffContract: "default", ProgressReminder: true}) || !slices.Contains(frozen.Argv, "override-env") {
		t.Fatalf("launch overrides were not frozen: %+v", frozen)
	}
	if code, replay := f.invoke("PRIVATE PROMPT", "--plan"); code != 0 || !strings.Contains(replay, `"reused":true`) || !strings.Contains(replay, `"handoff_contract":"default"`) || !strings.Contains(replay, "3 minutes (openai/codex#71581)") {
		t.Fatalf("replayed contract %d %s", code, replay)
	}
	if receipt := execution.CloudReceipt; receipt.EnvironmentID != "override-env" || receipt.Repo != "owner/project" || receipt.Account != "" {
		t.Fatalf("receipt provenance: %+v", receipt)
	}
	// The cloud turn's last agent_message is the answer.
	code, answer := f.invoke("PRIVATE PROMPT", "--wait", "--content")
	if code != 0 || answer != "PRIVATE ANSWER" {
		t.Fatalf("content replay %d %q", code, answer)
	}
	for _, flags := range [][]string{{"--min-result-bytes", "1"}} {
		if code, out := f.invoke("PRIVATE PROMPT", append([]string{"--wait"}, flags...)...); code != 0 || !strings.Contains(out, "PRIVATE ANSWER") {
			t.Fatalf("replay with %v: %d %s", flags, code, out)
		}
	}
	code, replay := f.invoke("PRIVATE PROMPT", "--wait")
	launches, err := os.ReadFile(f.count)
	if code != 0 || !strings.Contains(replay, `"reused":true`) || err != nil || string(launches) != "launch\n" {
		t.Fatalf("replay %d %s, launches %q (%v)", code, replay, launches, err)
	}
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"environment":"different"}}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--wait"); code == 0 || !strings.Contains(out, `"code":"conflict"`) {
		t.Fatalf("changed overrides matched the old request: %d %s", code, out)
	}
}

func TestCodexCloudFailedTurnKeepsReceipt(t *testing.T) {
	started := `printf '%s\n' '{"type":"thread.started","thread_id":"` + codexCloudThread + `"}'`
	for _, tc := range []struct {
		name, body string
		flags      []string
	}{
		{"turn failed", started + `
printf '%s\n' '{"type":"turn.failed","error":{"message":"cloud said no"}}'`, []string{"--wait"}},
		{"deadline", started + "\nsleep 30", []string{"--wait", "--timeout", "2s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", tc.body, false)
			assertFailedCloudReceipt(t, f, tc.flags)
		})
	}
}

func assertFailedCloudReceipt(t *testing.T, f delegateFixture, flags []string) {
	t.Helper()
	code, out := f.invoke("PRIVATE PROMPT", flags...)
	if code == 0 || !strings.Contains(out, `"execution_id"`) {
		t.Fatalf("failed turn %d %s", code, out)
	}
	var failure struct {
		Error struct {
			Details struct {
				ExecutionID string `json:"execution_id"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &failure); err != nil {
		t.Fatal(err)
	}
	id, err := ids.ParseExecutionID(failure.Error.Details.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	execution, err := journal.GetExecution(context.Background(), id)
	journal.Close()
	// The cloud thread may still hold work, so a failed turn keeps its receipt.
	if err != nil || execution.CloudReceipt == nil || execution.CloudReceipt.SessionID != codexCloudThread {
		t.Fatalf("failed cloud execution = %+v, error = %v", execution, err)
	}
}

func TestCodexCloudPreflightRequiresEnvironment(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", "exit 5", false)
	var cfg config.Config
	data, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "codex")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	delete(cfg.Profiles["test"].Adapters, "codex-cloud")
	data, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, data, 0600); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("task", "--plan")
	if code != 2 || !strings.Contains(out, `"diagnostic_code":"delegate_cloud_environment_required"`) {
		t.Fatalf("missing environment %d: %s", code, out)
	}
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"environment":"request-env"}}`)
	code, out = f.invoke("task", "--plan")
	if code != 0 || !strings.Contains(out, `"--env","request-env"`) {
		t.Fatalf("request environment %d: %s", code, out)
	}
}

func TestCloudDelegationRejectsInvalidTargets(t *testing.T) {
	for _, harness := range []string{"codex-cloud", "cursor-cloud"} {
		t.Run(harness, func(t *testing.T) {
			f := cloudFixture(t, harness, "https://gitlab.com/owner/project.git", "exit 5", false)
			code, out := f.invoke("task", "--plan")
			// The saved Codex Cloud environment owns its repository, so only
			// cursor-cloud needs a GitHub origin.
			if harness == "codex-cloud" && code != 0 {
				t.Fatalf("codex-cloud read the local origin %d: %s", code, out)
			}
			if harness == "cursor-cloud" && (code == 0 || !strings.Contains(out, "delegate_cloud_repository_unavailable")) {
				t.Fatalf("invalid repo %d: %s", code, out)
			}
			code, out = f.invoke("task", "--authority", "multica", "--plan")
			if code == 0 || !strings.Contains(out, "delegate_multica_result_unavailable") {
				t.Fatalf("Multica %d: %s", code, out)
			}
		})
	}
	f := cloudFixture(t, "cursor-cloud", "git@github.com:owner/project", "exit 5", false)
	for _, tc := range []struct{ selector, diagnostic string }{
		{`{"model":"fixture-model"}`, "delegate_cloud_harness_required"},
		{`{"harness":"cursor-cloud","model":"unknown"}`, "delegate_no_matching_tuple"},
		{`{"harness":"cursor-cloud","model":"fixture-model","settings":{"branch":"bad..branch"}}`, "delegate_cloud_branch_unavailable"},
	} {
		f.selectRequest(t, tc.selector)
		if code, out := f.invoke("task"); code == 0 || !strings.Contains(out, tc.diagnostic) {
			t.Errorf("selector %s returned %d: %s", tc.selector, code, out)
		}
	}
}

func assertCloudActions(t *testing.T, raw, id string) {
	t.Helper()
	var doc output.SuccessDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	// Follow-up turns go through agentctl continue, which keeps the account.
	want := map[string][]string{
		"resume --cloud " + id: {"interactive terminal"},
	}
	for _, action := range doc.NextActions {
		if len(action.Argv) < 2 || !slices.Contains(action.Argv, "--cloud") {
			continue
		}
		command := strings.Join(action.Argv[1:], " ")
		conditions, ok := want[command]
		if !ok || !slices.Equal(action.Preconditions, conditions) || action.Mutates != (action.Argv[1] == "exec") {
			t.Fatalf("unexpected cloud action: %+v", action)
		}
		delete(want, command)
	}
	if len(want) != 0 {
		t.Fatalf("missing cloud actions %v: %s", want, raw)
	}
}

func TestCloudDelegateMaintenanceOnlyRunsForLaunch(t *testing.T) {
	for _, tc := range []struct {
		harness, selector string
		pool, maintenance bool
	}{
		{"cursor-cloud", `{"pool":"cloud"}`, true, true},
		{"cursor-cloud", `{"harness":"cursor-cloud","model":"fixture-model"}`, false, true},
		{"codex-cloud", `{"harness":"codex-cloud","model":"fixture-model"}`, false, true},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			if tc.harness == "cursor-cloud" {
				api := testutil.NewCursorAPI(t, cursorTestKey)
				t.Setenv(cursorcloud.KeyEnv, cursorTestKey)
				t.Setenv(cursorcloud.BaseURLEnv, api.Server.URL)
				t.Setenv(cursorcloud.PollEnv, "10ms")
			}
			f := cloudFixture(t, tc.harness, "git@github.com:owner/project", codexCloudJSONL, tc.pool)
			f.selectRequest(t, tc.selector)
			var stdout, stderr bytes.Buffer
			a := testApp(&stdout, &stderr)
			a.stdin = strings.NewReader("task")
			calls := 0
			a.updateNotice = func(context.Context, string, common) *output.Warning {
				calls++
				return nil
			}
			code := a.run(context.Background(), []string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin"})
			if code != 0 || (calls == 1) != tc.maintenance || calls > 1 {
				t.Fatalf("exit=%d maintenance=%d: %s", code, calls, stdout.String())
			}
		})
	}
}

func TestConfigSetProfileCodexCloudEnvironment(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "config.json")
	for _, step := range []struct {
		args []string
		want config.Adapter
	}{
		{[]string{"--adapter", "codex-cloud=/first/codex", "--environment", "env-1"}, config.Adapter{Executable: "/first/codex", Environment: "env-1"}},
		{[]string{"--adapter", "codex-cloud=/second/codex", "--replace"}, config.Adapter{Executable: "/second/codex", Environment: "env-1"}},
		{[]string{"--replace", "--environment", "env-2"}, config.Adapter{Executable: "/second/codex", Environment: "env-2"}},
	} {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		args := append([]string{"--config", path, "config", "set-profile", "--name", "cloud"}, step.args...)
		if code := a.run(context.Background(), args); code != 0 {
			t.Fatalf("exit %d: %s", code, stdout.String())
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Profiles["cloud"].Adapters["codex-cloud"]; !reflect.DeepEqual(got, step.want) {
			t.Fatalf("adapter=%+v want %+v", got, step.want)
		}
	}
}

func TestConfigSetProfileCodexCloudEnvironmentPreservesProfile(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "config.json")
	raw := `{
  "schema_version": 1,
  "default_profile": "work",
  "profiles": {
    "work": {
      "adapters": {
        "cursor": { "executable": "/usr/local/bin/cursor-agent" },
        "codex-cloud": { "executable": "/usr/local/bin/codex", "environment": "env-1" }
      },
      "multica": {
        "executable": "/usr/local/bin/multica",
        "server_url": "https://multica.example.com",
        "app_url": "https://app.multica.example.com",
        "profile": "work",
        "workspace_id": "ws-1"
      },
      "route": {
        "hosts": {
          "studio": "dev@studio"
        }
      },
      "capacity": {
        "pools": {
          "local": {
            "candidates": [{ "harness": "cursor", "account": "default", "model": "fixture-model" }]
          }
        }
      }
    }
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	code := a.run(context.Background(), []string{"--config", path, "config", "set-profile", "--name", "work", "--environment", "env-2", "--replace"})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stdout.String())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Profiles["work"]
	if !reflect.DeepEqual(got.Adapters["codex-cloud"], config.Adapter{Executable: "/usr/local/bin/codex", Environment: "env-2"}) {
		t.Fatalf("codex-cloud=%+v", got.Adapters["codex-cloud"])
	}
	if !reflect.DeepEqual(got.Adapters["cursor"], config.Adapter{Executable: "/usr/local/bin/cursor-agent"}) {
		t.Fatalf("cursor adapter lost: %+v", got.Adapters)
	}
	if got.Multica == nil || got.Multica.WorkspaceID != "ws-1" {
		t.Fatalf("multica lost: %+v", got.Multica)
	}
	if got.Route == nil || got.Route.Hosts["studio"] != "dev@studio" {
		t.Fatalf("route lost: %+v", got.Route)
	}
	if got.Capacity == nil || len(got.Capacity.Pools["local"].Candidates) != 1 {
		t.Fatalf("capacity lost: %+v", got.Capacity)
	}
}

func TestCodexCloudActionsSkipLegacyTaskReceipts(t *testing.T) {
	binding := &model.DelegationBinding{Resolved: model.DelegationTarget{Harness: "codex-cloud"}, NativePlan: &model.DelegationNativePlan{Argv: []string{"codex", "exec", "--cloud"}}}
	if actions := cloudActions(binding, &model.CloudReceipt{SessionID: "task_e_fixture"}, ""); actions != nil {
		t.Fatalf("legacy task receipt got thread actions: %+v", actions)
	}
	if actions := cloudActions(binding, &model.CloudReceipt{SessionID: codexCloudThread}, ""); len(actions) != 1 {
		t.Fatalf("thread receipt actions: %+v", actions)
	}
}
