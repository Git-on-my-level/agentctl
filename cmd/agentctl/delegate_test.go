package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

type delegateFixture struct{ root, config, journal, request, count, probe string }

func newDelegateFixture(t *testing.T, body string) delegateFixture {
	t.Helper()
	root := t.TempDir()
	// Config and journal paths intentionally reject symlinked parents. Keep
	// only those operational paths canonical; retain the default TMPDIR
	// spelling for cwd and prompt coverage.
	operationalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	f := delegateFixture{root: root, config: filepath.Join(operationalRoot, "config.json"), journal: filepath.Join(operationalRoot, "state", "journal.db"), request: filepath.Join(root, "request.json"), count: filepath.Join(root, "launches"), probe: filepath.Join(root, "probes")}
	// Paths are fixture-generated and shell-quoted, never caller-controlled prompts.
	script := "#!/bin/sh\nif [ \"$1\" = '--version' ]; then\n echo probe >> '" + f.probe + "'\n echo 2026.09.10\n exit 0\nfi\n" + cloudAuthStatusScript + "echo launch >> '" + f.count + "'\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(root, "cursor-agent"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.configure(t, "cursor-grok-4.6-high")
	f.selectRequest(t, `{"family":"grok"}`)
	return f
}
func (f delegateFixture) configure(t *testing.T, model string) {
	t.Helper()
	value := map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": map[string]any{
		"adapters":          map[string]any{"cursor": map[string]any{"executable": filepath.Join(f.root, "cursor-agent")}},
		"route":             map[string]any{"this_host": "workstation", "hosts": map[string]string{"remote": "other-workstation"}},
		"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "cursor", "family": "grok", "version": "4.6", "model": model, "speed": "regular", "default": true}}},
	}}}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func (f delegateFixture) selectRequest(t *testing.T, selector string) {
	t.Helper()
	if err := os.WriteFile(f.request, []byte(`{"schema_version":1,"request_key":"test-work-1","selector":`+selector+`}`), 0600); err != nil {
		t.Fatal(err)
	}
}
func (f delegateFixture) invoke(prompt string, extra ...string) (int, string) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.stdin = strings.NewReader(prompt)
	args := []string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin"}
	args = append(args, extra...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code := a.run(ctx, args)
	return code, stdout.String()
}

const delegateSuccessScript = `printf '%s\n' '{"type":"system","subtype":"init","session_id":"delegate-test"}' '{"type":"result","subtype":"success","is_error":false,"result":"verified answer"}'`

func TestClaudeCodeDelegatePermissionPlan(t *testing.T) {
	for _, grant := range []bool{false, true} {
		f := newDelegateFixture(t, delegateSuccessScript)
		path := filepath.Join(f.root, "cursor-agent")
		cfg := config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
			Adapters:         map[string]config.Adapter{"claude-code": {Executable: path}},
			Delegation:       &config.DelegationPolicy{UnattendedCodingPermissions: grant},
			AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "claude-code", Model: "opus[1m]", Family: "opus", Effort: "high"}}},
		}}}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.config, data, 0600); err != nil {
			t.Fatal(err)
		}
		f.selectRequest(t, `{"family":"opus"}`)
		code, out := f.invoke("private-task-token", "--plan")
		wantPermissions := `"permissions":"constrained"`
		if grant {
			wantPermissions = `"permissions":"full"`
		}
		if code != 0 || !strings.Contains(out, wantPermissions) || strings.Contains(out, `"--permission-mode","bypassPermissions"`) != grant || !strings.Contains(out, `"opus[1m]"`) || !strings.Contains(out, `"prompt_delivery":"stream"`) || strings.Contains(out, "private-task-token") {
			t.Fatalf("grant=%v exit=%d output=%s", grant, code, out)
		}
		if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
			t.Fatalf("plan created journal: %v", err)
		}
		// Refuse read_only before even probing a binary; no plan-mode claim.
		if err := os.Remove(f.probe); err != nil {
			t.Fatal(err)
		}
		f.selectRequest(t, `{"family":"opus","settings":{"access":"read_only"}}`)
		code, out = f.invoke("private-task-token", "--plan")
		if code != 5 || !strings.Contains(out, "access_unavailable") || !strings.Contains(out, "edits and shell writes in --print") {
			t.Fatalf("read_only exit=%d output=%s", code, out)
		}
		if _, err := os.Stat(f.probe); !os.IsNotExist(err) {
			t.Fatalf("refused read_only probed executable: %v", err)
		}
	}
}

func TestClaudeCodeDelegateAutoCompactWindow(t *testing.T) {
	script := `printf '%s' "$CLAUDE_CODE_AUTO_COMPACT_WINDOW" > "$(dirname "$0")/window"
` + delegateSuccessScript
	f := newDelegateFixture(t, script)
	path := filepath.Join(f.root, "cursor-agent")
	cfg := config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
		Adapters:         map[string]config.Adapter{"claude-code": {Executable: path}},
		AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "claude-code", Model: "opus[1m]", Family: "opus"}}},
	}}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, data, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"family":"opus","settings":{"auto_compact_window":"300k"}}`)
	code, out := f.invoke("private-task-token", "--plan")
	if code != 0 || !strings.Contains(out, `"CLAUDE_CODE_AUTO_COMPACT_WINDOW=300000"`) || !strings.Contains(out, `"auto_compact_window":"300000"`) || strings.Contains(out, `"300k"`) {
		t.Fatalf("plan exit=%d output=%s", code, out)
	}
	f.selectRequest(t, `{"family":"opus","settings":{"auto_compact_window":"300"}}`)
	code, out = f.invoke("private-task-token", "--plan")
	if code == 0 || !strings.Contains(out, "invalid_auto_compact_window") {
		t.Fatalf("small window exit=%d output=%s", code, out)
	}
	f.selectRequest(t, `{"family":"opus","settings":{"auto_compact_window":"300k"}}`)
	code, out = f.invoke("private-task-token", "--wait")
	if code != 0 {
		t.Fatalf("wait exit=%d output=%s", code, out)
	}
	got, err := os.ReadFile(filepath.Join(f.root, "window"))
	if err != nil || string(got) != "300000" {
		t.Fatalf("native process saw window %q, err %v", got, err)
	}
}

func TestDelegateLabelNamesTheViolatedRule(t *testing.T) {
	_, problem := parseDelegate([]string{"--request-file", "request.json", "--prompt-file", "prompt.md", "--label", "ecoopt-20261013", "--label", "grok-impl", "--label", "A-agentctl"})
	if problem == nil || problem.Details["diagnostic_code"] != "delegate_invalid_label" || problem.Details["index"] != 2 || problem.Details["rule"] != "pattern" || !strings.Contains(problem.Message, "index 2") || !strings.Contains(problem.Message, runLabelPatternText) {
		t.Fatalf("%v", problem)
	}
	_, problem = parseDelegate([]string{"--request-file", "request.json", "--prompt-file", "prompt.md", "--label", "grok-impl", "--label", "grok-impl"})
	if problem == nil || problem.Details["rule"] != "duplicate" || problem.Details["index"] != 1 || !strings.Contains(problem.Message, "duplicates") {
		t.Fatalf("%v", problem)
	}
	args := []string{"--request-file", "request.json", "--prompt-file", "prompt.md"}
	for i := 0; i < 17; i++ {
		args = append(args, "--label", "label-"+string(rune('a'+i)))
	}
	_, problem = parseDelegate(args)
	if problem == nil || problem.Details["rule"] != "limit" || problem.Details["index"] != 16 || !strings.Contains(problem.Message, "16 distinct exact labels") {
		t.Fatalf("%v", problem)
	}
}

func TestParseRunLabelNamesTheViolatedRule(t *testing.T) {
	_, problem := parseRun([]string{"--label", "A-agentctl", "--", "echo"})
	if problem == nil || problem.Details["diagnostic_code"] != "run_invalid_label" || problem.Details["index"] != 0 || problem.Details["rule"] != "pattern" || !strings.Contains(problem.Message, "index 0") || !strings.Contains(problem.Message, runLabelPatternText) {
		t.Fatalf("%v", problem)
	}
	_, problem = parseRun([]string{"--label", "grok-impl", "--label", "grok-impl", "--", "echo"})
	if problem == nil || problem.Details["rule"] != "duplicate" || problem.Details["index"] != 1 || !strings.Contains(problem.Message, "duplicates") {
		t.Fatalf("%v", problem)
	}
	args := []string{}
	for i := 0; i < 17; i++ {
		args = append(args, "--label", "label-"+string(rune('a'+i)))
	}
	args = append(args, "--", "echo")
	_, problem = parseRun(args)
	if problem == nil || problem.Details["rule"] != "limit" || problem.Details["index"] != 16 || !strings.Contains(problem.Message, "16 distinct exact labels") {
		t.Fatalf("%v", problem)
	}
}

func TestDelegatePlanNoMutationOrPromptLeak(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	code, out := f.invoke("private-task-token", "--plan")
	if code != 0 {
		t.Fatalf("exit=%d %s", code, out)
	}
	if strings.Contains(out, "private-task-token") || !strings.Contains(out, `"model":"cursor-grok-4.6-high"`) || !strings.Contains(out, `"side_effect_class":"read_only"`) {
		t.Fatal(out)
	}
	for _, p := range []string{f.journal, filepath.Dir(f.journal), f.count} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("plan created %s: %v", p, err)
		}
	}
}

func TestOpenClawPreferenceBuildsLocalDelegatePlan(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	path := filepath.Join(f.root, "openclaw")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'OpenClaw 2026.6.10 (aa69b12)'; else printf '%s\\n' '{\"payloads\":[{\"text\":\"verified answer\"}]}'; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	profile := map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": map[string]any{
		"adapters":          map[string]any{"openclaw": map[string]any{"executable": path}},
		"route":             map[string]any{"this_host": "workstation"},
		"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "openclaw", "model": "xai/grok-4.3", "family": "grok", "speed": "regular", "default": true}}},
	}}}
	data, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, data, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"model":"xai/grok-4.3"}`)
	code, out := f.invoke("private-task-token", "--plan")
	if code != 0 || !strings.Contains(out, `"openclaw"`) || !strings.Contains(out, `"--local"`) || !strings.Contains(out, `"--json"`) || strings.Contains(out, "private-task-token") {
		t.Fatalf("exit=%d output=%s", code, out)
	}
	code, out = f.invoke("private-task-token", "--wait", "--content")
	if code != 0 || out != "verified answer" {
		t.Fatalf("wait exit=%d output=%s", code, out)
	}

}
func TestDelegateWaitReplayAndConflict(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	code, out := f.invoke("private-task-token", "--wait")
	if code != 0 || !strings.Contains(out, `"text":"verified answer"`) || !strings.Contains(out, `"reused":false`) {
		t.Fatalf("exit=%d %s", code, out)
	}
	if strings.Contains(out, "private-task-token") {
		t.Fatal("prompt leaked")
	}
	f.configure(t, "changed-default")
	code, out = f.invoke("private-task-token", "--wait")
	if code != 0 || !strings.Contains(out, `"reused":true`) || !strings.Contains(out, `"model":"cursor-grok-4.6-high"`) {
		t.Fatalf("replay exit=%d %s", code, out)
	}
	code, out = f.invoke("private-task-token", "--wait", "--content")
	if code != 0 || out != "verified answer" {
		t.Fatalf("content exit=%d %s", code, out)
	}
	code, out = f.invoke("different-task", "--wait")
	if code != output.ExitCodeFor(output.CodeConflict) {
		t.Fatalf("conflict exit=%d %s", code, out)
	}
	launches, _ := os.ReadFile(f.count)
	if string(launches) != "launch\n" {
		t.Fatalf("launches=%q", launches)
	}
	raw, _ := os.ReadFile(f.journal)
	if bytes.Contains(raw, []byte("private-task-token")) {
		t.Fatal("prompt in journal")
	}
}
func TestDelegateConcurrentSameKeyLaunchesOnce(t *testing.T) {
	f := newDelegateFixture(t, "sleep 1\n"+delegateSuccessScript)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	outs := make([]string, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i], outs[i] = f.invoke("same task", "--wait") }(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != 0 {
			t.Fatalf("call %d exit=%d %s", i, code, outs[i])
		}
	}
	launches, _ := os.ReadFile(f.count)
	if string(launches) != "launch\n" {
		t.Fatalf("launches=%q", launches)
	}
	if strings.Count(strings.Join(outs, ""), `"reused":true`) != 1 {
		t.Fatalf("replay receipts=%v", outs)
	}
}
func TestDelegateRejectsConstraintsBeforeProbe(t *testing.T) {
	for _, selector := range []string{`{"family":"grok","version":"4.5"}`, `{"family":"grok","harness":"codex"}`, `{"family":"grok","settings":{"speed":"fast"}}`, `{"family":"grok","host":"unconfigured"}`, `{"family":"grok","unknown":"x"}`, `{"family":"grok","family":"grok"}`, `{"Family":"grok"}`} {
		t.Run(selector, func(t *testing.T) {
			f := newDelegateFixture(t, delegateSuccessScript)
			f.selectRequest(t, selector)
			code, out := f.invoke("task", "--wait")
			if code == 0 {
				t.Fatal(out)
			}
			for _, p := range []string{f.count, f.probe, f.journal} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Fatalf("rejection touched %s", p)
				}
			}
		})
	}
}
func TestDelegateWaitRequiresSuccessfulNonemptyAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"failed", `printf '%s\n' '{"type":"result","subtype":"error","is_error":true,"result":"failed"}'; exit 1`, output.ExitCodeFor(output.CodeExecutionFailed)},
		{"empty", `printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":""}'`, output.ExitCodeFor(output.CodeExecutionFailed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDelegateFixture(t, tc.body)
			code, out := f.invoke("task", "--wait")
			if code != tc.want || !strings.Contains(out, `"execution_id":"exec-`) {
				t.Fatalf("exit=%d want=%d %s", code, tc.want, out)
			}
		})
	}
}

func TestDelegateDefaultsToLocalWithoutHostSetup(t *testing.T) {
	for _, selector := range []string{"", "local", " LOCAL "} {
		host, local, err := resolveDelegateHost(selector, config.Profile{})
		if err != nil || host != "local" || !local {
			t.Fatalf("selector=%q host=%q local=%v err=%v", selector, host, local, err)
		}
	}
}

func TestDelegateExpiredOwnerNeverRelaunches(t *testing.T) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	seconds := 30
	e := model.Execution{State: model.StateRunning, Liveness: model.LivenessAlive, CreatedAt: time.Now(), Observation: model.Observation{ObservedAt: time.Now().Add(-time.Minute), FreshForSeconds: &seconds}}
	problem := a.collectDelegation(context.Background(), output.Renderer{Writer: &stdout}, common{}, e, delegateOptions{wait: true}, true)
	if problem == nil || problem.Code != output.CodeExecutionUnknown {
		t.Fatalf("error=%v", problem)
	}
}

func TestDelegateEquivalentSpellingReplaysOriginal(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	code, out := f.invoke("task", "--wait")
	if code != 0 {
		t.Fatalf("exit=%d %s", code, out)
	}
	f.selectRequest(t, `{"family":" GROK "}`)
	code, out = f.invoke("task", "--wait")
	if code != 0 || !strings.Contains(out, `"reused":true`) {
		t.Fatalf("exit=%d %s", code, out)
	}
}

func TestDelegateReplayPlanKeepsFrozenRecipePrivate(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	code, out := f.invoke("private-task-token", "--wait")
	if code != 0 {
		t.Fatal(out)
	}
	f.configure(t, "changed-default")
	code, out = f.invoke("private-task-token", "--plan")
	if code != 0 || !strings.Contains(out, `"source":"frozen_admission"`) || !strings.Contains(out, `"argv":[`) || strings.Contains(out, "changed-default") || strings.Contains(out, "private-task-token") {
		t.Fatalf("exit=%d %s", code, out)
	}
	var receipt struct {
		Result struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &receipt); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"--journal", f.journal, "status", receipt.Result.ID}); code != 0 {
		t.Fatal(stdout.String())
	}
	if strings.Contains(stdout.String(), f.root) || strings.Contains(stdout.String(), `"native_plan"`) {
		t.Fatalf("private recipe in normal status: %s", stdout.String())
	}
}

func TestDelegatePlanRejectsCollectionFlags(t *testing.T) {
	for _, extra := range [][]string{{"--plan", "--wait"}, {"--plan", "--wait", "--content"}, {"--plan", "--wait", "--require-result-source", "assistant"}} {
		args := append([]string{"--request-file", "request.json", "--prompt-stdin"}, extra...)
		if _, err := parseDelegate(args); err == nil {
			t.Fatalf("accepted %v", extra)
		}
	}
}

func TestDelegateHarnessAliasesUseCanonicalExecutable(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	f.selectRequest(t, `{"harness":"cursor-agent","family":"grok"}`)
	code, out := f.invoke("task", "--wait")
	if code != 0 || !strings.Contains(out, `"harness":"cursor"`) {
		t.Fatalf("exit=%d %s", code, out)
	}
}

func TestDelegateConcurrentFailedProbeRecoversAdmission(t *testing.T) {
	f := newDelegateFixture(t, "sleep 1\n"+delegateSuccessScript)
	barrier := filepath.Join(f.root, "probe-started")
	failing := filepath.Join(f.root, "cursor-failing-probe")
	script := "#!/bin/sh\nif [ \"$1\" = '--version' ]; then\n touch '" + barrier + "'\n while [ ! -f '" + f.count + "' ]; do sleep 0.02; done\n exit 1\nfi\nexit 99\n"
	if err := os.WriteFile(failing, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	other := f
	other.config = filepath.Join(filepath.Dir(f.config), "other-config.json")
	raw, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte(filepath.Join(f.root, "cursor-agent")), []byte(failing))
	if err := os.WriteFile(other.config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		code int
		out  string
	}
	done := make(chan answer, 1)
	go func() { code, out := other.invoke("same task", "--wait"); done <- answer{code, out} }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(barrier); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("probe did not begin")
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, out := f.invoke("same task", "--wait")
	if code != 0 {
		t.Fatalf("winner exit=%d %s", code, out)
	}
	reply := <-done
	if reply.code != 0 || !strings.Contains(reply.out, `"reused":true`) {
		t.Fatalf("loser exit=%d %s", reply.code, reply.out)
	}
	launches, _ := os.ReadFile(f.count)
	if string(launches) != "launch\n" {
		t.Fatalf("launches=%q", launches)
	}
}

func TestZCodeModelEnvironmentAndReplay(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inherited string
		model     string
		selector  string
	}{
		{"flash_overrides_base", "glm-5.3", "glm-5.3-flash", "glm-5.3-flash"},
		{"base_clears_flash", "glm-5.3-flash", "glm-5.3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Reviewed recipe selectors must override the conflicting parent.
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ZCODE_PERSONAL_PROVIDER_CONFIG_FILE", "")
			t.Setenv("ZCODE_MODEL", tc.inherited)
			f := newDelegateFixture(t, delegateSuccessScript)
			native := filepath.Join(f.root, "zcode")
			script := `#!/bin/sh
if [ "$1" = --version ]; then echo 0.16.9; exit 0; fi
printf '{"sessionId":"sess_env_test","turnId":"turn_env_test","response":"selector=%s"}\n' "$ZCODE_MODEL"
`
			if err := os.WriteFile(native, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			value := map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": map[string]any{
				"adapters":          map[string]any{"zcode": map[string]any{"executable": native}},
				"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "zcode", "family": "glm", "model": "zai/" + tc.model, "use_for": "alias:glm"}}},
			}}}
			data, _ := json.Marshal(value)
			if err := os.WriteFile(f.config, data, 0600); err != nil {
				t.Fatal(err)
			}
			f.selectRequest(t, `{"family":"glm"}`)
			wantEnv := `"env":["ZCODE_MODEL=` + tc.selector + `"]`
			code, plan := f.invoke("reply with model", "--plan")
			if code != 0 || !strings.Contains(plan, wantEnv) {
				t.Fatalf("plan exit=%d %s", code, plan)
			}
			code, out := f.invoke("reply with model", "--wait")
			if code != 0 || !strings.Contains(out, `"text":"selector=`+tc.selector+`"`) {
				t.Fatalf("delegate exit=%d %s", code, out)
			}
			t.Setenv("ZCODE_MODEL", "wrong-inherited-model")
			code, out = f.invoke("reply with model", "--plan")
			if code != 0 || !strings.Contains(out, wantEnv) || !strings.Contains(out, "frozen_admission") {
				t.Fatalf("replay exit=%d %s", code, out)
			}
		})
	}
}

func TestCursorReadOnlyTrustGrantPreflightsBeforeLaunch(t *testing.T) {
	for _, grant := range []bool{false, true} {
		t.Run(jsonBool(grant), func(t *testing.T) {
			f := newDelegateFixture(t, delegateSuccessScript)
			cfg := config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
				Adapters:         map[string]config.Adapter{"cursor": {Executable: filepath.Join(f.root, "cursor-agent")}},
				Delegation:       &config.DelegationPolicy{CursorWorkspaceTrust: grant, UnattendedCodingPermissions: true},
				AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "cursor", Model: "grok-4.7-high", Family: "grok"}}},
			}}}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.config, data, 0600); err != nil {
				t.Fatal(err)
			}
			f.selectRequest(t, `{"family":"grok","settings":{"access":"read_only"}}`)
			code, out := f.invoke("private-task-token", "--plan")
			if grant {
				if code != 0 || !strings.Contains(out, `"--trust"`) || !strings.Contains(out, `"--mode","ask"`) || strings.Contains(out, `"--force"`) {
					t.Fatalf("exit=%d %s", code, out)
				}
			} else {
				if code != 5 || !strings.Contains(out, "workspace_trust_required") || !strings.Contains(out, "delegation.cursor_workspace_trust") {
					t.Fatalf("exit=%d %s", code, out)
				}
				if _, err := os.Stat(f.probe); !os.IsNotExist(err) {
					t.Fatalf("refusal probed binary: %v", err)
				}
			}
			for _, path := range []string{f.count, f.journal} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("plan launched or created journal: %s %v", path, err)
				}
			}
		})
	}
}

func TestZCodeReadOnlyPlanReportsConstraintsBeforeWriting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZCODE_MODEL", "")
	t.Setenv("ZCODE_PERSONAL_PROVIDER_CONFIG_FILE", "")
	provider := filepath.Join(home, ".zcode", "cli", "provider_config.json")
	if err := os.MkdirAll(filepath.Dir(provider), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(provider, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(cwd, "zcode")
	if err := os.WriteFile(native, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 0.17.0; exit 0; fi\nprintf '%s\\n' '{\"sessionId\":\"s\",\"turnId\":\"t\",\"response\":\"ok\"}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(cwd, "config.json")
	requestPath := filepath.Join(cwd, "request.json")
	journal := filepath.Join(cwd, "state", "journal.db")
	cfg := map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": map[string]any{
		"adapters":          map[string]any{"zcode": map[string]any{"executable": native}},
		"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "zcode", "family": "glm", "model": "zai/glm-5.3", "use_for": "alias:glm"}}},
	}}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(requestPath, []byte(`{"schema_version":1,"request_key":"ro-plan","selector":{"family":"glm","settings":{"access":"read_only"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	invoke := func() (int, string) {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.stdin = strings.NewReader("judge these trees")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		code := a.run(ctx, []string{"--config", configPath, "--journal", journal, "delegate", "--cwd", cwd, "--request-file", requestPath, "--prompt-stdin", "--plan"})
		return code, stdout.String() + stderr.String()
	}
	code, out := invoke()
	if code != 0 || !strings.Contains(out, `"launch_constraints":{"applies":true,"occupies":"project_config_slot"}`) {
		t.Fatalf("plan exit=%d %s", code, out)
	}
	if _, err := os.Lstat(filepath.Join(cwd, ".zcode", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("plan wrote the profile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".env"), []byte("ZCODE_STORAGE_DIR=/tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out = invoke()
	if code != 5 || !strings.Contains(out, `"diagnostic_code":"zcode_read_only_dotenv_present"`) || !strings.Contains(out, `"reason":"dotenv"`) {
		t.Fatalf("refusal exit=%d %s", code, out)
	}
	if _, err := os.Lstat(filepath.Join(cwd, ".zcode", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("refused plan wrote the profile: %v", err)
	}
}
