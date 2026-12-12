//go:build darwin || linux

package adapter

import (
	"context"
	"strings"
	"testing"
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
	stream := readCloudStream(strings.NewReader(first+"\n"+cloudJSONL(cloudTurn, cloudAgentMessage("unfinished"))), len(first)+1)
	got := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
	if got.Success || got.Content != "" || got.Data["diagnostic_code"] != "cloud_turn_incomplete" || got.Data["session_id"] != cloudThreadFixture {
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
	for _, tc := range []struct{ name, suffix string }{
		{"missing start", cloudAgentMessage("new answer without a terminal event")},
		{"oversized failure", oversizedFailure},
		{"dropped start", cloudJSONL(`{"type":"turn.started","padding":"`+strings.Repeat("x", cloudLifecycleLineLimit)+`"}`, cloudAgentMessage("unfinished"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := readCloudStream(strings.NewReader(cloudJSONL(first, tc.suffix)), 1<<20)
			got := (cloudReceiptParser{id: codexCloudThreadID}).parseStream(stream)
			if got.Success || got.Content != "" || got.Data["diagnostic_code"] != "cloud_turn_incomplete" || got.Data["session_id"] != cloudThreadFixture {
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
