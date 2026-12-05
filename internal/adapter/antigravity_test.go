package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const antigravitySessionFixture = "12345678-1234-1234-1234-123456789abc"

func agyFrames(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("testdata/antigravity/success.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestAntigravityParser(t *testing.T) {
	frames := agyFrames(t)
	tests := []struct {
		name, terminal, content, source string
		mutate                          func(*antigravityParser)
		success                         bool
	}{
		{"terminal response", frames[6], "terminal answer\n", "assistant_terminal_result", nil, true},
		{"assistant fallback", strings.Replace(frames[6], "terminal answer\\n", "", 1), "fallback answer", "assistant_message_fallback", nil, true},
		{"failed turn", `{"event":"result","result":{"conversation_id":"` + antigravitySessionFixture + `","status":"ERROR","response":"private partial answer","error":"token=private-secret"}}`, "", "", nil, false},
		{"malformed frame invalidates fallback", strings.Replace(frames[6], "terminal answer\\n", "", 1), "", "", func(p *antigravityParser) {
			p.Parse([]byte(`{"event":"step_update","step_update":`), false)
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &antigravityParser{}
			init := p.Parse([]byte(frames[0]), false)
			if init.SessionID != antigravitySessionFixture || init.Terminal {
				t.Fatalf("unexpected init: %+v", init)
			}
			for _, frame := range frames[1:6] {
				obs := p.Parse([]byte(frame), false)
				if obs.Terminal || obs.Content != "" || obs.Error != "" || len(obs.Data) != 0 {
					t.Fatalf("step leaked into results or metadata: %+v", obs)
				}
			}
			if tc.mutate != nil {
				tc.mutate(p)
			}
			if foreign := p.Parse([]byte(strings.ReplaceAll(frames[6], antigravitySessionFixture, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")), false); foreign.Terminal || foreign.SessionID != "" {
				t.Fatalf("accepted a result from another conversation: %+v", foreign)
			}
			obs := p.Parse([]byte(tc.terminal), false)
			if !obs.Terminal || obs.Success != tc.success || obs.Content != tc.content ||
				(tc.success && obs.ContentSource != tc.source) || strings.Contains(obs.Error, "private") {
				t.Fatalf("terminal=%+v", obs)
			}
			if tc.success && (obs.TokenUsage == nil || *obs.TokenUsage != (TokenUsage{Input: 17331, Output: 19, Reasoning: 17, CacheRead: 3})) {
				t.Fatalf("usage=%+v", obs.TokenUsage)
			}
		})
	}
}

func TestAntigravityBoundsFallbackAndRejectsInvalidUsage(t *testing.T) {
	frames := agyFrames(t)
	p := &antigravityParser{}
	p.Parse([]byte(frames[0]), false)
	p.Parse([]byte(frames[1]), false)
	p.Parse([]byte(strings.Replace(frames[4], `"fallback"`, `"`+strings.Repeat("é", 1<<19)+`"`, 1)), false)
	p.Parse([]byte(frames[5]), false)
	result := p.Parse([]byte(strings.Replace(frames[6], "terminal answer\\n", "", 1)), false)
	if !result.Success || !result.ContentTruncated || len(result.Content) != 1<<20 || !utf8.ValidString(result.Content) {
		t.Fatalf("success=%t truncated=%t bytes=%d", result.Success, result.ContentTruncated, len(result.Content))
	}
	bad := map[string]any{"input_tokens": "8", "output_tokens": json.Number("-1"), "thinking_tokens": json.Number("9007199254740993"), "cache_read_tokens": json.Number("1.2")}
	if usage := antigravityTokenUsage(bad); usage != nil {
		t.Fatalf("invalid usage retained: %+v", usage)
	}
}

func TestAntigravityProbeAndInvocationCapabilities(t *testing.T) {
	a := NewAntigravity()
	bin := fixtureExecutable(t, `[ "$1" = --version ] || exit 9; printf '1.5.25\n'`)
	ctx := boundedContext(t)
	probe, err := a.Probe(ctx, ProbeRequest{Executable: bin})
	if err != nil || probe.BackendVersion != "1.5.25" || !probe.ReadOnly || probe.Executable != bin {
		t.Fatalf("probe=%+v err=%v", probe, err)
	}
	m := a.Manifest()
	if m.Adapter != "antigravity" || !slices.Equal(m.StructuredOutput.DiscoveryKeys, []string{"conversation_id"}) ||
		len(m.ProbeActions) != 1 || m.ProbeActions[0].WritesCache || m.ProbeActions[0].SideEffectClass != "read_only" {
		t.Fatalf("manifest=%+v", m)
	}
	stream := []string{bin, "--input-format=stream-json", "--output-format", "stream-json"}
	oneShot := []string{bin, "-p", "task", "--output-format=stream-json"}
	evidence := InvocationPrompt{Delivery: PromptDeliveryStream, Bytes: 5}
	for _, capability := range []CapabilityName{CapabilityLaunch, CapabilityResultContent} {
		if got := NegotiateInvocation(m, stream, capability, evidence); got.Status != CapabilitySupported {
			t.Fatalf("managed %s=%+v", capability, got)
		}
		if got := NegotiateInvocation(m, oneShot, capability); got.Status != CapabilitySupported {
			t.Fatalf("print %s=%+v", capability, got)
		}
		for _, invalid := range [][]string{stream, {bin, "-p", "--output-format", "stream-json"}, {bin, "-p", "task", "--output-format", "stream-json", "--output-format=json"}} {
			if got := NegotiateInvocation(m, invalid, capability); got.Status != CapabilityUnavailable {
				t.Fatalf("invalid %s=%+v", capability, got)
			}
		}
	}
	if got := NegotiateSteer(m, stream, PromptDeliveryStream, 0); got.Status != CapabilitySupported {
		t.Fatalf("steer=%+v", got)
	}
	if got := NegotiateResume(m, stream, PromptDeliveryStream, 0); got.Status != CapabilitySupported {
		t.Fatalf("resume=%+v", got)
	}
	if got := NegotiateSteer(m, oneShot, PromptDeliveryArgv, 0); got.Status != CapabilityUnavailable {
		t.Fatalf("one-shot steer=%+v", got)
	}
	alias := append(slices.Clone(stream), "-r="+antigravitySessionFixture)
	next, err := ContinuationArgv(m.Adapter, alias, PromptDeliveryStream, antigravitySessionFixture)
	if err != nil || !slices.Equal(next, append(slices.Clone(stream), "--conversation", antigravitySessionFixture)) {
		t.Fatalf("resume argv=%v err=%v", next, err)
	}
	if _, err := FailedContinuationArgv(m.Adapter, stream, PromptDeliveryStream, antigravitySessionFixture); err == nil {
		t.Fatal("failed-turn continuation must remain unavailable")
	}
}

func TestAntigravityProbeFindsHomeLauncher(t *testing.T) {
	source := fixtureExecutable(t, `printf '1.5.25\n'`)
	home := t.TempDir()
	bin := AntigravityHomeLauncher(home)
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(source, bin); err != nil {
		t.Fatal(err)
	}
	probe, err := NewAntigravity().Probe(boundedContext(t), ProbeRequest{Executable: "agy"})
	if err != nil || probe.Executable != bin {
		t.Fatalf("probe=%+v err=%v", probe, err)
	}
}

func TestAntigravityLaunchRequiresTerminalAndCleanExit(t *testing.T) {
	frames := agyFrames(t)
	for _, tc := range []struct {
		name   string
		frames []string
		exit   string
		ok     bool
	}{
		{"success", frames, "0", true},
		{"truncated", append(slices.Clone(frames[:6]), frames[6][:60]), "0", false},
		{"exit after result", frames, "7", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := fixtureExecutable(t, "cat <<'STREAM'\n"+strings.Join(tc.frames, "\n")+"\nSTREAM\nexit "+tc.exit)
			a := NewAntigravity()
			launch, err := a.Launch(boundedContext(t), LaunchRequest{Argv: []string{bin, "--output-format", "stream-json", "-p", "task"}})
			if err != nil || launch.Result == nil || launch.Result.Success != tc.ok {
				t.Fatalf("launch=%+v result=%+v err=%v", launch, launch.Result, err)
			}
			if tc.ok {
				if launch.Result.TokenUsage == nil || launch.Result.Content != "terminal answer\n" || launch.Session.Ref.OpaqueID != antigravitySessionFixture {
					t.Fatalf("result=%+v session=%+v", launch.Result, launch.Session)
				}
			} else if launch.Result.Content != "" {
				t.Fatalf("failure retained content: %+v", launch.Result)
			}
			events, err := a.Events(context.Background(), EventsRequest{Ref: launch.Session.Ref})
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(events)
			for _, secret := range []string{"private", "fallback answer", "terminal answer", "gemini-4-neon"} {
				if bytes.Contains(data, []byte(secret)) {
					t.Fatalf("events contain %q: %s", secret, data)
				}
			}
		})
	}
}

func TestAntigravitySteerQueuesAnotherTurn(t *testing.T) {
	frames := agyFrames(t)
	script := `
IFS= read -r first
[ "$first" = '{"event":"user","message":{"content":"first prompt"}}' ] || exit 10
printf '%s\n' '` + frames[0] + `' '` + frames[1] + `'
IFS= read -r second
[ "$second" = '{"event":"user","message":{"content":"second prompt"}}' ] || exit 11
printf '%s\n' '` + frames[1] + `' '` + frames[6] + `'
printf '%s\n' '` + strings.Replace(frames[1], `"step_index":0`, `"step_index":5`, 1) + `'
printf '%s\n' '` + strings.Replace(frames[6], "terminal answer", "second answer", 1) + `'
while IFS= read -r extra; do :; done
`
	a := NewAntigravity()
	bin := fixtureExecutable(t, script)
	ctx := boundedContext(t)
	launch, err := a.Launch(ctx, LaunchRequest{
		Argv:  []string{bin, "--input-format", "stream-json", "--output-format", "stream-json"},
		Stdin: []byte("first prompt"), PromptDelivery: PromptDeliveryStream, StartOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := launch.Session.Ref
	waitForEvent(t, a, ref, "input_acknowledged")
	steered, err := a.Steer(ctx, SteerRequest{Ref: ref, Message: []byte("second prompt")})
	if err != nil || steered.Delivery != SteerLiveInput {
		t.Fatalf("steered=%+v err=%v", steered, err)
	}
	result, err := a.Wait(ctx, ref)
	if err != nil || !result.Success || result.Content != "second answer\n" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestAntigravityRejectsNonUTF8StreamPromptBeforeLaunch(t *testing.T) {
	argv := []string{"agy", "--input-format", "stream-json", "--output-format", "stream-json"}
	if err := ValidateInvocationPrompt("antigravity", argv, PromptDeliveryStream, []byte{0xff, 0xfe}); err == nil {
		t.Fatal("expected non-UTF-8 stream prompt to fail preflight validation")
	}
}
