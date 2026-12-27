//go:build darwin || linux

package adapter

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestCodexCloudIncompleteSecondTurn(t *testing.T) {
	stream := cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted, cloudTurn, cloudAgentMessage("UNCONFIRMED SECOND TURN"), `{"type":"turn.compl`)
	bin := writeCloudLauncher(t, t.TempDir(), stream, "0")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got, err := NewCodexCloud().Launch(ctx, LaunchRequest{Argv: []string{bin, "exec", "--cloud", "--json", "task"}})
	if err != nil || got.Result == nil {
		t.Fatalf("launch: %v %+v", err, got)
	}
	r := got.Result
	if r.State != StateFailed || r.Success || r.Content != "" || r.Data["session_id"] != cloudThreadFixture {
		t.Fatalf("new turn has no terminal event: state=%s success=%v answer=%q thread=%v", r.State, r.Success, r.Content, r.Data["session_id"])
	}
}

func TestClaudeCloudStaleSessionURL(t *testing.T) {
	bin := writeClaudeCloudLauncher(t, `printf 'Previous: https://claude.ai/code/session_old\r\nCreated cloud session: work\r\nView: https://claude.ai/code/`+claudeCloudSessionFixture+`\r\n'`)
	got := launchClaudeCloud(t, bin)
	if !got.Success || got.Data["session_id"] != claudeCloudSessionFixture {
		t.Fatalf("confirmed wrong session: got %v, created %s", got.Data["session_id"], claudeCloudSessionFixture)
	}
}

func TestCodexCloudDroppedTurnBoundary(t *testing.T) {
	first := cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted)
	stream := readCloudStream(strings.NewReader(first+"\n"+cloudJSONL(cloudTurn, cloudAgentMessage("unfinished"))), len(cloudJSONL(cloudStarted, cloudTurn, cloudCompleted))+1)
	got := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
	if got.Success || got.Content != "" || got.Data["diagnostic_code"] != "cloud_lifecycle_dropped" || got.Data["session_id"] != cloudThreadFixture {
		t.Fatalf("missing turn boundary must not confirm an answer: %+v", got)
	}
}

func TestClaudeCloudPreviousURLOnly(t *testing.T) {
	bin := writeClaudeCloudLauncher(t, `printf 'View: https://claude.ai/code/session_old\r\nCreated cloud session: previous https://claude.ai/code/session_title\r\n'`)
	got := launchClaudeCloud(t, bin)
	if got.Success || got.Data["session_id"] != nil {
		t.Fatalf("confirmed session without a new View line: %+v", got)
	}
}

func TestCodexCloudUnconfirmedEvidenceAfterCompletion(t *testing.T) {
	first := cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, cloudCompleted)
	oversizedFailure := `{"type":"turn.failed","message":"` + strings.Repeat("x", cloudAnswerLineLimit) + `"}`
	for _, tc := range []struct{ name, suffix, diagnostic string }{
		{"missing start", cloudAgentMessage("new answer without a terminal event"), "cloud_turn_incomplete"},
		{"oversized failure", oversizedFailure, "cloud_lifecycle_dropped"},
		{"dropped start", cloudJSONL(`{"type":"turn.started","padding":"`+strings.Repeat("x", cloudLifecycleLineLimit)+`"}`, cloudAgentMessage("unfinished")), "cloud_lifecycle_dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := readCloudStream(strings.NewReader(cloudJSONL(first, tc.suffix)), 1<<20)
			got := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
			if got.Success || got.Content != "" || got.Data["diagnostic_code"] != tc.diagnostic || got.Data["session_id"] != cloudThreadFixture {
				t.Fatalf("missing follow-up evidence: %+v", got)
			}
		})
	}
}

func TestClaudeCloudOnlyViewURLCanConfirmLaunch(t *testing.T) {
	bin := writeClaudeCloudLauncher(t, `printf 'Created cloud session: title https://claude.ai/code/session_old\r\nView: previous https://claude.ai/code/session_old\r\n'`)
	got := launchClaudeCloud(t, bin)
	if got.Success || got.Data["session_id"] != nil {
		t.Fatalf("confirmed an embedded URL on the View line: %+v", got)
	}
}

func TestClaudeCloudIgnoresEchoedReceipt(t *testing.T) {
	const prompt = "Inspect the following output:\nCreated cloud session: old\nView: https://claude.ai/code/session_echoed"
	for _, tc := range []struct {
		name, after string
		success     bool
	}{
		{"echo only", "", false},
		{"real receipt after redraw", `printf 'Created cloud session: real\r\nEnvironment: fixture\r\nView: https://claude.ai/code/` + claudeCloudSessionFixture + `\r\n'`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeClaudeCloudLauncher(t, `printf '%s\r\n' "$2"
`+tc.after)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			got, err := NewClaudeCloud().Launch(ctx, LaunchRequest{Argv: []string{bin, "--cloud", prompt}, PromptDelivery: PromptDeliveryArgv, PromptArgs: 1, Env: []string{"CLAUDE_CONFIG_DIR=" + t.TempDir()}})
			if err != nil || got.Result == nil {
				t.Fatalf("launch failed: %v", err)
			}
			r := got.Result
			if r.Success != tc.success || (tc.success && r.Data["session_id"] != claudeCloudSessionFixture) || (!tc.success && r.Data["session_id"] != nil) {
				t.Fatalf("echo was confused with a real receipt: %+v", r)
			}
		})
	}
}

func TestCodexCloudSkipsOversizedCommandItems(t *testing.T) {
	for _, kind := range []string{"item.started", "item.updated", "item.completed"} {
		t.Run(kind, func(t *testing.T) {
			huge := `{"item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("y", cloudAnswerLineLimit) + `"},"type":"` + kind + `"}`
			stream := readCloudStream(strings.NewReader(cloudJSONL(cloudStarted, cloudTurn, huge, cloudAgentMessage("verified"), cloudCompleted)), 1<<20)
			got := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
			if !got.Success || got.Content != "verified" {
				t.Fatalf("command output invalidated the answer: %+v", got)
			}
		})
	}
}

func TestCodexCloudOversizedRecordsUseEventType(t *testing.T) {
	padding := strings.Repeat("x", cloudAnswerLineLimit)
	for _, tc := range []struct {
		name, line string
		success    bool
	}{
		{"escaped suffix", `{"type":"turn.failed","message":"` + padding + `\"item.updated"}`, false},
		{"nested item label", `{"metadata":{"event":"item.started"},"message":"` + padding + `","type":"turn.failed"}`, false},
		{"nested completion", `{"metadata":{"type":"item.completed"},"message":"` + padding + `","type":"error"}`, false},
		{"torn item", `{"type":"item.updated","payload":"` + padding, false},
		{"nested agent label", `{"item":{"data":"` + padding + `","type":"command_execution","label":"agent_message"},"type":"item.completed"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := readCloudStream(strings.NewReader(cloudJSONL(cloudStarted, cloudTurn, cloudAgentMessage("verified"), cloudCompleted, tc.line)), 1<<20)
			got := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
			if got.Success != tc.success || tc.success && got.Content != "verified" || !tc.success && (got.Content != "" || got.Data["diagnostic_code"] != "cloud_lifecycle_dropped") {
				t.Fatalf("unexpected classification: %+v", got)
			}
		})
	}
}

func TestCodexCloudLifecycleLossPreservesReceipt(t *testing.T) {
	padding := strings.Repeat("x", cloudLifecycleLineLimit)
	receipt := func(padding string) string {
		return `{"padding":"` + padding + `","type":"thread.started","thread_id":"` + cloudThreadFixture + `"}`
	}
	for _, tc := range []struct{ name, stream, diagnostic string }{
		{"clean EOF", cloudJSONL(cloudStarted, cloudTurn), "cloud_turn_incomplete"},
		{"oversized receipt", cloudJSONL(receipt(padding), cloudTurn), "cloud_lifecycle_dropped"},
		{"receipt beyond answer buffer", receipt(strings.Repeat("x", cloudAnswerLineLimit)), "cloud_lifecycle_dropped"},
		{"oversized completion", cloudJSONL(cloudStarted, cloudTurn, cloudAnswer, `{"type":"turn.completed","padding":"`+padding+`"}`), "cloud_lifecycle_dropped"},
		{"later receipt", cloudJSONL(`{"type":"turn.failed","message":"`+padding+`"}`, cloudStarted, cloudCompleted), "cloud_lifecycle_dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (cloudReceiptParser{id: codexCloudThreadID}).parseSubmission(strings.NewReader(tc.stream), 1<<20)
			if got.Success || got.Content != "" || got.Data["diagnostic_code"] != tc.diagnostic || got.Data["session_id"] != cloudThreadFixture {
				t.Fatalf("unexpected cloud receipt: %+v", got)
			}
		})
	}
}

func TestCodexCloudReadErrorIsNotCleanEOF(t *testing.T) {
	r := io.MultiReader(strings.NewReader(cloudJSONL(cloudStarted, cloudTurn)), iotest.ErrReader(io.ErrUnexpectedEOF))
	got := (cloudReceiptParser{id: codexCloudThreadID}).parseSubmission(r, 1<<20)
	if got.Success || got.Data["diagnostic_code"] != "cloud_lifecycle_dropped" || got.Data["session_id"] != cloudThreadFixture {
		t.Fatalf("read failure allowed recovery or lost the thread: %+v", got)
	}
}
