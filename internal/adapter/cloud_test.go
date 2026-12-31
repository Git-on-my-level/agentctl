package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const cloudThreadFixture = "6b1b323c-e9dc-83ec-afaf-28589cd60159"

func cloudJSONL(lines ...string) string { return strings.Join(lines, "\n") }

var (
	cloudStarted   = `{"type":"thread.started","thread_id":"` + cloudThreadFixture + `"}`
	cloudTurn      = `{"type":"turn.started"}`
	cloudAnswer    = `{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"PRIVATE ANSWER","phase":"final_answer"}}`
	cloudCompleted = `{"type":"turn.completed","usage":{"input_tokens":0,"output_tokens":0}}`
)

func writeCloudLauncher(t *testing.T, dir, stdout, exit string) string {
	t.Helper()
	bin := filepath.Join(dir, "launcher")
	data := filepath.Join(dir, "stdout.jsonl")
	if err := os.WriteFile(data, []byte(stdout+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+data+"'\nexit "+exit+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestCloudLaunchReceiptUsesExitStatus(t *testing.T) {
	big := `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 3<<20) + `"}}`
	for _, tc := range []struct {
		name, stdout, exit, id, diagnostic, content string
	}{
		{"completed", cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted), "0", cloudThreadFixture, "", "PRIVATE ANSWER"},
		{"output beyond the record limit", cloudJSONL(cloudStarted, cloudTurn, big, big, cloudCompleted), "0", cloudThreadFixture, "", ""},
		{"nonzero exit", cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted), "4", cloudThreadFixture, "", ""},
		{"turn failed", cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, `{"type":"turn.failed","error":{"message":"cloud said no"}}`), "0", cloudThreadFixture, "cloud_turn_failed", ""},
		{"turn incomplete", cloudJSONL(cloudStarted, cloudTurn, cloudAnswer), "0", cloudThreadFixture, "cloud_turn_incomplete", ""},
		{"retried error then completed", cloudJSONL(cloudStarted, cloudTurn, `{"type":"error","message":"reconnecting"}`, cloudCompleted), "0", cloudThreadFixture, "", ""},
		{"string error payload", cloudJSONL(cloudStarted, cloudTurn, `{"type":"turn.failed","error":"quota exhausted"}`), "0", cloudThreadFixture, "cloud_turn_failed", ""},
		{"no thread", "Error: thread/start failed: gRPC failed", "1", "", "cloud_receipt_missing", ""},
		{"malformed thread", `{"type":"thread.started","thread_id":"--option"}` + "\n" + cloudCompleted, "0", "", "cloud_receipt_missing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeCloudLauncher(t, t.TempDir(), tc.stdout, tc.exit)
			a, args := NewCodexCloud(), []string{bin, "exec", "--cloud", "--env", "fixture", "task"}
			got, err := a.Launch(context.Background(), LaunchRequest{Argv: args})
			if err != nil || got.Result == nil {
				t.Fatalf("launch: %+v %v", got, err)
			}
			id, _ := got.Result.Data["session_id"].(string)
			diagnostic, _ := got.Result.Data["diagnostic_code"].(string)
			wantSuccess := tc.diagnostic == "" && tc.exit == "0"
			if id != tc.id || got.Result.Success != wantSuccess || got.Result.Content != tc.content || (tc.diagnostic != "" && diagnostic != tc.diagnostic) {
				t.Fatalf("result: %+v", got.Result)
			}
			if _, ok := got.Result.Data["session_url"]; ok {
				t.Fatalf("receipt invented a session URL: %+v", got.Result.Data)
			}
			// A failed turn is a diagnostic, never an answer.
			if !wantSuccess && strings.Contains(got.Result.Summary+got.Result.Error+got.Result.Content, "PRIVATE ANSWER") {
				t.Fatalf("failed receipt kept transcript content: %+v", got.Result)
			}
			if tc.id != "" && got.Result.SessionRef.OpaqueID != tc.id {
				t.Fatalf("session ref does not name the cloud thread: %+v", got.Result.SessionRef)
			}
		})
	}
}

func TestCodexCloudRequiresExecCloud(t *testing.T) {
	bin := writeCloudLauncher(t, t.TempDir(), cloudJSONL(cloudStarted, cloudCompleted), "0")
	for _, argv := range [][]string{{bin, "cloud", "exec", "--env", "fixture", "task"}, {bin, "exec", "task"}, {bin}} {
		if _, err := NewCodexCloud().Launch(context.Background(), LaunchRequest{Argv: argv}); err == nil {
			t.Fatalf("launched %v", argv)
		}
	}
}

func TestCloudResultWaitsForLauncherExitAfterStdoutCloses(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "launcher")
	script := "#!/bin/sh\nprintf '%s\\n' '" + cloudStarted + "'\nexec 1>&-\nwhile [ ! -f release ]; do sleep 0.01; done\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := NewCodexCloud().(*cloudAdapter)
	launch, err := a.Launch(ctx, LaunchRequest{Argv: []string{bin, "exec", "--cloud", "--env", "fixture", "task"}, Cwd: dir, StartOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	record := a.recordFor(launch.Session.Ref)
	for {
		record.mu.Lock()
		drained := record.cloudSubmission != nil || record.result != nil
		record.mu.Unlock()
		if drained {
			break
		}
		if err := waitPoll(ctx, time.Millisecond); err != nil {
			t.Fatal("stdout was not drained:", err)
		}
	}
	req := ResultRequest{Ref: launch.Session.Ref}
	if got, err := a.Result(ctx, req); err != nil || got.State != StateRunning || got.Success {
		t.Fatalf("result before launcher exit: %+v, %v", got, err)
	}
	if err := a.Cancel(ctx, CancelRequest{Ref: launch.Session.Ref, Signal: "kill"}); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Result(ctx, req); err != nil || got.State != StateCancelled || got.Success || got.Data["session_id"] != cloudThreadFixture {
		t.Fatalf("result after cancellation: %+v, %v", got, err)
	}
}

// The receipt schema must accept every ID the parser records.
func TestCloudReceiptSchemaAcceptsThreadIDs(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "schemas", "execution.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			CloudReceipt struct {
				Properties struct {
					SessionID struct {
						Pattern string `json:"pattern"`
					} `json:"session_id"`
				} `json:"properties"`
			} `json:"cloud_receipt"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	pattern, err := regexp.Compile(schema.Properties.CloudReceipt.Properties.SessionID.Pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{cloudThreadFixture, "task_e_fixture"} {
		if !pattern.MatchString(id) {
			t.Errorf("receipt schema rejects %q", id)
		}
	}
	if !IsCodexCloudThreadID(cloudThreadFixture) || IsCodexCloudThreadID("task_e_fixture") {
		t.Fatal("thread ID classification changed")
	}
}

func cloudAgentMessage(text string) string {
	body, _ := json.Marshal(map[string]any{"type": "item.completed", "item": map[string]any{"id": "item_9", "type": "agent_message", "text": text}})
	return string(body)
}

// The answer is the last agent_message of the last turn; earlier messages,
// earlier turns and oversized lines never become it, and it is cut to the
// result-content bound.
func TestReadCloudStreamKeepsBoundedFinalAnswer(t *testing.T) {
	huge := `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("y", cloudAnswerLineLimit+10) + `"}}`
	long := strings.Repeat("é", cloudAnswerLimit) // two bytes a rune: twice the bound
	for _, tc := range []struct {
		name, stdout, answer string
		truncated            bool
	}{
		{"last message wins", cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("draft"), cloudAgentMessage("final"), cloudCompleted), "final", false},
		{"new turn resets the answer", cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("first turn"), cloudCompleted, cloudTurn, cloudCompleted), "", false},
		{"oversized item skipped", cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("kept"), huge, cloudCompleted), "kept", false},
		{"long answer truncated", cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage(long), cloudCompleted), long[:cloudAnswerLimit], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := readCloudStream(strings.NewReader(tc.stdout+"\n"), 1<<20)
			if stream.answer != tc.answer || stream.answerTruncated != tc.truncated {
				t.Fatalf("answer %d bytes truncated=%v, want %d bytes truncated=%v", len(stream.answer), stream.answerTruncated, len(tc.answer), tc.truncated)
			}
			if strings.Contains(string(stream.lifecycle), "agent_message") || strings.Contains(string(stream.lifecycle), "yyyy") {
				t.Fatal("lifecycle kept item lines")
			}
			obs := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
			if !obs.Success || obs.Content != tc.answer || obs.ContentTruncated != tc.truncated {
				t.Fatalf("observation: success=%v content=%d bytes", obs.Success, len(obs.Content))
			}
		})
	}
}

func TestCodexCloudResumeArgv(t *testing.T) {
	base := []string{"/opt/codex-2", "exec", "--cloud", "--env", "owner~asenvcfg_ab", "--skip-git-repo-check", "--json", "-m", "gpt-x", "-"}
	got, err := ContinuationArgv("codex-cloud", base, PromptDeliveryStdin, cloudThreadFixture)
	want := []string{"/opt/codex-2", "exec", "resume", "--cloud", "--skip-git-repo-check", "--json", cloudThreadFixture, "-"}
	if err != nil || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("resume argv = %v, %v; want %v", got, err, want)
	}
	// A follow-up turn continues from the argv that already resumes.
	again, err := ContinuationArgv("codex-cloud", got, PromptDeliveryStdin, cloudThreadFixture)
	if err != nil || strings.Join(again, " ") != strings.Join(want, " ") {
		t.Fatalf("second resume argv = %v, %v", again, err)
	}
	for _, tc := range []struct {
		name     string
		base     []string
		delivery string
	}{
		{"argv delivery", base, PromptDeliveryArgv},
		{"not cloud", []string{"/opt/codex", "exec", "--json", "-"}, PromptDeliveryStdin},
		{"no json", []string{"/opt/codex", "exec", "--cloud", "--env", "e", "-"}, PromptDeliveryStdin},
	} {
		if _, err := ContinuationArgv("codex-cloud", tc.base, tc.delivery, cloudThreadFixture); err == nil {
			t.Errorf("%s: resumed", tc.name)
		}
	}
	// A UUID alone cannot prove an incomplete turn. Generic recovery stays closed.
	if _, err := FailedContinuationArgv("codex-cloud", base, PromptDeliveryStdin, cloudThreadFixture); err == nil {
		t.Fatal("failed-turn recovery allowed")
	}
	manifest := NewCodexCloud().Manifest()
	if capability := NegotiateResume(manifest, base, PromptDeliveryStdin, 0); capability.Status != CapabilitySupported {
		t.Fatalf("resume capability: %+v", capability)
	}
	if capability := NegotiateSteer(manifest, base, PromptDeliveryStdin, 0); capability.Status != CapabilityUnavailable {
		t.Fatalf("steer capability: %+v", capability)
	}
	if capability := NegotiateInvocation(manifest, base, CapabilityResultContent); capability.Status != CapabilitySupported {
		t.Fatalf("result content capability: %+v", capability)
	}
}

func TestCodexCloudLaunchAcceptsResume(t *testing.T) {
	dir := t.TempDir()
	bin := writeCloudLauncher(t, dir, cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("second answer"), cloudCompleted), "0")
	got, err := NewCodexCloud().Launch(context.Background(), LaunchRequest{Argv: []string{bin, "exec", "resume", "--cloud", "--skip-git-repo-check", "--json", cloudThreadFixture, "-"}, Cwd: dir})
	if err != nil || got.Result == nil || !got.Result.Success || got.Result.Content != "second answer" {
		t.Fatalf("resume launch: %+v %v", got.Result, err)
	}
}

func TestCloudStreamPreservesWhitespaceAndInvalidatesOversizedFinalAnswer(t *testing.T) {
	// Trailing newline must stay intact and must not flip answerTruncated.
	withNewline := cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("answer with newline\n"), cloudCompleted)
	stream := readCloudStream(strings.NewReader(withNewline), 64<<10)
	if stream.answer != "answer with newline\n" || stream.answerTruncated {
		t.Fatalf("whitespace answer altered or truncated: %q truncated=%v", stream.answer, stream.answerTruncated)
	}

	// An oversized (>4 MiB) final agent_message must clear an earlier intermediate answer.
	huge := strings.Repeat("a", cloudAnswerLineLimit+128)
	oversizedFinal := cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("earlier draft"), cloudAgentMessage(huge), cloudCompleted)
	stream = readCloudStream(strings.NewReader(oversizedFinal), 64<<10)
	if stream.answer != "" {
		t.Fatalf("stale intermediate answer survived oversized final agent_message: %q", stream.answer)
	}
}

func TestCodexCloudStderrDiagnostics(t *testing.T) {
	for _, tc := range []struct{ stdout, stderr, code string }{
		{cloudStarted, "Error: app-server stream disconnected: Cloud stream ended. Reopen the conversation to reconnect.", "stream_disconnected"},
		{cloudStarted, "Cloud stream ended.", "stream_disconnected"},
		{"", "Error: remote thread already has an active turn", "cloud_turn_active"},
		{"", "Error: remote thread already has an active turn\nNot logged in", CodexCloudAuthRequired},
		{cloudJSONL(cloudStarted, `{"type":"turn.failed"}`), "Error: app-server stream disconnected", "cloud_turn_failed"},
		{"", "Error: some other active turn", "cloud_receipt_missing"},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "launcher")
		script := "#!/bin/sh\necho '" + tc.stdout + "'\necho 'private-value' >&2\necho '" + tc.stderr + "' >&2\nexit 1\n"
		if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		got, err := NewCodexCloud().Launch(t.Context(), LaunchRequest{Argv: []string{bin, "exec", "--cloud", "--json"}})
		if err != nil || got.Result == nil || got.Result.Data["diagnostic_code"] != tc.code || got.Result.Success {
			t.Fatalf("%q: %+v %v", tc.stderr, got.Result, err)
		}
		if raw, err := json.Marshal(got.Result); err != nil || strings.Contains(string(raw), "private-value") || tc.stdout == "" && got.Result.Data["session_id"] != nil {
			t.Fatalf("unsafe result: %s %v", raw, err)
		}
	}
}
