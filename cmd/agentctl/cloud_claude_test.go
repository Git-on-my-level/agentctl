//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const (
	claudeEnvWidgets = "env_01BkbAZnKzKaF9LfbTfkczuJ"
	claudeEnvDefault = "env_01SWw2cSa9AJwhe7ZWVy5WYF"
	claudeEnvOther   = "env_017TGGGjrDtRVyHPtCQ1AbMs"
	claudeSession    = "session_01FixtureSessionAbCdEf"
)

// claudeCloudFixture is a checkout whose GitHub origin maps, through
// url.<base>.insteadOf, to a local bare repository; worker pushes the cloud
// session's claude/... branches to it.
type claudeCloudFixture struct {
	delegateFixture
	origin string
	worker string
	facts  string
	ran    string
}

// claudeCloudScript is a fake account launcher. The first turn runs on a PTY
// and prints the created session; a follow-up turn (-p) answers with JSON.
// It records the account, argv shape and prompt of each run.
func claudeCloudScript(account, ran, prompts string) string {
	return `#!/bin/sh
if [ "$1" = '--version' ]; then echo 9.9.9; exit 0; fi
` + cloudAuthStatusScript + `for last; do :; done
printf '%s' "$last" > '` + prompts + `'
case " $* " in
*" -p "*)
  [ -t 1 ] && exit 8
  echo "` + account + ` follow-up $1 $2 $3 $4 $5" >> '` + ran + `'
  printf '{"ok":true,"session_id":"%s","url":"https://claude.ai/code/%s"}\n' "$3" "$3"
  exit 0;;
esac
[ -t 0 ] && [ -t 1 ] || exit 8
echo "` + account + ` launch $1 $2 $3 $4 $5" >> '` + ran + `'
printf '\033[1mCreated cloud session:\033[0m task\r\nView: https://claude.ai/code/` + claudeSession + `\r\n'
sleep 30
`
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=fixture", "-c", "user.email=fixture@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newClaudeCloudFixture(t *testing.T, pool bool) claudeCloudFixture {
	t.Helper()
	// The settings guard must never touch the operator's real profiles.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	f := claudeCloudFixture{delegateFixture: newDelegateFixture(t, "exit 5")}
	f.origin = filepath.Join(t.TempDir(), "origin.git")
	f.worker = filepath.Join(t.TempDir(), "worker")
	f.facts = filepath.Join(f.root, "capacity.json")
	f.ran = filepath.Join(f.root, "ran")
	fixtureGit(t, filepath.Dir(f.origin), "init", "--quiet", "--bare", "-b", "main", f.origin)
	fixtureGit(t, filepath.Dir(f.worker), "init", "--quiet", "-b", "main", f.worker)
	fixtureGit(t, f.worker, "commit", "--quiet", "--allow-empty", "-m", "base")
	fixtureGit(t, f.worker, "push", "--quiet", f.origin, "main")
	fixtureGit(t, f.root, "init", "--quiet", "-b", "fixture/main")
	fixtureGit(t, f.root, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	fixtureGit(t, f.root, "config", "url."+f.origin+".insteadOf", "https://github.com/acme/widgets.git")

	adapterScript := filepath.Join(f.root, "claude-cloud")
	if err := os.WriteFile(adapterScript, []byte(claudeCloudScript("adapter", f.ran, filepath.Join(f.root, "prompt-adapter"))), 0700); err != nil {
		t.Fatal(err)
	}
	profile := map[string]any{
		"adapters":          map[string]any{"claude-cloud": map[string]any{"executable": adapterScript, "environments": map[string]string{"acme/widgets": claudeEnvWidgets, "default": claudeEnvDefault}}},
		"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "claude-cloud", "model": "claude-opus-5-5", "family": "cloud-claude-family"}}},
	}
	if pool {
		var candidates []any
		for _, account := range []string{"claude-2", "claude-1"} {
			path := filepath.Join(f.root, account+"-cloud")
			if err := os.WriteFile(path, []byte(claudeCloudScript(account, f.ran, filepath.Join(f.root, "prompt-"+account))), 0700); err != nil {
				t.Fatal(err)
			}
			candidates = append(candidates, map[string]any{"harness": "claude-cloud", "model": "claude-opus-5-5", "account": account, "executable": path})
		}
		candidates[0].(map[string]any)["environments"] = map[string]string{"widgets": claudeEnvWidgets}
		candidates[1].(map[string]any)["environments"] = map[string]string{"acme/widgets": claudeEnvOther}
		profile["capacity"] = map[string]any{"file": f.facts, "pools": map[string]any{"cloud-claude": map[string]any{"candidates": candidates}}}
	}
	body, err := json.Marshal(map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": profile}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"claude-cloud","model":"claude-opus-5-5"}`)
	return f
}

// push commits message on top of branch (created from main) and pushes it.
func (f claudeCloudFixture) push(t *testing.T, branch string, message ...string) string {
	t.Helper()
	if exec.Command("git", "-C", f.worker, "checkout", "--quiet", branch).Run() != nil {
		fixtureGit(t, f.worker, "checkout", "--quiet", "-b", branch, "main")
	}
	args := []string{"commit", "--quiet", "--allow-empty"}
	for _, paragraph := range message {
		args = append(args, "-m", paragraph)
	}
	fixtureGit(t, f.worker, args...)
	fixtureGit(t, f.worker, "push", "--quiet", f.origin, branch)
	return fixtureGit(t, f.worker, "rev-parse", "HEAD")
}

func (f claudeCloudFixture) execution(t *testing.T, out string) model.Execution {
	t.Helper()
	id, err := ids.ParseExecutionID(resultID(t, out))
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	execution, err := journal.GetExecution(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return execution
}

// checkoutState is every file under .git plus the refs, so a watch that
// wrote anything into the caller's repository is caught.
func (f claudeCloudFixture) checkoutState(t *testing.T) string {
	t.Helper()
	var files []string
	_ = filepath.Walk(filepath.Join(f.root, ".git"), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			body, _ := os.ReadFile(path)
			files = append(files, fmt.Sprintf("%s %d %x", strings.TrimPrefix(path, f.root), len(body), body[:min(len(body), 64)]))
		}
		return nil
	})
	sort.Strings(files)
	return strings.Join(files, "\n")
}

type claudePlan struct {
	Result struct {
		HandoffContract string `json:"handoff_contract"`
		RunTag          string `json:"run_tag"`
		HandoffFooter   string `json:"handoff_footer"`
		Cloud           struct {
			Repo            string            `json:"repo"`
			EnvironmentID   string            `json:"environment_id"`
			Account         string            `json:"account"`
			HandoffContract string            `json:"handoff_contract"`
			RunTag          string            `json:"run_tag"`
			Watch           *model.CloudWatch `json:"watch"`
		} `json:"cloud"`
		Capacity struct {
			Account string `json:"account"`
		} `json:"capacity"`
		Native struct {
			Argv           []string `json:"argv"`
			PromptDelivery string   `json:"prompt_delivery"`
		} `json:"native"`
		Lifecycle struct {
			Collection string `json:"collection"`
		} `json:"lifecycle"`
	} `json:"result"`
	Warnings []struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	} `json:"warnings"`
}

func (f claudeCloudFixture) plan(t *testing.T) claudePlan {
	t.Helper()
	code, out := f.invoke("PRIVATE PROMPT", "--plan")
	if code != 0 {
		t.Fatalf("plan exit=%d %s", code, out)
	}
	var plan claudePlan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "PRIVATE PROMPT") {
		t.Fatalf("plan leaked the prompt: %s", out)
	}
	return plan
}

func TestClaudeCloudDelegatePlanShowsHandoffContract(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	plan := f.plan(t)
	tag := cloudRunTag("claude-cloud", "test", "test-work-1")
	want := []string{filepath.Join(f.root, "claude-cloud"), "--settings", `{"remote":{"defaultEnvironmentId":"` + claudeEnvWidgets + `"}}`, "--model", "claude-opus-5-5", "--cloud"}
	if !reflect.DeepEqual(plan.Result.Native.Argv, want) || plan.Result.Native.PromptDelivery != "argv" {
		t.Fatalf("argv = %v %s", plan.Result.Native.Argv, plan.Result.Native.PromptDelivery)
	}
	if len(tag) != 8 || plan.Result.RunTag != tag || plan.Result.HandoffContract != "default" || plan.Result.Cloud.RunTag != tag || plan.Result.Cloud.Repo != "acme/widgets" || plan.Result.Cloud.EnvironmentID != claudeEnvWidgets {
		t.Fatalf("plan = %+v", plan.Result)
	}
	if plan.Result.HandoffFooter != claudeCloudHandoffFooter(tag) || !strings.Contains(plan.Result.HandoffFooter, "Agentctl-Run: "+tag) || !strings.Contains(plan.Result.HandoffFooter, "Agentctl-Status: wip") || !strings.Contains(plan.Result.HandoffFooter, "claude/...") {
		t.Fatalf("footer = %q", plan.Result.HandoffFooter)
	}
	if !strings.Contains(plan.Result.Lifecycle.Collection, "async_cloud_session") || plan.Result.Cloud.Watch != nil {
		t.Fatalf("plan lifecycle %q watch %+v", plan.Result.Lifecycle.Collection, plan.Result.Cloud.Watch)
	}
	for _, path := range []string{f.journal, f.ran} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("plan created %s or stat failed: %v", path, err)
		}
	}
	// Opting out drops the footer; the tag is still derived.
	f.selectRequest(t, `{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"handoff_contract":"none"}}`)
	plan = f.plan(t)
	if plan.Result.HandoffContract != "none" || plan.Result.HandoffFooter != "" || plan.Result.RunTag != tag {
		t.Fatalf("none plan = %+v", plan.Result)
	}
}

func TestClaudeCloudDelegateRefusals(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	for _, tc := range []struct{ selector, diagnostic string }{
		{`{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"branch":"main"}}`, "delegate_cloud_branch_unavailable"},
		{`{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"repo":"acme/gadgets"}}`, "delegate_cloud_repo_mismatch"},
		{`{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"environment":"ccpool_01BkbAZnKzKaF9Lf"}}`, "cloud_self_hosted_environment"},
		{`{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"environment":"ccarenv_0324feaeb2ec8191b416637bb88d72fe"}}`, "cloud_runtime_environment"},
		{`{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"handoff_contract":"always"}}`, "invalid_handoff_contract"},
	} {
		f.selectRequest(t, tc.selector)
		if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, tc.diagnostic) {
			t.Errorf("%s: %d %s", tc.selector, code, out)
		}
	}
	// A matching repository, bare or owner-qualified, is accepted.
	for _, repo := range []string{"widgets", "ACME/Widgets"} {
		f.selectRequest(t, `{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"repo":"`+repo+`"}}`)
		if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code != 0 {
			t.Errorf("repo %s: %d %s", repo, code, out)
		}
	}
	if code, out := f.invoke("PRIVATE PROMPT", "--wait", "--content"); code == 0 || !strings.Contains(out, "delegate_cloud_content_unavailable") {
		t.Errorf("content: %d %s", code, out)
	}
	// Outside a GitHub checkout claude --cloud has nothing to clone.
	fixtureGit(t, f.root, "remote", "set-url", "origin", "git@gitlab.com:acme/widgets.git")
	f.selectRequest(t, `{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"environment":"`+claudeEnvDefault+`"}}`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, "delegate_cloud_repository_unavailable") {
		t.Errorf("no github origin: %d %s", code, out)
	}
	local := newDelegateFixture(t, "exit 3")
	local.selectRequest(t, `{"family":"grok","settings":{"handoff_contract":"none"}}`)
	if code, out := local.invoke("PRIVATE PROMPT", "--plan"); code == 0 || !strings.Contains(out, "delegate_handoff_contract_unavailable") {
		t.Errorf("local handoff: %d %s", code, out)
	}
}

// A launch records the receipt as an async submission, appends the footer
// to the prompt, snapshots the origin's claude/* refs, and continue sends a
// non-interactive follow-up through the same launcher.
func TestClaudeCloudDelegateLaunchAndContinue(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	old := f.push(t, "claude/earlier-session", "earlier work")
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 || !strings.Contains(out, `"session_id":"`+claudeSession+`"`) || !strings.Contains(out, `"collection":"async_cloud_session"`) || strings.Contains(out, "PRIVATE PROMPT") {
		t.Fatalf("delegate %d %s", code, out)
	}
	tag := cloudRunTag("claude-cloud", "test", "test-work-1")
	prompt, _ := os.ReadFile(filepath.Join(f.root, "prompt-adapter"))
	if string(prompt) != "PRIVATE PROMPT"+claudeCloudHandoffFooter(tag) {
		t.Fatalf("prompt = %q", prompt)
	}
	ran, _ := os.ReadFile(f.ran)
	if !strings.Contains(string(ran), "adapter launch --settings") {
		t.Fatalf("ran %q", ran)
	}
	for _, want := range []string{`"agentctl","await"`, `"--watch-remote","--until","done"`, `"code":"claude_cloud_async_submission"`, `"agentctl","continue"`, `"--teleport","` + claudeSession + `"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("next actions miss %s: %s", want, out)
		}
	}
	execution := f.execution(t, out)
	receipt := execution.CloudReceipt
	if execution.State != model.StateCompleted || receipt == nil || receipt.Collection != model.CloudCollectionAsyncSession || receipt.RunTag != tag || receipt.Repo != "acme/widgets" || receipt.EnvironmentID != claudeEnvWidgets || receipt.SessionURL != "https://claude.ai/code/"+claudeSession {
		t.Fatalf("receipt = %+v", receipt)
	}
	if receipt.Watch == nil || receipt.Watch.BaselineStatus != model.CloudWatchBaselineCaptured || receipt.Watch.BaselineRefs["refs/heads/claude/earlier-session"] != old || receipt.Watch.RunTag != tag {
		t.Fatalf("watch = %+v", receipt.Watch)
	}
	if string(execution.Delegation.Requested) != `{"harness":"claude-cloud","model":"claude-opus-5-5"}` {
		t.Fatalf("requested = %s", execution.Delegation.Requested)
	}
	first := execution.ID.String()
	if code, text := f.invoke("PRIVATE PROMPT", "--wait", "--output", "text"); code != 0 || !strings.Contains(text, "collection=async_cloud_session") || !strings.Contains(text, "next agentctl await "+first+" --watch-remote --until done --journal "+f.journal) {
		t.Fatalf("compact submission %d %s", code, text)
	}

	code, plan := f.command(t, "next step", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--plan")
	if code != 0 || !strings.Contains(plan, `"-p","--cloud","<native-session>","--output-format","json"`) || strings.Contains(plan, "next step") || !strings.Contains(plan, "async_cloud_session") || strings.Contains(plan, "handoff_footer") {
		t.Fatalf("continue plan %d %s", code, plan)
	}
	code, out = f.command(t, "next step", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait")
	if code != 0 || !strings.Contains(out, `"continues":"`+first+`"`) || !strings.Contains(out, `"session_id":"`+claudeSession+`"`) || !strings.Contains(out, `"code":"claude_cloud_async_submission"`) {
		t.Fatalf("continue %d %s", code, out)
	}
	ran, _ = os.ReadFile(f.ran)
	if !strings.Contains(string(ran), "adapter follow-up -p --cloud "+claudeSession+" --output-format json") {
		t.Fatalf("ran %q", ran)
	}
	reminder := "\n\n---\nagentctl follow-up contract (Agentctl-Run: " + tag + "): push to your assigned claude/... branch and end your final commit with trailers `Agentctl-Run: " + tag + "` and `Agentctl-Status: done` (or `blocked`).\n"
	var preview struct {
		Result struct {
			Native struct {
				Reminder string `json:"handoff_reminder"`
			} `json:"native"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(plan), &preview); err != nil || preview.Result.Native.Reminder != reminder || !strings.Contains(plan, sha256Digest([]byte("next step"+reminder))) {
		t.Fatalf("follow-up preview = %s", plan)
	}
	if prompt, _ := os.ReadFile(filepath.Join(f.root, "prompt-adapter")); string(prompt) != "next step"+reminder {
		t.Fatalf("follow-up prompt = %q", prompt)
	}
	assertResultMatchesSchemaShape(t, out, "continue-result.schema.json")
	followUp := f.execution(t, out)
	code, text := f.command(t, "next step", "--output", "text", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait")
	if code != 0 || !strings.Contains(text, "collection=async_cloud_session") || !strings.Contains(text, "agentctl await "+followUp.ID.String()+" --watch-remote --until done --journal "+shellQuote(f.journal)) || !strings.Contains(text, "claude_cloud_async_submission") {
		t.Fatalf("compact replay %d %s", code, text)
	}
	if code, out := f.invoke("PRIVATE PROMPT"); code != 0 || strings.Contains(out, "claude_cloud_async_submission") {
		t.Fatalf("unexpected warning without --wait: %d %s", code, out)
	}
	if followUp.CloudReceipt == nil || followUp.CloudReceipt.RunTag != tag || followUp.CloudReceipt.EnvironmentID != claudeEnvWidgets {
		t.Fatalf("follow-up receipt = %+v", followUp.CloudReceipt)
	}
}

func TestClaudeCloudContinueBoundsReminderBeforeAdmission(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	code, out := f.invoke("task", "--wait")
	if code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	id := resultID(t, out)
	for _, mode := range []string{"--plan", "--detach"} {
		code, out := f.command(t, strings.Repeat("x", maxPromptBytes), "continue", id, "--request-key", "turn-2", "--prompt-stdin", mode)
		if code != 2 || !strings.Contains(out, "continue_cloud_prompt_too_large") {
			t.Fatalf("%s oversized follow-up %d %.500s", mode, code, out)
		}
	}
	// A shorter prompt can still use the same key.
	if code, out := f.command(t, "next step", "continue", id, "--request-key", "turn-2", "--prompt-stdin", "--wait"); code != 0 {
		t.Fatalf("retry %d %s", code, out)
	}
}

func TestClaudeCloudHandoffContractNoneLaunchesPromptAsIs(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	f.selectRequest(t, `{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"handoff_contract":"none"}}`)
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	if prompt, _ := os.ReadFile(filepath.Join(f.root, "prompt-adapter")); string(prompt) != "PRIVATE PROMPT" {
		t.Fatalf("prompt = %q", prompt)
	}
	id := resultID(t, out)
	for _, mode := range []string{"--plan", "--wait"} {
		code, out := f.command(t, "next step", "continue", id, "--request-key", "turn-2", "--prompt-stdin", mode)
		if code != 0 || strings.Contains(out, "handoff_reminder") {
			t.Fatalf("opted-out continue %d %s", code, out)
		}
	}
	if prompt, _ := os.ReadFile(filepath.Join(f.root, "prompt-adapter")); string(prompt) != "next step" {
		t.Fatalf("opted-out follow-up prompt = %q", prompt)
	}
}

// Capacity picks between Claude accounts that can open the repository, and
// each account launches with its own env_ ID.
func TestClaudeCloudPoolFailoverKeepsAccountEnvironment(t *testing.T) {
	f := newClaudeCloudFixture(t, true)
	f.selectRequest(t, `{"pool":"cloud-claude"}`)
	for _, tc := range []struct {
		used         map[string]float64
		account, env string
	}{
		{map[string]float64{"claude-2": 0.9, "claude-1": 0.1}, "claude-1", claudeEnvOther},
		{map[string]float64{"claude-2": 0.1, "claude-1": 0.9}, "claude-2", claudeEnvWidgets},
	} {
		var accounts []string
		for id, ratio := range tc.used {
			accounts = append(accounts, fmt.Sprintf(`{"id":%q,"windows":[{"name":"weekly","used_ratio":%v}]}`, id, ratio))
		}
		body := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[%s]}`, time.Now().UTC().Format(time.RFC3339), strings.Join(accounts, ","))
		if err := os.WriteFile(f.facts, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		plan := f.plan(t)
		if plan.Result.Capacity.Account != tc.account || plan.Result.Cloud.Account != tc.account || plan.Result.Cloud.EnvironmentID != tc.env || !strings.HasSuffix(plan.Result.Native.Argv[0], tc.account+"-cloud") {
			t.Fatalf("used %v: %+v", tc.used, plan.Result)
		}
	}
	// claude-1 has no environment for another owner's widgets: it is
	// skipped, while claude-2's bare-name key still matches.
	fixtureGit(t, f.root, "config", "url."+f.origin+".insteadOf", "https://github.com/other/widgets.git")
	fixtureGit(t, f.root, "remote", "set-url", "origin", "https://github.com/other/widgets.git")
	plan := f.plan(t)
	if plan.Result.Capacity.Account != "claude-2" {
		t.Fatalf("plan = %+v", plan.Result)
	}
	warned := false
	for _, warning := range plan.Warnings {
		warned = warned || (warning.Code == "cloud_candidate_missing_environment" && warning.Details["account"] == "claude-1")
	}
	if !warned {
		t.Fatalf("skipped account not reported: %+v", plan.Warnings)
	}
	// Launch on the chosen account and continue on it even after facts move.
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 || !strings.Contains(out, `"account":"claude-2"`) {
		t.Fatalf("delegate %d %s", code, out)
	}
	first := resultID(t, out)
	if code, out := f.command(t, "next", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait"); code != 0 {
		t.Fatalf("continue %d %s", code, out)
	}
	ran, _ := os.ReadFile(f.ran)
	if !strings.Contains(string(ran), "claude-2 launch") || !strings.Contains(string(ran), "claude-2 follow-up") || strings.Contains(string(ran), "claude-1") {
		t.Fatalf("ran %q", ran)
	}
}

type watchDocument struct {
	Result struct {
		WatchState     string `json:"watch_state"`
		Branch         string `json:"branch"`
		CommitSHA      string `json:"commit_sha"`
		CommitSubject  string `json:"commit_subject"`
		AgentctlStatus string `json:"agentctl_status"`
		Correlation    string `json:"correlation"`
		RunTag         string `json:"run_tag"`
	} `json:"result"`
	Error struct {
		Code    string `json:"code"`
		Details struct {
			DiagnosticCode string `json:"diagnostic_code"`
			Watch          struct {
				WatchState  string `json:"watch_state"`
				StallReason string `json:"stall_reason"`
			} `json:"watch"`
		} `json:"details"`
		NextActions []struct {
			Argv []string `json:"argv"`
		} `json:"next_actions"`
	} `json:"error"`
	NextActions []struct {
		Argv []string `json:"argv"`
	} `json:"next_actions"`
}

func (f claudeCloudFixture) watch(t *testing.T, id string, flags ...string) (int, watchDocument) {
	t.Helper()
	args := append([]string{"--output", "json", "await", id, "--watch-remote", "--poll-interval", "50ms"}, flags...)
	code, out := f.command(t, "", args...)
	var document watchDocument
	if err := json.Unmarshal([]byte(out), &document); err != nil {
		t.Fatalf("watch output %d %q: %v", code, out, err)
	}
	return code, document
}

func TestClaudeCloudWatchRemote(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	f.push(t, "claude/earlier-session", "earlier work")
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	id := resultID(t, out)
	tag := cloudRunTag("claude-cloud", "test", "test-work-1")
	before := f.checkoutState(t)

	// Another session's push carries another run tag; the earlier branch is
	// baseline. Neither is this session's first push.
	f.push(t, "claude/concurrent-session", "other work", "Agentctl-Run: deadbeef\nAgentctl-Status: wip")
	code, doc := f.watch(t, id, "--until", "first-push", "--first-push-timeout", "400ms")
	if code != 9 || doc.Error.Details.DiagnosticCode != "cloud_watch_stall_timeout" || doc.Error.Details.Watch.WatchState != "stall_timeout" || doc.Error.Details.Watch.StallReason != "no_first_push" {
		t.Fatalf("no first push: %d %+v", code, doc)
	}

	wip := f.push(t, "claude/fix-widgets", "WIP: scope the fix", "Agentctl-Run: "+tag+"\nAgentctl-Status: wip")
	code, doc = f.watch(t, id, "--until", "first-push", "--first-push-timeout", "5s")
	if code != 0 || doc.Result.WatchState != "first_push" || doc.Result.Branch != "claude/fix-widgets" || doc.Result.CommitSHA != wip || doc.Result.CommitSubject != "WIP: scope the fix" || doc.Result.Correlation != "agentctl_run_trailer" || doc.Result.AgentctlStatus != "wip" {
		t.Fatalf("first push: %d %+v", code, doc.Result)
	}

	// Without a new push, done stalls on progress.
	code, doc = f.watch(t, id, "--stall-timeout", "400ms")
	if code != 9 || doc.Error.Details.Watch.StallReason != "no_progress" {
		t.Fatalf("stall: %d %+v", code, doc)
	}
	continues := false
	for _, action := range doc.Error.NextActions {
		continues = continues || (len(action.Argv) > 1 && action.Argv[1] == "continue")
	}
	if !continues {
		t.Fatalf("stall offers no continue: %+v", doc.NextActions)
	}

	// A trailer-less commit lands while --until update waits; the branch stays
	// correlated through its history.
	pushed := make(chan string, 1)
	go func() {
		time.Sleep(400 * time.Millisecond)
		pushed <- f.push(t, "claude/fix-widgets", "intermediate step")
	}()
	code, doc = f.watch(t, id, "--until", "update", "--stall-timeout", "10s")
	update := <-pushed
	if code != 0 || doc.Result.WatchState != "commit_update" || doc.Result.CommitSHA != update || doc.Result.CommitSubject != "intermediate step" {
		t.Fatalf("update: %d %+v", code, doc.Result)
	}

	done := f.push(t, "claude/fix-widgets", "Fix widgets", "Tests: go test ./... passed", "Agentctl-Run: "+tag+"\nAgentctl-Status: done")
	code, doc = f.watch(t, id)
	if code != 0 || doc.Result.WatchState != "done" || doc.Result.CommitSHA != done || doc.Result.AgentctlStatus != "done" || doc.Result.RunTag != tag {
		t.Fatalf("done: %d %+v", code, doc.Result)
	}
	if after := f.checkoutState(t); after != before {
		t.Fatalf("watch changed the checkout:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if _, err := os.Stat(filepath.Join(f.root, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("watch wrote FETCH_HEAD: %v", err)
	}
}

func TestClaudeCloudWatchRemoteCheckout(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	disposable := filepath.Join(f.root, "disposable")
	if err := os.Mkdir(disposable, 0700); err != nil {
		t.Fatal(err)
	}
	code, out := f.command(t, "task", "delegate", "--cwd", disposable, "--request-file", f.request, "--prompt-stdin", "--wait")
	if code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	id := resultID(t, out)
	if err := os.Remove(disposable); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	fixtureGit(t, other, "init", "--quiet")
	fixtureGit(t, other, "remote", "add", "origin", "git@github.com:other/widgets.git")
	// Any Git subprocess during validation is a failure, including ls-remote.
	t.Run("reject before polling", func(t *testing.T) {
		bin := t.TempDir()
		marker := filepath.Join(bin, "polled")
		if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		for _, tc := range []struct {
			cwd        string
			code       int
			diagnostic string
		}{
			{"", 8, "watch_remote_cwd_missing"},
			{f.config, 8, "watch_remote_cwd_missing"},
			{other, 2, "watch_remote_repo_mismatch"},
		} {
			args := []string{"await", id, "--watch-remote", "--first-push-timeout", "100ms"}
			if tc.cwd != "" {
				args = append(args, "--cwd", tc.cwd)
			}
			code, out := f.command(t, "", args...)
			if code != tc.code || !strings.Contains(out, tc.diagnostic) || !strings.Contains(out, "--cwd") {
				t.Errorf("invalid checkout %d %s", code, out)
			}
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("git invoked before validating checkout: %v", err)
		}
	})
	sha := f.push(t, "claude/recovered", "WIP")
	before := f.checkoutState(t)
	code, doc := f.watch(t, id, "--cwd", f.root, "--until", "first-push", "--first-push-timeout", "5s")
	if code != 0 || doc.Result.CommitSHA != sha || len(doc.NextActions) == 0 || !reflect.DeepEqual(doc.NextActions[0].Argv, []string{"agentctl", "await", id, "--watch-remote", "--until", "done", "--cwd", f.root}) {
		t.Fatalf("replacement checkout %d %+v", code, doc)
	}
	if f.checkoutState(t) != before {
		t.Fatal("watch modified the replacement checkout")
	}
}

func TestClaudeCloudWatchRemoteBlockedAndInferred(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	id := resultID(t, out)
	// The only new branch has no trailers at all: inferred, and said so.
	f.push(t, "claude/solo", "started")
	code, doc := f.watch(t, id, "--until", "first-push", "--first-push-timeout", "5s")
	if code != 0 || doc.Result.WatchState != "first_push" || doc.Result.Branch != "claude/solo" || doc.Result.Correlation != "inferred_single_branch" {
		t.Fatalf("inferred: %d %+v", code, doc.Result)
	}
	// A second new branch makes inference ambiguous; the trailer decides.
	tag := cloudRunTag("claude-cloud", "test", "test-work-1")
	f.push(t, "claude/tagged", "stuck", "Agentctl-Run: "+tag+"\nAgentctl-Status: blocked")
	code, doc = f.watch(t, id, "--first-push-timeout", "5s")
	if code != 0 || doc.Result.WatchState != "blocked" || doc.Result.Branch != "claude/tagged" || doc.Result.Correlation != "agentctl_run_trailer" {
		t.Fatalf("blocked: %d %+v", code, doc.Result)
	}
}

func TestClaudeCloudWatchRemoteRefusesOtherAdapters(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", codexCloudJSONL, false)
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	code, out = f.command(t, "", "await", resultID(t, out), "--watch-remote")
	if code == 0 || !strings.Contains(out, "watch_remote_unavailable") {
		t.Fatalf("codex-cloud watch: %d %s", code, out)
	}
	if _, problem := parseRemoteWatchArgs([]string{"--watch-remote", "--until", "later"}); problem == nil {
		t.Fatal("accepted --until later")
	}
	if _, problem := parseRemoteWatchArgs([]string{"--watch-remote", "--content"}); problem == nil {
		t.Fatal("accepted --content with --watch-remote")
	}
}

func TestParseAgentctlTrailers(t *testing.T) {
	commit := parseAgentctlTrailers("Fix it\n\nbody\n\nAgentctl-Run: ABCD1234\nagentctl-status: Done\n")
	if commit.Subject != "Fix it" || commit.Run != "abcd1234" || commit.Status != "done" {
		t.Fatalf("trailers = %+v", commit)
	}
	if got := cloudRunTag("claude-cloud", "p", " key "); got != cloudRunTag("claude-cloud", "p", "key") || got == cloudRunTag("claude-cloud", "q", "key") {
		t.Fatalf("run tag %q", got)
	}
}

// The prompt is the value of --cloud, so a prompt starting with '-' is bound
// inline rather than after a "--" that would leave --cloud without a value.
func TestClaudeCloudDashPromptBindsInline(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	f.selectRequest(t, `{"harness":"claude-cloud","model":"claude-opus-5-5","settings":{"handoff_contract":"none"}}`)
	if code, out := f.invoke("--looks-like-a-flag", "--wait"); code != 0 {
		t.Fatalf("delegate %d %s", code, out)
	}
	prompt, _ := os.ReadFile(filepath.Join(f.root, "prompt-adapter"))
	if string(prompt) != "--cloud=--looks-like-a-flag" {
		t.Fatalf("last argv = %q", prompt)
	}
}
