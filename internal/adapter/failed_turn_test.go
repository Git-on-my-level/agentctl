package adapter

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Issue #79: a failed turn must never be recorded as a completed one.
func TestFailedTurnIsNeverSuccess(t *testing.T) {
	const (
		thread    = `{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}`
		partial   = `{"type":"item.completed","item":{"type":"agent_message","text":"partial"}}`
		capacity  = `{"type":"error","message":"Selected model is at capacity. Please try a different model."}`
		failed    = `{"type":"turn.failed","error":{"message":"Selected model is at capacity. Please try a different model."}}`
		completed = `{"type":"turn.completed"}`
		success   = `{"type":"result","subtype":"success","is_error":false,"result":"answer"}`
	)
	for _, tc := range []struct {
		name    string
		adapter Adapter
		lines   []string
		exit    int
		want    string // error text; empty means the turn succeeded
	}{
		{"codex reported stream", NewCodex(), []string{thread, partial, capacity, failed}, 0, "at capacity"},
		{"codex error event alone", NewCodex(), []string{thread, partial, capacity}, 0, "at capacity"},
		{"codex completed after fatal error", NewCodex(), []string{thread, capacity, partial, completed}, 1, "at capacity"},
		{"codex completed then exit 1", NewCodex(), []string{thread, partial, completed}, 1, "exited unsuccessfully"},
		{"codex recovered error", NewCodex(), []string{thread, capacity, partial, completed}, 0, ""},
		{"claude success then exit 1", NewClaudeCode(), []string{success}, 1, "exited unsuccessfully"},
		{"cursor success then exit 1", NewCursor(), []string{success}, 1, "exited unsuccessfully"},
		{"omp success then exit 1", NewOMP(), []string{success}, 1, "exited unsuccessfully"},
		{"claude max turns", NewClaudeCode(), []string{`{"type":"result","subtype":"error_max_turns","is_error":false}`}, 0, "error_max_turns"},
		{"claude execution error", NewClaudeCode(), []string{`{"type":"result","subtype":"error_during_execution"}`}, 0, "error_during_execution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := "printf '%s\\n' '" + strings.Join(tc.lines, "' '") + fmt.Sprintf("'\nexit %d", tc.exit)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			launch, err := tc.adapter.Launch(ctx, LaunchRequest{Argv: []string{fixtureExecutable(t, script)}, DiscoveryWindow: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			result, err := tc.adapter.Wait(ctx, launch.Session.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if !result.Success || result.State != StateCompleted || result.Content != "partial" {
					t.Fatalf("result=%#v", result)
				}
				return
			}
			if result.Success || result.State != StateFailed || result.Content != "" || !strings.Contains(result.Error, tc.want) {
				t.Fatalf("result=%#v", result)
			}
			if tc.exit != 0 && (result.ExitCode == nil || *result.ExitCode != tc.exit) {
				t.Fatalf("exit code=%v, want %d", result.ExitCode, tc.exit)
			}
		})
	}
}

func TestStreamedResultUntilExit(t *testing.T) {
	for _, parser := range []outputParser{cursorParser{}, claudeParser{}, ompParser{}, hermesParser{}, zcodeParser{}} {
		t.Run(parser.Name(), func(t *testing.T) {
			p := &processRecord{parser: parser, done: make(chan struct{}), result: &Result{State: StateCompleted, Success: true, Content: "answer"}}
			a := &NativeAdapter{}
			if p.resultReadyLocked() || a.currentResult(p) != nil {
				t.Error("published before exit")
			}
			p.finish(nil)
			if got := a.currentResult(p); got == nil || !got.Success || got.Content != "answer" {
				t.Fatalf("after exit: %+v", got)
			}
		})
	}
}
