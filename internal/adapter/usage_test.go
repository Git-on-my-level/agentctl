package adapter

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/model"
)

func TestCodexStreamUsage(t *testing.T) {
	record := &processRecord{parser: codexParser{}, done: make(chan struct{})}
	record.ingest([]byte(`{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":100,"output_tokens":8,"reasoning_output_tokens":3,"cache_write_input_tokens":4}}`), false)
	record.ingest([]byte(`{"type":"turn.completed","usage":{"input_tokens":5,"cached_input_tokens":6,"output_tokens":2}}`), false)
	record.ingest([]byte(`{"type":"turn.failed","error":{"message":"failed"},"usage":{"input_tokens":10,"cached_input_tokens":3,"output_tokens":1}}`), false)
	record.finish(errors.New("process failed"))
	want := TokenUsage{Input: 27, Output: 11, CacheRead: 109, CacheWrite: 4, Reasoning: 3}
	if got := record.result.TokenUsage; got == nil || *got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}

func TestClaudeLastResultUsage(t *testing.T) {
	record := &processRecord{parser: claudeParser{}, done: make(chan struct{})}
	record.ingest([]byte(`{"type":"result","subtype":"success","usage":{"input_tokens":10,"output_tokens":1}}`), false)
	record.ingest([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"done","total_cost_usd":0.12,"usage":{"input_tokens":12,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":8}}`), false)
	record.ingest([]byte(`{"type":"result","subtype":"success","usage":{"input_tokens":"invalid"}}`), false)
	record.finish(nil)
	want := TokenUsage{Input: 12, Output: 5, CacheRead: 100, CacheWrite: 8}
	if got := record.result.TokenUsage; got == nil || *got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}

func TestCodexUsageWindowOnFailedVerification(t *testing.T) {
	record, path := newCodexRolloutRecord(t, "550e8400-e29b-41d4-a716-446655440001")
	record.done = make(chan struct{})
	for _, limits := range []map[string]any{
		{"plan_type": "old"},
		{"plan_type": "promax", "primary": map[string]any{"used_percent": 8.0, "window_minutes": 10080, "resets_at": 1800000000}, "secondary": map[string]any{"used_percent": 0, "window_minutes": 300, "resets_at": 1800000001}},
	} {
		appendCodexRollout(t, path, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "token_count", "rate_limits": limits}})
	}
	// No response items, so policy verification fails.
	record.ingest([]byte(`{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":1}}`), false)
	record.finish(nil)
	if record.result.Success || record.result.TokenUsage == nil || record.result.TokenUsage.Input != 3 {
		t.Fatalf("result = %+v", record.result)
	}
	w := record.result.UsageWindow
	if w == nil || w.Plan != "promax" || w.PrimaryUsedPercent == nil || *w.PrimaryUsedPercent != 8 || w.PrimaryWindowMinutes != 10080 || w.PrimaryResetsAt == nil || w.PrimaryResetsAt.Unix() != 1800000000 || w.SecondaryUsedPercent == nil || *w.SecondaryUsedPercent != 0 || w.SecondaryWindowMinutes != 300 || w.SecondaryResetsAt == nil || w.SecondaryResetsAt.Unix() != 1800000001 {
		t.Fatalf("window = %+v", w)
	}
}

func TestUsageIdentity(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CODEX_HOME", "/parent/.codex-9")
	for _, tc := range []struct{ harness, launcher, env, modelName, pool, account, billing string }{
		{"codex", "codex", "HOME=/home/user", "", "", "codex", "subscription"},
		{"codex", "codex", "OPENAI_API_KEY=", "", "team.eu", "team.eu", ""},
		{"codex-cloud", "codex", "CODEX_API_KEY=present", "", "2.pool", "2.pool", ""},
		{"claude-code", "claude", "ANTHROPIC_API_KEY=present", "", "team.eu", "team.eu", ""},
		{"codex", "codex", "ANTHROPIC_API_KEY=present", "", "", "codex", "subscription"},
		{"codex", "codex", "CODEX_HOME=/home/user/codex-home", "", "", "codex", "subscription"},
		{"codex", "codex", "CODEX_HOME=/work/.codex-2", "", "", "codex-2", "subscription"},
		{"codex-cloud", "codex-2", "HOME=/home/user", "", "", "codex-2", "subscription"},
		{"claude-code", "claude", "CLAUDE_CONFIG_DIR=/work/.claude-2", "", "", "claude-2", "subscription"},
		{"claude-cloud", "claude", "CLAUDE_CONFIG_DIR=/work/user@example.com", "", "", "claude", "subscription"},
		{"opencode", "opencode", "", "morph/agent", "", "morph", "subscription"},
		{"opencode", "opencode", "", "zai/model", "", "zai", ""},
		{"codex", "codex", "CODEX_HOME=/work/.codex-2", "", "pool-a", "pool-a", "subscription"},
	} {
		d := &model.DelegationBinding{Resolved: model.DelegationTarget{Harness: tc.harness, Model: tc.modelName}}
		if tc.pool != "" {
			d.Capacity = &model.DelegationCapacity{Account: tc.pool}
		}
		e := model.Execution{Delegation: d}
		RecordUsageIdentity(&e, []string{tc.launcher}, []string{tc.env}, "")
		if e.UsageAccount != tc.account || e.Billing != tc.billing {
			t.Errorf("%+v: got %q, %q", tc, e.UsageAccount, e.Billing)
		}
	}
}

func TestUsageIdentityInheritedKey(t *testing.T) {
	for _, tc := range []struct{ harness, key string }{
		{"codex", "OPENAI_API_KEY"}, {"codex-cloud", "CODEX_API_KEY"}, {"claude-cloud", "ANTHROPIC_API_KEY"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv(tc.key, "present")
			e := model.Execution{Delegation: &model.DelegationBinding{Resolved: model.DelegationTarget{Harness: tc.harness}}}
			RecordUsageIdentity(&e, []string{tc.harness}, nil, "")
			if e.Billing != "" {
				t.Fatal("inherited key labeled subscription")
			}
		})
	}
}

func TestCodexUsageWindowTail(t *testing.T) {
	const thread = "550e8400-e29b-41d4-a716-446655440001"
	const valid = `{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"plan_type":"pro"}}}` + "\n"
	record, path := newCodexRolloutRecord(t, thread)
	for name, tail := range map[string]string{
		"null":     valid + `{"type":"event_msg","payload":{"type":"token_count","rate_limits":null}}`,
		"array":    valid + `{"type":"event_msg","payload":{"type":"token_count","rate_limits":[]}}`,
		"cap":      valid + strings.Repeat("{}\n", codexRolloutMaxRecords),
		"boundary": "old\n" + valid + strings.Repeat(" ", codexRolloutMaxLineBytes-len(valid)),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tail), 0600); err != nil {
				t.Fatal(err)
			}
			if got := codexUsageWindow(record.codexHome, thread); got == nil || got.Plan != "pro" {
				t.Fatalf("window = %+v", got)
			}
		})
	}
}

func TestCodexUsageRejectsReplacedFile(t *testing.T) {
	const thread = "550e8400-e29b-41d4-a716-446655440001"
	record, path := newCodexRolloutRecord(t, thread)
	appendCodexRollout(t, path, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "token_count", "rate_limits": map[string]any{"plan_type": "pro"}}})
	file, found, err := latestCodexRollout(record.codexHome, thread)
	if err != nil || !found {
		t.Fatal("missing rollout")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if got, _ := readCodexUsage(file, thread, nil); got != nil {
		t.Fatal("followed replaced symlink")
	}
}

func TestCodexUsageObservedThread(t *testing.T) {
	const thread = "550e8400-e29b-41d4-a716-446655440001"
	for _, observed := range []string{thread, "123"} {
		record, path := newCodexRolloutRecord(t, thread)
		record.done = make(chan struct{})
		if observed == thread {
			record.codexRolloutCheckpoint.ThreadID = "550e8400-e29b-41d4-a716-446655440002"
		}
		record.ref.OpaqueID = observed
		appendCodexRollout(t, path, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "token_count", "rate_limits": map[string]any{"plan_type": "pro"}}})
		record.finish(errors.New("failed"))
		if record.result.UsageWindow == nil {
			t.Fatalf("missing window for %s", observed)
		}
	}
}

func TestCodexFailedTurnRolloutUsage(t *testing.T) {
	const thread = "550e8400-e29b-41d4-a716-446655440001"
	snapshot := func(input, cached, output int) map[string]any {
		return map[string]any{"type": "event_msg", "payload": map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": map[string]any{"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output}}}}
	}
	for _, resumed := range []bool{false, true} {
		record, path := newCodexRolloutRecord(t, thread)
		record.done = make(chan struct{})
		if resumed {
			appendCodexRollout(t, path, snapshot(100, 40, 10))
			record.codexRolloutCheckpoint = codexRolloutCheckpointForLaunch(record.codexHome, thread)
			appendCodexRollout(t, path, snapshot(105, 42, 11), snapshot(120, 50, 13), snapshot(120, 50, 13))
		} else {
			appendCodexRollout(t, path, snapshot(20, 10, 3))
		}
		record.ingest([]byte(`{"type":"turn.failed","error":{"message":"failed"}}`), false)
		record.finish(errors.New("failed"))
		want := TokenUsage{Input: 10, CacheRead: 10, Output: 3}
		if got := record.result.TokenUsage; got == nil || *got != want {
			t.Fatalf("resumed=%v usage=%+v", resumed, got)
		}
	}
}
