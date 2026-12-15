//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// Make the ordinary delegate fixture the only executable available. The
// repository selector reads .git/config directly. Git itself is deliberately
// absent, so even the best-effort Claude baseline cannot contact an origin.
func reliabilityFixture(t *testing.T, harness, body string) delegateFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	f := newDelegateFixture(t, body)
	dir := filepath.Join(f.root, ".git")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[remote \"origin\"]\n url = https://github.com/acme/widgets.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env, name := "default-env", "fixture-model"
	if harness == "claude-cloud" {
		env, name = claudeEnvWidgets, "claude-opus-5-5"
	}
	profile := config.Profile{
		Adapters:         map[string]config.Adapter{harness: {Executable: filepath.Join(f.root, "cursor-agent"), Environment: env}},
		AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: harness, Model: name, Family: "cloud-family"}}},
	}
	raw, err := json.Marshal(config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": profile}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"`+harness+`","model":"`+name+`"}`)
	return f
}

const reliabilityPrompt = "PRIVATE RELIABILITY PROMPT"

// Run the first delivery in a separate process. Its output channel is broken
// after the launcher finishes. No in-memory registry can help the next caller.
func TestProviderReliabilityLostDeliveryProcess(t *testing.T) {
	if os.Getenv("AGENTCTL_TEST_LOST_DELIVERY") != "1" {
		return
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.stdout = failingWriter{}
	a.stdin = strings.NewReader(reliabilityPrompt)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	i := slices.Index(os.Args, "--")
	if i < 0 {
		t.Fatal("missing child arguments")
	}
	if code := a.run(ctx, os.Args[i+1:]); code != 70 {
		t.Fatalf("broken delivery exit=%d stderr=%s", code, &stderr)
	}
}

func loseProviderDelivery(t *testing.T, f delegateFixture) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, exe, "-test.run=^TestProviderReliabilityLostDeliveryProcess$", "--", "--config", f.config, "--journal", f.journal, "delegate", "--cwd", f.root, "--request-file", f.request, "--prompt-stdin", "--wait")
	child.Env = []string{"AGENTCTL_TEST_LOST_DELIVERY=1", "HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "CLAUDE_CONFIG_DIR=" + os.Getenv("CLAUDE_CONFIG_DIR"), "CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("delivery process: %v %s", err, out)
	}
}

func reliabilityRecord(t *testing.T, f delegateFixture, collected bool) (model.Execution, model.Outcome) {
	t.Helper()
	j, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	rows, err := j.ListExecutions(t.Context(), false)
	if err != nil || len(rows) != 1 {
		t.Fatalf("executions=%d err=%v", len(rows), err)
	}
	e := rows[0]
	o, err := j.GetOutcome(t.Context(), e.ID)
	if err != nil || o.State != e.State {
		t.Fatalf("outcome=%+v err=%v", o, err)
	}
	idx, err := j.AcknowledgementIndex(t.Context())
	ack, ok := idx.ByID[e.ID]
	if err != nil || idx.Unreconciled(e) == collected || ok != collected || ok && ack.Source != store.AcknowledgementResult {
		t.Fatalf("collection=%+v want collected=%v err=%v", idx, collected, err)
	}
	return e, o
}

func checkProviderFailure(t *testing.T, code int, raw, id string, replay bool) {
	t.Helper()
	var doc output.ErrorDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || code != 11 || doc.OK || doc.Error == nil || doc.Error.Code != output.CodeExecutionFailed || doc.Error.Details["execution_id"] != id {
		t.Fatalf("failure exit=%d want id=%s: %s", code, id, raw)
	}
	for _, key := range []string{"reused", "replayed"} {
		if (doc.Error.Details[key] == true) != replay {
			t.Fatalf("%s want %v: %s", key, replay, raw)
		}
	}
}

func checkProviderSuccess(t *testing.T, code int, raw string, e model.Execution, answer string) {
	t.Helper()
	var doc struct {
		OK     bool
		Result struct {
			ID      string
			State   model.State
			Reused  bool
			Receipt *model.CloudReceipt `json:"cloud_receipt"`
			Outcome *model.Outcome
		}
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	r := doc.Result
	if code != 0 || !doc.OK || !r.Reused || r.ID != e.ID.String() || r.State != model.StateCompleted || r.Receipt == nil || r.Receipt.SessionID != e.CloudReceipt.SessionID || r.Receipt.Collection != e.CloudReceipt.Collection {
		t.Fatalf("replayed receipt exit=%d %s", code, raw)
	}
	if answer == "" {
		if r.Outcome != nil {
			t.Fatalf("submission invented an outcome: %s", raw)
		}
	} else if r.Outcome == nil || r.Outcome.Content == nil || r.Outcome.Content.Text != answer {
		t.Fatalf("lost confirmed answer: %s", raw)
	}
}

func TestProviderReliabilityReplay(t *testing.T) {
	const banner = `printf 'Created cloud session: work\r\n'`
	const view = `printf 'View: https://claude.ai/code/` + claudeSession + `\r\n'`
	const partial = `printf '%s\n' '{"type":"thread.started","thread_id":"` + codexCloudThread + `"}' '{"type":"turn.started"}' '{"type":"item.completed","item":{"type":"agent_message","text":"STALE FRAGMENT"}}'`
	for _, tc := range []struct {
		harness, name, body, session, answer string
		success                              bool
	}{
		{"codex-cloud", "lost_delivery", codexCloudJSONL, codexCloudThread, "PRIVATE ANSWER", true},
		{"claude-cloud", "lost_delivery", banner + "\n" + view, claudeSession, "", true},
		{"codex-cloud", "torn_terminal", partial + "\n" + `printf '%s' '{"type":"turn.compl'`, codexCloudThread, "", false},
		{"codex-cloud", "no_thread", `printf '%s\n' '{"type":"turn.completed"}'`, "", "", false},
		{"claude-cloud", "banner_only", banner, "", "", false},
		{"claude-cloud", "url_only", view, "", "", false},
	} {
		t.Run(tc.harness+"/"+tc.name, func(t *testing.T) {
			f := reliabilityFixture(t, tc.harness, tc.body)
			var first string
			var initialCode int
			if tc.success {
				loseProviderDelivery(t, f)
			} else {
				initialCode, first = f.invoke(reliabilityPrompt, "--wait")
			}
			e, o := reliabilityRecord(t, f, false)
			want := model.StateFailed
			if tc.success {
				want = model.StateCompleted
			} else {
				checkProviderFailure(t, initialCode, first, e.ID.String(), false)
			}
			if e.Adapter != tc.harness || e.State != want || (o.Content != nil) != (tc.answer != "") || o.Content != nil && o.Content.Text != tc.answer {
				t.Fatalf("state=%s adapter=%s outcome=%+v", e.State, e.Adapter, o)
			}
			receipt := e.CloudReceipt
			if (receipt != nil) != (tc.session != "") || receipt != nil && receipt.SessionID != tc.session {
				t.Fatalf("receipt=%+v", receipt)
			}
			if tc.harness == "claude-cloud" && tc.success && (receipt.Collection != model.CloudCollectionAsyncSession || receipt.Watch == nil || receipt.Watch.BaselineStatus != model.CloudWatchBaselineUnavailable) {
				t.Fatalf("submission only, no remote evidence: %+v", receipt)
			}
			// A new app must recover the journal without even re-probing the launcher.
			probe := filepath.Join(f.root, "cursor-agent.probes")
			before, err := os.ReadFile(probe)
			if err != nil || string(before) != "auth\n" {
				t.Fatalf("initial probes=%q err=%v", before, err)
			}
			// Even a now-refused preflight must not hide the durable result.
			writeAuthStatus(t, filepath.Join(f.root, "cursor-agent"), "exit 78")
			for range 2 {
				code, raw := f.invoke(reliabilityPrompt, "--wait")
				if strings.Contains(raw+first, "STALE FRAGMENT") || strings.Contains(raw+first, reliabilityPrompt) {
					t.Fatal("prompt or partial answer escaped")
				}
				if tc.success {
					checkProviderSuccess(t, code, raw, e, tc.answer)
				} else {
					checkProviderFailure(t, code, raw, e.ID.String(), true)
				}
			}
			if code, raw := f.invoke("changed input", "--wait"); code != 8 || !strings.Contains(raw, `"code":"conflict"`) {
				t.Fatalf("key collision exit=%d %s", code, raw)
			}
			after, err := os.ReadFile(probe)
			if err != nil || !bytes.Equal(before, after) || f.launches(t) != 1 {
				t.Fatalf("duplicate side effect: probes=%q launches=%d err=%v", after, f.launches(t), err)
			}
			again, outcome := reliabilityRecord(t, f, tc.success)
			if again.ID != e.ID || again.Revision != e.Revision || outcome.Revision != o.Revision {
				t.Fatal("replay rewrote execution or outcome")
			}
			// Losing the receipt from a previously completed record must not turn
			// the stored answer or terminal bit into proof of a cloud handoff.
			if tc.success {
				again.CloudReceipt = nil
				var stdout, stderr bytes.Buffer
				a := testApp(&stdout, &stderr)
				p := a.collectDelegation(t.Context(), output.Renderer{Writer: &stdout}, common{journalPath: f.journal}, again, delegateOptions{wait: true}, true)
				if p == nil || p.Code != output.CodeExecutionUnknown || p.ExitCode != 13 || p.Details["execution_id"] != e.ID.String() || stdout.Len() != 0 {
					t.Fatalf("missing receipt: problem=%v stdout=%s", p, &stdout)
				}
			}
		})
	}
}
