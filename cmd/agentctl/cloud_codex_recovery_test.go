package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const incompleteCloudStart = `printf '%s\n' '{"type":"thread.started","thread_id":"` + codexCloudThread + `"}' '{"type":"turn.started"}'
`

func TestCodexCloudExplicitIncompleteRecovery(t *testing.T) {
	for _, tc := range []struct{ name, stderr, code string }{
		{"cloud stream ended", "echo 'Error: app-server stream disconnected: Cloud stream ended. Reopen the conversation to reconnect.' >&2", "stream_disconnected"},
		{"clean EOF", "exit 0", "native_execution_failed"},
		{"legacy generic failure", "echo 'opaque warning' >&2", "native_execution_failed"},
		{"stream loss", "echo 'opaque warning' >&2\necho 'stream disconnected before completion: private-value' >&2", "stream_disconnected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", `if [ "$2" = "resume" ]; then
  [ "$*" = "exec resume --cloud --skip-git-repo-check --json `+codexCloudThread+` -" ] || exit 2
  [ "$(cat)" = "review progress" ] || exit 3
  `+codexCloudJSONL+`
  exit 0
fi
`+incompleteCloudStart+tc.stderr+"\nexit 1", false)
			code, failure := f.invoke("original", "--wait")
			if code != 11 || !strings.Contains(failure, `"code":"`+tc.code+`"`) || strings.Contains(failure, "private-value") {
				t.Fatalf("delegate %d: %s", code, failure)
			}
			id := failureExecutionIDFromOutput(t, failure)
			if tc.code == "stream_disconnected" {
				_, status := f.command(t, "", "status", id)
				for _, want := range []string{`"kind":"network"`, `"retryable":true`, `"stderr":{"code":"stream_disconnected"`, "Remote work may still be running", "Use continue only if this execution has a verified thread receipt and the remote turn has finished."} {
					if !strings.Contains(status, want) || strings.Contains(status, "private-value") {
						t.Fatalf("status missing %q or leaked stderr: %s", want, status)
					}
				}
			}
			args := []string{"continue", id, "--request-key", "follow", "--prompt-stdin"}
			if code, plan := f.command(t, "review progress", append(args, "--plan")...); code != 0 ||
				!strings.Contains(plan, `"exec","resume","--cloud","--skip-git-repo-check","--json","<native-session>","-"`) ||
				strings.Contains(plan, codexCloudThread) || f.launches(t) != 1 {
				t.Fatalf("plan %d: %s", code, plan)
			}
			for i := 0; i < 2; i++ {
				if code, answer := f.command(t, "review progress", append(args, "--wait", "--content")...); code != 0 || answer != "PRIVATE ANSWER" || f.launches(t) != 2 {
					t.Fatalf("continue attempt %d: %d %s", i, code, answer)
				}
			}
			if code, out := f.command(t, "more", "continue", id, "--request-key", "stale", "--prompt-stdin"); code == 0 || !strings.Contains(out, "continue_not_latest") || f.launches(t) != 2 {
				t.Fatalf("stale source: %d %s", code, out)
			}
		})
	}
}

func TestCodexCloudRecoveryRefusals(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"missing receipt", "echo 'idle timeout waiting for SSE' >&2"},
		{"invalid receipt", strings.ReplaceAll(incompleteCloudStart, codexCloudThread, "task_e_legacy")},
		{"explicit failure", incompleteCloudStart + `printf '%s\n' '{"type":"turn.failed","error":{"message":"cloud said no"}}'
echo 'stream disconnected before completion' >&2`},
		{"auth event", incompleteCloudStart + `printf '%s\n' '{"type":"error","message":"401 Unauthorized"}'`},
		{"auth after disconnect", incompleteCloudStart + "echo 'idle timeout waiting for SSE' >&2\necho 'Not logged in' >&2"},
		{"auth exit", incompleteCloudStart + "exit 78"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", tc.body+"\nexit 1", false)
			code, failure := f.invoke("original", "--wait")
			if code == 0 {
				t.Fatalf("delegate succeeded: %s", failure)
			}
			if tc.name == "missing receipt" && !strings.Contains(failure, "only if this execution has a verified thread receipt") {
				t.Fatalf("missing receipt guidance: %s", failure)
			}
			id := failureExecutionIDFromOutput(t, failure)
			if code, out := f.command(t, "more", "continue", id, "--request-key", "follow", "--prompt-stdin"); code != 5 || !strings.Contains(out, "continue_route_unavailable") || f.launches(t) != 1 {
				t.Fatalf("continue %d: %s", code, out)
			}
		})
	}
}

func TestCodexCloudRecoveryChecksReceiptAndLogin(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", incompleteCloudStart+"exit 1", false)
	_, failure := f.invoke("original", "--wait")
	id, err := ids.ParseExecutionID(failureExecutionIDFromOutput(t, failure))
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Open(f.journal, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	source, err := journal.GetExecution(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, receipt := range []*model.CloudReceipt{nil, {}, {SessionID: "task_e_legacy"}, {SessionID: "11111111-1111-4111-8111-111111111111"}} {
		source.CloudReceipt = receipt
		if session, err := incompleteCodexCloudSession(context.Background(), journal, source); err != nil || session != "" {
			t.Fatalf("accepted receipt %+v: %q %v", receipt, session, err)
		}
	}
	source.CloudReceipt = &model.CloudReceipt{SessionID: codexCloudThread}
	source.SourceBindings = nil
	if session, err := incompleteCodexCloudSession(context.Background(), journal, source); err != nil || session != codexCloudThread {
		t.Fatalf("receipt without duplicate binding: %q %v", session, err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "cursor-agent.auth"), []byte("echo 'Not logged in' >&2\nexit 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, out := f.command(t, "more", "continue", id.String(), "--request-key", "follow", "--prompt-stdin"); code != 7 || !strings.Contains(out, "codex_cloud_auth_required") || f.launches(t) != 1 {
		t.Fatalf("signed out: %d %s", code, out)
	}
}

func TestCodexCloudDroppedLifecycleCannotContinue(t *testing.T) {
	body := `printf '%s\n' '{"type":"thread.started","thread_id":"` + codexCloudThread + `","padding":"` + strings.Repeat("x", 65<<10) + `"}' '{"type":"turn.started"}'
echo 'stream disconnected before completion' >&2
exit 1`
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", body, false)
	code, failure := f.invoke("original", "--wait")
	if code != 11 || !strings.Contains(failure, `"code":"cloud_lifecycle_dropped"`) {
		t.Fatalf("delegate %d: %s", code, failure)
	}
	id := failureExecutionIDFromOutput(t, failure)
	if code, status := f.command(t, "", "status", id); code != 0 || !strings.Contains(status, `"cloud_receipt":{"session_id":"`+codexCloudThread+`"`) ||
		!strings.Contains(status, `"kind":"observation"`) || !strings.Contains(status, `"retryable":false`) {
		t.Fatalf("status %d: %s", code, status)
	}
	if code, out := f.command(t, "more", "continue", id, "--request-key", "follow", "--prompt-stdin"); code != 5 || !strings.Contains(out, "continue_route_unavailable") || f.launches(t) != 1 {
		t.Fatalf("continue %d: %s", code, out)
	}
}

func TestCodexCloudActiveResume(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", `if [ "$2" = "resume" ] && [ ! -f finished ]; then
  echo 'private-value' >&2
  echo 'Error: remote thread already has an active turn' >&2
  exit 1
fi
`+codexCloudJSONL, false)
	code, out := f.invoke("original", "--wait")
	if code != 0 {
		t.Fatal(out)
	}
	id := resultID(t, out)
	follow := func(key string) (int, string) {
		return f.command(t, "follow up", "continue", id, "--request-key", key, "--prompt-stdin", "--wait")
	}
	code, failure := follow("early")
	if code != 11 || !strings.Contains(failure, `"code":"cloud_turn_active"`) || !strings.Contains(failure, `"retryable":true`) || strings.Contains(failure, "private-value") {
		t.Fatalf("early resume %d: %s", code, failure)
	}
	failedID := failureExecutionIDFromOutput(t, failure)
	for _, command := range []string{"status", "await"} {
		_, out := f.command(t, "", command, failedID)
		if !strings.Contains(out, `"code":"cloud_turn_active"`) || !strings.Contains(out, `"stderr":{"code":"unclassified"`) || !strings.Contains(out, "Wait for it to finish") || strings.Contains(out, "private-value") {
			t.Fatalf("%s: %s", command, out)
		}
	}
	if err := os.WriteFile(filepath.Join(f.root, "finished"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if code, out := follow("early"); code != 11 || f.launches(t) != 2 {
		t.Fatalf("replay %d: %s", code, out)
	}
	if code, out := follow("later"); code != 0 || f.launches(t) != 3 {
		t.Fatalf("retry %d: %s", code, out)
	}
}
