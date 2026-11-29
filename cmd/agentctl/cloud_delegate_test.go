package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/ids"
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

func TestNewCloudCLIDelegations(t *testing.T) {
	for _, tc := range []struct{ harness, script, receipt, needle string }{
		{"codex-cloud", `[ "$1/$2/$3/$4/$5/$6/$7/$8/$9/${10}" = 'cloud/exec/--env/override-env/--branch/review/one/-c/model="fixture-model"/--/PRIVATE PROMPT' ] || exit 3
printf '%s\n' 'Created task task_e_fixture: https://chatgpt.com/codex/cloud/tasks/task_e_fixture'`, "task_e_fixture", `"cloud","exec","--env","override-env","--branch","review/one","-c"`},
		{"claude-cloud", `[ "$1/$2/$3/$4/$5/$6" = '--cloud/PRIVATE PROMPT/--environment/default-env/--model/fixture-model' ] || exit 3
printf '%s\n' 'https://claude.ai/code/cse_fixture?private=value'`, "cse_fixture", `"--cloud","--environment","default-env","--model","fixture-model"`},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			f := cloudFixture(t, tc.harness, "git@github.com:owner/project.git", tc.script, tc.harness == "claude-cloud")
			if tc.harness == "claude-cloud" {
				f.selectRequest(t, `{"pool":"cloud"}`)
			}
			branch := "fixture/main"
			if tc.harness == "codex-cloud" {
				code, plan := f.invoke("PRIVATE PROMPT", "--plan")
				if code != 0 || !strings.Contains(plan, `"--env","default-env","--branch","fixture/main"`) {
					t.Fatalf("default plan %d %s", code, plan)
				}
				f.selectRequest(t, `{"harness":"codex-cloud","model":"fixture-model","settings":{"environment":"override-env","branch":"review/one"}}`)
				branch = "review/one"
			}
			code, plan := f.invoke("PRIVATE PROMPT", "--plan", "--detach")
			if code != 0 || !strings.Contains(plan, tc.needle) || !strings.Contains(plan, `"branch":"`+branch+`","repo":"owner/project"`) || strings.Contains(plan, "PRIVATE PROMPT") {
				t.Fatalf("plan %d %s", code, plan)
			}
			for _, path := range []string{f.journal, f.count, f.probe} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("plan created %s or stat failed: %v", path, err)
				}
			}
			code, out := f.invoke("PRIVATE PROMPT", "--wait")
			if code != 0 || !strings.Contains(out, `"session_id":"`+tc.receipt+`"`) || strings.Contains(out, "PRIVATE PROMPT") || strings.Contains(out, "private=value") {
				t.Fatalf("wait %d %s", code, out)
			}
			if tc.harness == "codex-cloud" {
				for _, action := range []string{"status", "diff", "apply"} {
					if !strings.Contains(out, `"cloud","`+action+`","task_e_fixture"`) {
						t.Errorf("missing %s action: %s", action, out)
					}
				}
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
			if err != nil || execution.Workspace != nil || execution.CloudReceipt == nil || execution.CloudReceipt.SessionID != tc.receipt {
				t.Fatalf("cloud execution = %+v, error = %v", execution, err)
			}
			code, replay := f.invoke("PRIVATE PROMPT", "--wait")
			launches, err := os.ReadFile(f.count)
			if code != 0 || !strings.Contains(replay, `"reused":true`) || err != nil || string(launches) != "launch\n" {
				t.Fatalf("replay %d %s, launches %q (%v)", code, replay, launches, err)
			}
		})
	}
}

func TestCursorCloudHandoffNeverStartsAProcess(t *testing.T) {
	f := cloudFixture(t, "cursor-cloud", "https://github.com/owner/project.git", "exit 5", true)
	f.selectRequest(t, `{"pool":"cloud","settings":{"branch":"review/one"}}`)
	// Git itself is unavailable after setup. Handoff must only read metadata.
	t.Setenv("PATH", t.TempDir())
	for _, flags := range [][]string{{"--plan"}, nil, {"--detach"}, {"--wait"}} {
		code, out := f.invoke("PRIVATE PROMPT", flags...)
		for _, want := range []string{`"launch_status":"handoff"`, `"host_tool":"CloudAgent"`, `"model":"fixture-model"`, `"repo":"owner/project"`, `"branch":"review/one"`, `"prompt_stdin":true`, "Invoke Grok Bot", `"pool":"cloud"`} {
			if code != 0 || !strings.Contains(out, want) {
				t.Fatalf("handoff %v exit %d missing %s: %s", flags, code, want, out)
			}
		}
		if strings.Contains(out, "PRIVATE PROMPT") {
			t.Fatalf("prompt leaked into handoff: %s", out)
		}
	}
	if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
		t.Fatalf("handoff created a journal or stat failed: %v", err)
	}
	prompt := filepath.Join(f.root, "task.txt")
	if err := os.WriteFile(prompt, []byte("PRIVATE PROMPT"), 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"cursor-cloud","model":"fixture-model"}`)
	code, out := f.command(t, "", "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-file", prompt)
	if code != 0 || !strings.Contains(out, `"prompt_path":`) || !strings.Contains(out, `"branch":"fixture/main"`) || strings.Contains(out, "prompt_stdin") {
		t.Fatalf("file handoff %d: %s", code, out)
	}
}

func TestCloudDelegationRejectsInvalidTargets(t *testing.T) {
	for _, harness := range []string{"codex-cloud", "claude-cloud", "cursor-cloud"} {
		t.Run(harness, func(t *testing.T) {
			f := cloudFixture(t, harness, "https://gitlab.com/owner/project.git", "exit 5", false)
			code, out := f.invoke("task", "--plan")
			if code == 0 || !strings.Contains(out, "delegate_cloud_repository_unavailable") {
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
