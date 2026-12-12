package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// cloudAccountsFixture is a codex-cloud pool with two accounts. Each account
// has its own launcher and its own per-repository environment map, so a test
// can prove which account ran, with which environment, and that a follow-up
// turn stays on that account.
type cloudAccountsFixture struct {
	delegateFixture
	facts string
	ran   string
}

// codexCloudAccountScript answers a first turn and a resumed turn. It records
// the account and argv it ran with, and refuses a prompt not on stdin.
func codexCloudAccountScript(account, ran string) string {
	return `#!/bin/sh
if [ "$1" = '--version' ]; then echo 0.177.1; exit 0; fi
` + cloudAuthStatusScript + `prompt=$(cat)
[ -n "$prompt" ] || exit 9
echo "` + account + ` $*" >> '` + ran + `'
if [ "$2" = resume ]; then
  case "$prompt" in *"agentctl handoff contract"*) exit 8 ;; esac
  [ "$3/$4/$5/$6/$7/$8/$#" = '--cloud/--skip-git-repo-check/--json/` + codexCloudThread + `/-//7' ] || exit 7
  answer="resumed by ` + account + `"
else
  answer="first by ` + account + `"
fi
printf '%s\n' '{"type":"thread.started","thread_id":"` + codexCloudThread + `"}' '{"type":"turn.started"}' "{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"$answer\"}}" '{"type":"turn.completed","usage":{}}'
`
}

func newCloudAccountsFixture(t *testing.T, origin string, environments map[string]map[string]string) cloudAccountsFixture {
	t.Helper()
	f := cloudAccountsFixture{delegateFixture: newDelegateFixture(t, "exit 5")}
	f.facts = filepath.Join(f.root, "capacity.json")
	f.ran = filepath.Join(f.root, "ran")
	if origin != "" {
		for _, args := range [][]string{{"init", "--quiet", "-b", "fixture/main"}, {"remote", "add", "origin", origin}} {
			if out, err := exec.Command("git", append([]string{"-C", f.root}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	var candidates []any
	for _, account := range []string{"codex", "codex-2"} {
		path := filepath.Join(f.root, account)
		if err := os.WriteFile(path, []byte(codexCloudAccountScript(account, f.ran)), 0700); err != nil {
			t.Fatal(err)
		}
		candidate := map[string]any{"harness": "codex-cloud", "model": "fixture-model", "account": account, "executable": path}
		if environments[account] != nil {
			candidate["environments"] = environments[account]
		}
		candidates = append(candidates, candidate)
	}
	cfg := map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": map[string]any{
		// The adapter environment belongs to the default login only; a
		// multi-account pool must never borrow it for another account.
		"adapters":          map[string]any{"codex-cloud": map[string]any{"executable": filepath.Join(f.root, "codex"), "environments": map[string]string{"default": "adapter-default-env"}}},
		"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "codex-cloud", "model": "fixture-model", "family": "cloud-family"}}},
		"capacity":          map[string]any{"file": f.facts, "pools": map[string]any{"cloud-codex": map[string]any{"candidates": candidates}}},
	}}}
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"pool":"cloud-codex"}`)
	return f
}

func (f cloudAccountsFixture) writeFacts(t *testing.T, used map[string]float64) {
	t.Helper()
	var accounts []string
	for id, ratio := range used {
		accounts = append(accounts, fmt.Sprintf(`{"id":%q,"windows":[{"name":"weekly","used_ratio":%v}]}`, id, ratio))
	}
	body := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[%s]}`, time.Now().UTC().Format(time.RFC3339), strings.Join(accounts, ","))
	if err := os.WriteFile(f.facts, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

type cloudPlan struct {
	Result struct {
		Cloud struct {
			Repo           string `json:"repo"`
			EnvironmentID  string `json:"environment_id"`
			EnvironmentKey string `json:"environment_key"`
			Account        string `json:"account"`
		} `json:"cloud"`
		Capacity struct {
			Account    string `json:"account"`
			Considered []struct {
				Account string `json:"account"`
			} `json:"considered"`
		} `json:"capacity"`
		Native struct {
			Argv []string `json:"argv"`
		} `json:"native"`
	} `json:"result"`
	Warnings []struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	} `json:"warnings"`
}

func (f cloudAccountsFixture) plan(t *testing.T) cloudPlan {
	t.Helper()
	code, out := f.invoke("PRIVATE PROMPT", "--plan")
	if code != 0 {
		t.Fatalf("plan exit=%d %s", code, out)
	}
	var plan cloudPlan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

func (p cloudPlan) env() string {
	for i, arg := range p.Result.Native.Argv {
		if arg == "--env" && i+1 < len(p.Result.Native.Argv) {
			return p.Result.Native.Argv[i+1]
		}
	}
	return ""
}

func (p cloudPlan) warned(code, account string) bool {
	for _, warning := range p.Warnings {
		if warning.Code == code && warning.Details["account"] == account {
			return true
		}
	}
	return false
}

var twoAccountEnvironments = map[string]map[string]string{
	"codex":   {"Owner/Project": "codex-project-env", "default": "codex-default-env"},
	"codex-2": {"other/tool": "codex2-tool-env", "project": "codex2-project-env"},
}

// The target repository filters accounts before capacity ranks them: an
// account without an environment for it is skipped even when it has the most
// headroom, and each account launches with its own environment.
func TestCloudPoolFiltersAccountsByRepositoryEnvironment(t *testing.T) {
	f := newCloudAccountsFixture(t, "git@github.com:owner/project.git", map[string]map[string]string{
		"codex":   twoAccountEnvironments["codex"],
		"codex-2": {"other/tool": "codex2-tool-env"},
	})
	f.writeFacts(t, map[string]float64{"codex": 0.9, "codex-2": 0.1})
	plan := f.plan(t)
	if plan.Result.Capacity.Account != "codex" || plan.env() != "codex-project-env" || plan.Result.Cloud.Account != "codex" ||
		plan.Result.Cloud.Repo != "owner/project" || plan.Result.Cloud.EnvironmentKey != "Owner/Project" || len(plan.Result.Capacity.Considered) != 1 {
		t.Fatalf("plan: %+v", plan.Result)
	}
	if !plan.warned("cloud_candidate_missing_environment", "codex-2") {
		t.Fatalf("skipped account was not reported: %+v", plan.Warnings)
	}
	if !strings.HasSuffix(plan.Result.Native.Argv[0], "/codex") {
		t.Fatalf("launcher: %v", plan.Result.Native.Argv)
	}

	// selector.settings.repo overrides the checkout and runs outside it.
	f.selectRequest(t, `{"pool":"cloud-codex","settings":{"repo":"other/tool"}}`)
	plan = f.plan(t)
	if plan.Result.Capacity.Account != "codex-2" || plan.env() != "codex2-tool-env" || plan.Result.Cloud.Repo != "other/tool" || len(plan.Warnings) != 0 {
		t.Fatalf("repo override plan: %+v %+v", plan.Result, plan.Warnings)
	}

	// No account has an environment for the repository and none has a default.
	f.selectRequest(t, `{"pool":"cloud-codex","settings":{"repo":"nobody/else"}}`)
	f.writeConfigEnvironments(t, map[string]map[string]string{"codex": {"owner/project": "codex-project-env"}, "codex-2": {"other/tool": "codex2-tool-env"}})
	code, out := f.invoke("PRIVATE PROMPT", "--plan")
	if code == 0 || !strings.Contains(out, `"diagnostic_code":"delegate_cloud_environment_required"`) || !strings.Contains(out, `"codex-2":["other/tool"]`) || !strings.Contains(out, `"repo":"nobody/else"`) {
		t.Fatalf("no environment %d %s", code, out)
	}
	if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
		t.Fatalf("plan created a journal or stat failed: %v", err)
	}
}

func (f cloudAccountsFixture) writeConfigEnvironments(t *testing.T, environments map[string]map[string]string) {
	t.Helper()
	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	pools := cfg["profiles"].(map[string]any)["test"].(map[string]any)["capacity"].(map[string]any)["pools"].(map[string]any)
	for _, candidate := range pools["cloud-codex"].(map[string]any)["candidates"].([]any) {
		item := candidate.(map[string]any)
		item["environments"] = environments[item["account"].(string)]
	}
	if body, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
}

// When both accounts can open the repository, capacity facts choose, and each
// account brings its own environment for the same repository.
func TestCloudPoolCapacityFailoverKeepsEachAccountsEnvironment(t *testing.T) {
	f := newCloudAccountsFixture(t, "https://github.com/owner/project", twoAccountEnvironments)
	for _, tc := range []struct {
		used         map[string]float64
		account, env string
	}{
		{map[string]float64{"codex": 0.9, "codex-2": 0.1}, "codex-2", "codex2-project-env"},
		{map[string]float64{"codex": 0.1, "codex-2": 0.9}, "codex", "codex-project-env"},
	} {
		f.writeFacts(t, tc.used)
		plan := f.plan(t)
		if plan.Result.Capacity.Account != tc.account || plan.env() != tc.env || plan.Result.Cloud.Account != tc.account || len(plan.Result.Capacity.Considered) != 2 {
			t.Fatalf("used %v: %+v", tc.used, plan.Result)
		}
	}
}

// An explicit environment must belong to exactly one account of a
// multi-account pool; otherwise the run would open another account's
// environment ID.
func TestCloudPoolRefusesCrossAccountEnvironment(t *testing.T) {
	f := newCloudAccountsFixture(t, "", twoAccountEnvironments)
	f.writeFacts(t, map[string]float64{"codex": 0.9, "codex-2": 0.1})
	// Owned by codex: the pool keeps only that account despite its usage.
	f.selectRequest(t, `{"pool":"cloud-codex","settings":{"environment":"codex-default-env"}}`)
	plan := f.plan(t)
	if plan.Result.Capacity.Account != "codex" || plan.env() != "codex-default-env" || plan.Result.Cloud.EnvironmentKey != explicitEnvironmentKey {
		t.Fatalf("owned environment: %+v", plan.Result)
	}
	// The adapter's environment belongs to the default login, not a pool account.
	for _, tc := range []struct{ environment, diagnostic string }{
		{"adapter-default-env", "delegate_cloud_environment_account_unmatched"},
		{"someone-elses-env", "delegate_cloud_environment_account_unmatched"},
	} {
		f.selectRequest(t, `{"pool":"cloud-codex","settings":{"environment":"`+tc.environment+`"}}`)
		code, out := f.invoke("PRIVATE PROMPT", "--plan")
		if code == 0 || !strings.Contains(out, tc.diagnostic) {
			t.Fatalf("%s: %d %s", tc.environment, code, out)
		}
	}
	// The same ID saved under two accounts cannot name one of them.
	f.writeConfigEnvironments(t, map[string]map[string]string{"codex": {"default": "shared-env"}, "codex-2": {"default": "shared-env"}})
	f.selectRequest(t, `{"pool":"cloud-codex","settings":{"environment":"shared-env"}}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, "delegate_cloud_environment_account_ambiguous") {
		t.Fatalf("shared environment: %d %s", code, out)
	}
	// Naming the harness and model infers the pool; the refusal must not fall
	// back to the default account with a foreign environment.
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"environment":"someone-elses-env"}}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, "delegate_cloud_environment_account_unmatched") {
		t.Fatalf("inferred pool fell back: %d %s", code, out)
	}
}

// A first turn runs on the chosen account; agentctl continue resumes the same
// cloud thread with that account's launcher and returns the new answer.
func TestCodexCloudContinueKeepsAccountAndThread(t *testing.T) {
	f := newCloudAccountsFixture(t, "git@github.com:owner/project.git", twoAccountEnvironments)
	f.writeFacts(t, map[string]float64{"codex": 0.9, "codex-2": 0.1})
	code, out := f.invoke("first task", "--wait")
	if code != 0 || !strings.Contains(out, "first by codex-2") || !strings.Contains(out, `"account":"codex-2"`) {
		t.Fatalf("delegate %d %s", code, out)
	}
	first := resultID(t, out)
	if code, answer := f.command(t, "", "result", first, "--content"); code != 0 || answer != "first by codex-2" {
		t.Fatalf("result --content %d %q", code, answer)
	}

	// Facts now favour the other account; a follow-up turn must not move.
	f.writeFacts(t, map[string]float64{"codex": 0.1, "codex-2": 0.9})
	code, plan := f.command(t, "follow up", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--plan")
	if code != 0 || !strings.Contains(plan, `"exec","resume","--cloud","--skip-git-repo-check","--json"`) || strings.Contains(plan, "--env") || strings.Contains(plan, `"-m"`) || strings.Contains(plan, "follow up") {
		t.Fatalf("continue plan %d %s", code, plan)
	}
	code, out = f.command(t, "follow up", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait")
	if code != 0 || !strings.Contains(out, "resumed by codex-2") || !strings.Contains(out, `"continues":"`+first+`"`) {
		t.Fatalf("continue %d %s", code, out)
	}
	second := resultID(t, out)
	code, out = f.command(t, "third", "continue", second, "--request-key", "turn-3", "--prompt-stdin", "--wait", "--content")
	if code != 0 || out != "resumed by codex-2" {
		t.Fatalf("third turn %d %q", code, out)
	}
	ran, err := os.ReadFile(f.ran)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(ran)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "codex-2 exec --cloud --env codex2-project-env ") {
		t.Fatalf("runs: %q", lines)
	}
	for _, line := range lines[1:] {
		if line != "codex-2 exec resume --cloud --skip-git-repo-check --json "+codexCloudThread+" -" {
			t.Fatalf("follow-up ran %q", line)
		}
	}
	// The follow-up turn keeps the first turn's environment provenance.
	id, err := ids.ParseExecutionID(second)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	execution, err := journal.GetExecution(context.Background(), id)
	journal.Close()
	want := model.CloudReceipt{SessionID: codexCloudThread, EnvironmentID: "codex2-project-env", Repo: "owner/project", Account: "codex-2"}
	if err != nil || execution.CloudReceipt == nil || *execution.CloudReceipt != want {
		t.Fatalf("follow-up receipt %+v %v", execution.CloudReceipt, err)
	}
	if strings.Contains(string(execution.Delegation.Requested), "repo") {
		t.Fatalf("journaled selector carries launch settings: %s", execution.Delegation.Requested)
	}
}

// A direct codex-cloud launch resolves the adapter's per-repository map, and
// runs outside a Git checkout through selector.settings.repo or default.
func TestCodexCloudAdapterEnvironmentsByRepository(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", codexCloudJSONL, false)
	var cfg map[string]any
	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	adapter := cfg["profiles"].(map[string]any)["test"].(map[string]any)["adapters"].(map[string]any)["codex-cloud"].(map[string]any)
	delete(adapter, "environment")
	adapter["environments"] = map[string]string{"owner/project": "project-env", "anx-saas": "saas-env", "a/dup": "dup-a", "b/dup": "dup-b"}
	if body, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ selector, want string }{
		{`{"harness":"codex-cloud","model":"fixture-model"}`, `"--env","project-env"`},
		{`{"harness":"codex-cloud","model":"fixture-model","settings":{"repo":"Git-on-my-level/ANX-SAAS"}}`, `"--env","saas-env"`},
		{`{"harness":"codex-cloud","model":"fixture-model","settings":{"repo":"dup"}}`, "delegate_cloud_repo_ambiguous"},
		{`{"harness":"codex-cloud","model":"fixture-model","settings":{"repo":"someone/else"}}`, "delegate_cloud_environment_required"},
		{`{"harness":"codex-cloud","model":"fixture-model","settings":{"repo":"../x"}}`, "delegate_invalid_cloud_repo"},
	} {
		f.selectRequest(t, tc.selector)
		if _, out := f.invoke("PRIVATE PROMPT", "--plan"); !strings.Contains(out, tc.want) {
			t.Errorf("%s: %s", tc.selector, out)
		}
	}
	// Outside a checkout, only a named repository or a default can resolve.
	if err := os.RemoveAll(filepath.Join(f.root, ".git")); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model"}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, `"repo_source":"unknown"`) {
		t.Fatalf("outside git without default: %d %s", code, out)
	}
	f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"repo":"anx-saas"}}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code != 0 || !strings.Contains(out, `"--env","saas-env"`) {
		t.Fatalf("outside git with repo: %d %s", code, out)
	}
	// settings.repo belongs to codex-cloud only.
	g := newDelegateFixture(t, delegateSuccessScript)
	g.selectRequest(t, `{"family":"grok","settings":{"repo":"owner/project"}}`)
	if code, out := g.invoke("task", "--plan"); code == 0 || !strings.Contains(out, "delegate_cloud_repo_unavailable") {
		t.Fatalf("local harness accepted repo: %d %s", code, out)
	}
}

func TestCodexCloudMixedPoolFiltersNonCloudOnExplicitCloudSettings(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", codexCloudJSONL, false)
	localBin := filepath.Join(f.root, "codex-local")
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\necho local\n"), 0755); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	prof := cfg["profiles"].(map[string]any)["test"].(map[string]any)
	prefs := prof["agent_preferences"].(map[string]any)["preferred"].([]any)
	prefs = append(prefs, map[string]any{"agent": "codex", "model": "fixture-model"})
	prof["agent_preferences"].(map[string]any)["preferred"] = prefs
	cloudBin := prof["adapters"].(map[string]any)["codex-cloud"].(map[string]any)["executable"].(string)
	prof["capacity"] = map[string]any{
		"pools": map[string]any{
			"mixed": map[string]any{
				"candidates": []any{
					map[string]any{"harness": "codex", "model": "fixture-model", "account": "codex-local", "executable": localBin},
					map[string]any{"harness": "codex-cloud", "model": "fixture-model", "account": "codex-1", "executable": cloudBin, "environments": map[string]string{"owner/project": "env-project"}},
				},
			},
		},
	}
	if body, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{
		`{"pool":"mixed","settings":{"repo":"owner/project"}}`,
		`{"pool":"mixed","settings":{"environment":"env-explicit"}}`,
	} {
		f.selectRequest(t, selector)
		code, out := f.invoke("PRIVATE PROMPT", "--plan")
		if code != 0 || !strings.Contains(out, `"harness":"codex-cloud"`) {
			t.Fatalf("%s did not select codex-cloud: %d %s", selector, code, out)
		}
	}
}

func TestCodexCloudLegacyPlanDetection(t *testing.T) {
	legacyBinding := model.DelegationBinding{
		Resolved:   model.DelegationTarget{Harness: "codex-cloud"},
		NativePlan: &model.DelegationNativePlan{Argv: []string{"codex", "cloud", "exec", "--env", "env-1", "--"}},
	}
	if codexCloudExecPlan(legacyBinding, nil) {
		t.Fatalf("legacy codex cloud exec plan reported as exec --cloud")
	}
	if codexCloudExecPlan(legacyBinding, &model.CloudReceipt{SessionID: "task_e_legacy"}) {
		t.Fatalf("legacy task_e receipt reported as exec --cloud")
	}
	modernBinding := model.DelegationBinding{
		Resolved:   model.DelegationTarget{Harness: "codex-cloud"},
		NativePlan: &model.DelegationNativePlan{Argv: []string{"codex", "exec", "--cloud", "--env", "env-1", "--json", "-"}},
	}
	if !codexCloudExecPlan(modernBinding, nil) {
		t.Fatalf("modern exec --cloud plan not detected")
	}
	if !codexCloudExecPlan(modernBinding, &model.CloudReceipt{SessionID: codexCloudThread}) {
		t.Fatalf("modern thread receipt not detected")
	}
}

func TestCodexCloudPoolRejectsCrossAccountAmbiguousBareRepo(t *testing.T) {
	f := newCloudAccountsFixture(t, "", map[string]map[string]string{
		"codex":   {"team-a/tool": "env-a"},
		"codex-2": {"team-b/tool": "env-b"},
	})
	for _, selector := range []string{
		`{"pool":"cloud-codex","settings":{"repo":"tool"}}`,
		`{"harness":"codex-cloud","model":"fixture-model","settings":{"repo":"tool"}}`,
	} {
		f.selectRequest(t, selector)
		code, out := f.invoke("PRIVATE PROMPT", "--plan")
		if code == 0 || !strings.Contains(out, "delegate_cloud_repo_ambiguous") {
			t.Fatalf("%s: expected delegate_cloud_repo_ambiguous across conflicting owners, got %d: %s", selector, code, out)
		}
	}
}
