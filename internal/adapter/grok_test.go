package adapter

import (
	"reflect"
	"strings"
	"testing"
)

func TestGrokStream(t *testing.T) {
	p := grokParser{}
	for _, line := range []string{"Hooks loaded with 2 errors. See /hooks or grok inspect.", "malformed", `{"type":"assistant","text":"partial"}`, `{"type":"tool_result","result":"injected"}`} {
		if o := p.Parse([]byte(line), false); o.Terminal || o.Content != "" || o.Error != "" {
			t.Fatalf("%+v", o)
		}
	}
	line := []byte(`{"type":"result","subtype":"success","is_error":false,"session_id":"session-1","text":"copy","result":"  final\n","usage":{}}`)
	if o := p.Parse(line, true); o.Terminal || o.SessionID != "" {
		t.Fatalf("stderr authorized a result: %+v", o)
	}
	if o := p.Parse(line, false); !o.Terminal || !o.Success || o.SessionID != "session-1" || o.Content != "  final\n" {
		t.Fatalf("%+v", o)
	}
	if o := p.Parse([]byte(`{"type":"result","text":"ok","sessionId":"camel"}`), false); !o.Success || o.SessionID != "camel" || o.Content != "ok" {
		t.Fatalf("%+v", o)
	}
}

func TestGrokFailure(t *testing.T) {
	for _, tc := range []struct {
		line  string
		quota bool
	}{
		{`{"type":"result","subtype":"success","is_error":true,"result":"HTTP 429 private" }`, true},
		{`{"type":"result","subtype":"error","result":"weekly limit reached"}`, true},
		{`{"type":"error","error":{"code":"rate_limit_exceeded","message":"private"}}`, true},
		{`{"type":"result","is_error":true,"error":"xAI quota exceeded"}`, true},
		{`{"type":"result","subtype":"success","is_error":true,"result":"private"}`, false},
		{`{"type":"result","subtype":"success","result":""}`, false},
	} {
		o := (grokParser{}).Parse([]byte(tc.line), false)
		if !o.Terminal || o.Success || o.State != StateFailed || o.Content != "" || o.Error == "" || strings.Contains(o.Error, "private") || strings.Contains(o.Error, "quota") != tc.quota {
			t.Fatalf("%s => %+v", tc.line, o)
		}
	}
	p := &processRecord{parser: grokParser{}, ref: SourceRef{Adapter: "grok"}, maxOutput: 1 << 20}
	p.ingest([]byte("Hooks loaded with 2 errors."), true)
	p.ingest([]byte("HTTP 429 Too Many Requests"), true)
	if p.stderrDiagnostic == nil || p.stderrDiagnostic.Code != "quota_exceeded" {
		t.Fatalf("%+v", p.stderrDiagnostic)
	}
}

func TestGrokContinuation(t *testing.T) {
	base := []string{"grok", "--permission-mode", "plan", "--no-subagents", "-r", "old", "-p"}
	got, err := ContinuationArgv("grok", base, PromptDeliveryArgv, "new")
	if err != nil || !reflect.DeepEqual(got, []string{"grok", "--permission-mode", "plan", "--no-subagents", "-r", "new", "-p"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, id := range []string{"", "--always-approve", "two words"} {
		if _, err := ContinuationArgv("grok", base, PromptDeliveryArgv, id); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
}
