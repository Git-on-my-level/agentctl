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
		name, stdout, exit, id, diagnostic string
	}{
		{"completed", cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted), "0", cloudThreadFixture, ""},
		{"output beyond the record limit", cloudJSONL(cloudStarted, cloudTurn, big, big, cloudCompleted), "0", cloudThreadFixture, ""},
		{"nonzero exit", cloudJSONL(cloudStarted, cloudTurn, cloudCompleted), "4", cloudThreadFixture, ""},
		{"turn failed", cloudJSONL(cloudStarted, cloudTurn, `{"type":"turn.failed","error":{"message":"cloud said no"}}`), "0", cloudThreadFixture, "cloud_turn_failed"},
		{"turn incomplete", cloudJSONL(cloudStarted, cloudTurn), "0", cloudThreadFixture, "cloud_turn_incomplete"},
		{"retried error then completed", cloudJSONL(cloudStarted, cloudTurn, `{"type":"error","message":"reconnecting"}`, cloudCompleted), "0", cloudThreadFixture, ""},
		{"string error payload", cloudJSONL(cloudStarted, cloudTurn, `{"type":"turn.failed","error":"quota exhausted"}`), "0", cloudThreadFixture, "cloud_turn_failed"},
		{"no thread", "Error: thread/start failed: gRPC failed", "1", "", "cloud_receipt_missing"},
		{"malformed thread", `{"type":"thread.started","thread_id":"--option"}` + "\n" + cloudCompleted, "0", "", "cloud_receipt_missing"},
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
			if id != tc.id || got.Result.Success != wantSuccess || got.Result.Content != "" || (tc.diagnostic != "" && diagnostic != tc.diagnostic) {
				t.Fatalf("result: %+v", got.Result)
			}
			if _, ok := got.Result.Data["session_url"]; ok {
				t.Fatalf("receipt invented a session URL: %+v", got.Result.Data)
			}
			if strings.Contains(got.Result.Summary+got.Result.Error, "PRIVATE ANSWER") {
				t.Fatalf("receipt kept transcript content: %+v", got.Result)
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
