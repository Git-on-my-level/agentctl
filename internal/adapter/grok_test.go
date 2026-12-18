package adapter

import (
	"fmt"
	"io"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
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

func grokFinished(t *testing.T, lines []string, exit int) *Result {
	t.Helper()
	p := &processRecord{parser: grokParser{}, ref: SourceRef{Adapter: "grok"}, maxOutput: 1 << 20, done: make(chan struct{})}
	for _, line := range lines {
		p.ingest([]byte(line), false)
	}
	p.mu.Lock()
	obs := p.result
	p.mu.Unlock()
	if obs == nil {
		t.Fatalf("no parsed result for %v", lines)
	}
	var err error
	if exit != 0 {
		err = fakeExitError(t, exit)
	}
	p.finish(err)
	return p.result
}

func TestGrokExitReconcilesTerminalFrame(t *testing.T) {
	ok := `{"type":"result","subtype":"success","session_id":"s","result":"answer"}`
	if r := grokFinished(t, []string{ok}, 0); !r.Success || r.State != StateCompleted || r.ExitCode == nil || *r.ExitCode != 0 {
		t.Fatalf("clean exit: %+v", r)
	}
	if r := grokFinished(t, []string{ok}, 3); r.Success || r.State != StateFailed || r.Content != "" || r.ExitCode == nil || *r.ExitCode != 3 {
		t.Fatalf("nonzero exit after success frame: %+v", r)
	}
	r := grokFinished(t, []string{`{"type":"error","error":{"code":"rate_limit_exceeded","message":"private"}}`}, 1)
	if r.Success || r.State != StateFailed || r.ExitCode == nil || *r.ExitCode != 1 || !strings.Contains(r.Error, "quota") {
		t.Fatalf("structured failure lost its cause or exit code: %+v", r)
	}
}

func TestGrokRejectsOversizedArgvPrompt(t *testing.T) {
	small := []string{"grok", "-p", strings.Repeat("a", maxGrokArgBytes)}
	if err := ValidateInvocationPrompt("grok", small, PromptDeliveryArgv, nil); err != nil {
		t.Fatal(err)
	}
	big := []string{"grok", "-p", strings.Repeat("a", maxGrokArgBytes+1)}
	if err := ValidateInvocationPrompt("grok", big, PromptDeliveryArgv, nil); err == nil || !strings.Contains(err.Error(), "limited to") {
		t.Fatalf("accepted a prompt that would fail with E2BIG: %v", err)
	}
}

func TestGrokResumeKeepsInlinePromptFlag(t *testing.T) {
	argv := []string{"grok", "-m", "grok-4.7", "-p=--- brief"}
	base, err := steerBaseArgv(argv, PromptDeliveryArgv, 1)
	if err != nil || !reflect.DeepEqual(base, []string{"grok", "-m", "grok-4.7", "-p"}) {
		t.Fatalf("%v %v", base, err)
	}
	if got := NegotiateResume(NewGrok().Manifest(), argv, PromptDeliveryArgv, 1); got.Status != CapabilitySupported {
		t.Fatalf("dash-leading prompt lost resume: %+v", got)
	}
	// A prompt after -- (promptArgs 2) and an ordinary prompt keep their old handling.
	if base, err := steerBaseArgv([]string{"grok", "-p", "--", "-x"}, PromptDeliveryArgv, 2); err != nil || !reflect.DeepEqual(base, []string{"grok", "-p"}) {
		t.Fatalf("%v %v", base, err)
	}
	if base, err := steerBaseArgv([]string{"openclaw", "-m", "-p=x"}, PromptDeliveryArgv, 1); err != nil || !reflect.DeepEqual(base, []string{"openclaw", "-m"}) {
		t.Fatalf("%v %v", base, err)
	}
}

func fakeExitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	if err == nil {
		t.Fatal("expected a nonzero exit")
	}
	return err
}

func readGrokStdout(stdout io.Reader) *processRecord {
	a := NewGrok().(*NativeAdapter)
	p := &processRecord{parser: a.config.Parser, wholeStdout: a.config.WholeStdout, ref: SourceRef{Adapter: "grok"}, done: make(chan struct{})}
	p.pipes.Add(1)
	a.readPipe(p, stdout, false)
	return p
}

func TestGrokTerminalAfterProgressBudget(t *testing.T) {
	progress := `{"type":"assistant","text":"` + strings.Repeat("x", 4096) + `"}` + "\n"
	prefix := strings.Repeat(progress, defaultOutputLimit/len(progress)+1)
	p := readGrokStdout(strings.NewReader(prefix + `{"type":"result","result":"final"}`))
	p.finish(nil)
	if p.result == nil || !p.result.Success || p.result.Content != "final" {
		t.Fatalf("lost terminal frame after %d bytes of progress", len(prefix))
	}
}

func TestGrokFragmentedFrames(t *testing.T) {
	const stream = `Hooks loaded with 2 errors.
[
  {"type":"result","result":"injected"}
]
{"type":"assistant","text":"escaped quote \" and braces } ]"}
{"type":"result","result":"final { \\"}`
	p := readGrokStdout(iotest.OneByteReader(strings.NewReader(stream)))
	p.finish(nil)
	if p.result == nil || !p.result.Success || p.result.Content != `final { \` {
		t.Fatalf("unexpected fragmented result: %+v", p.result)
	}
}

func TestGrokLargeTerminalDocument(t *testing.T) {
	answer := strings.Repeat("x", 1<<20)
	document := fmt.Sprintf(`{
  "type": "result",
  "text": %q,
  "result": %q
}`, answer, answer)
	p := readGrokStdout(strings.NewReader(document))
	p.finish(nil)
	if p.result == nil || !p.result.Success || p.result.Content != answer || p.result.ContentTruncated {
		t.Fatalf("lost or truncated answer from %d-byte terminal document", len(document))
	}
}

func TestGrokDrainsOversizedStdout(t *testing.T) {
	stdout := strings.NewReader(`{"type":"result","result":"` + strings.Repeat("x", maxStructuredRecordBytes+(256<<10)) + `"}`)
	p := readGrokStdout(stdout)
	if remaining := stdout.Len(); remaining != 0 {
		t.Fatalf("left %d bytes unread on stdout", remaining)
	}
	if p.result != nil || !reflect.DeepEqual(p.parseWarnings, []string{diagnosticRecordTooLarge}) {
		t.Fatalf("expected only a record size warning, got result=%t warnings=%v", p.result != nil, p.parseWarnings)
	}
}

func TestGrok10112Stdout(t *testing.T) {
	// Sanitized --output-format json --permission-mode plan response.
	const document = `{
  "text": "HELLO",
  "stopReason": "end_turn",
  "sessionId": "fixture",
  "requestId": "request",
  "cwd": "/fixture",
  "thought": "private",
  "usage": {
    "input_tokens": 12528,
    "cache_read_input_tokens": 3840,
    "cache_creation_input_tokens": 0,
    "output_tokens": 102,
    "reasoning_tokens": 101,
    "total_tokens": 16470,
    "inputTokens": 12528,
    "outputTokens": 102,
    "cacheReadTokens": 3840,
    "cacheWriteTokens": 0,
    "reasoningTokens": 101
  },
  "num_turns": 1,
  "total_cost_usd": 0.00937992,
  "total_cost_usd_ticks": 93799200,
  "modelUsage": {
    "grok-4.7-build": {
      "inputTokens": 12528,
      "outputTokens": 102,
      "cacheReadInputTokens": 3840,
      "cacheCreationInputTokens": 0,
      "modelCalls": 1,
      "costUSD": 0.00937992
    }
  },
  "type": "result",
  "subtype": "success",
  "is_error": false,
  "duration_ms": 3026,
  "duration_api_ms": 3026,
  "result": "HELLO",
  "session_id": "fixture"
}`
	answer := strings.Repeat("HELLO", 1200)
	p := readGrokStdout(strings.NewReader("Hooks loaded with 2 errors. See /hooks or grok inspect.\n" + strings.ReplaceAll(document, "HELLO", answer)))
	p.finish(nil)
	if p.result == nil || !p.result.Success || p.result.Content != answer || p.ref.OpaqueID != "fixture" {
		t.Fatalf("result=%+v ref=%+v", p.result, p.ref)
	}
	for _, input := range []string{`{"type":"tool_result","nested":
{"type":"result","result":"injected"}
}`, document[:len(document)-1]} {
		if p := readGrokStdout(strings.NewReader(input)); p.result != nil {
			t.Fatalf("unexpected terminal result: %+v", p.result)
		}
	}
}
