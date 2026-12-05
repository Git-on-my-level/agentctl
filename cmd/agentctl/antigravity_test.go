package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/config"
)

func TestAntigravityDelegateContinueAndProbe(t *testing.T) {
	const session = "12345678-1234-1234-1234-123456789abc"
	const agent = `
IFS= read -r message || exit 2
case " $* " in
*" --conversation ` + session + ` "*) answer="resumed answer";;
*" --conversation "*) exit 3;;
*) answer="first answer";;
esac
printf '%s\n' '{"event":"init","conversation_id":"` + session + `"}'
printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"` + session + `","step_index":0,"state":"DONE","step_type":"user_input"}}'
printf '{"event":"result","result":{"conversation_id":"` + session + `","status":"SUCCESS","response":"%s","usage":{"input_tokens":42,"output_tokens":2}}}\n' "$answer"
while IFS= read -r extra; do :; done
`
	f := newDelegateFixture(t, agent)
	binary := filepath.Join(f.root, "agy")
	if err := os.Rename(filepath.Join(f.root, "cursor-agent"), binary); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{SchemaVersion: 1, DefaultProfile: "test", Profiles: map[string]config.Profile{"test": {
		Adapters:         map[string]config.Adapter{"antigravity": {Executable: binary}},
		AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "antigravity", Model: "gemini-4-neon", Effort: "low"}}},
	}}}
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"agy","model":"gemini-4-neon"}`)
	code, out := f.invoke("private first prompt", "--wait")
	if code != 0 || !strings.Contains(out, "first answer") || strings.Contains(out, "private first prompt") {
		t.Fatalf("delegate exit=%d output=%s", code, out)
	}
	first := resultID(t, out)
	if code, status := f.command(t, "", "status", first); code != 0 || !strings.Contains(status, `"token_usage":{"input":42,"output":2}`) {
		t.Fatalf("status exit=%d output=%s", code, status)
	}
	code, plan := f.command(t, "private follow-up", "continue", first, "--request-key", "follow-up", "--prompt-stdin", "--plan")
	if code != 0 || !strings.Contains(plan, `"--conversation","<native-session>"`) || strings.Contains(plan, session) || strings.Contains(plan, "private follow-up") {
		t.Fatalf("continue plan exit=%d output=%s", code, plan)
	}
	code, out = f.command(t, "private follow-up", "continue", first, "--request-key", "follow-up", "--prompt-stdin", "--wait")
	if code != 0 || !strings.Contains(out, "resumed answer") || !strings.Contains(out, `"continues":"`+first+`"`) || f.launches(t) != 2 {
		t.Fatalf("continue exit=%d output=%s", code, out)
	}
	code, out = f.command(t, "", "doctor", "--adapter", "antigravity", "--full")
	if code != 0 || !strings.Contains(out, `"name":"antigravity"`) || !strings.Contains(out, `"status":"ready"`) {
		t.Fatalf("doctor exit=%d output=%s", code, out)
	}
	code, out = f.command(t, "", "capabilities", "agy", "--full", "--executable", binary)
	if code != 0 || !strings.Contains(out, `"adapter":"antigravity"`) || !strings.Contains(out, `"conversation_id"`) {
		t.Fatalf("capabilities exit=%d output=%s", code, out)
	}
}

func TestConfigBundleAcceptsAntigravity(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "bundle.json")
	body := `{
  "schema_version": 1,
  "default_profile": "local",
  "profiles": {"local": {
    "adapters": {"antigravity": {"executable":"agy"}},
    "agent_preferences": {"mode":"advisory","preferred":[{"agent":"antigravity","model":"gemini-4-neon","effort":"low"}]}
  }}
}`
	if err := os.WriteFile(bundle, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	code := a.run(context.Background(), []string{"--config", filepath.Join(root, "absent.json"), "--config-bundle", bundle, "config", "bundle", "validate"})
	if code != 0 || !strings.Contains(stdout.String(), `"compatible":true`) {
		t.Fatalf("validate exit=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
}

func TestAntigravityDashLeadingPrintPrompt(t *testing.T) {
	if !trailingAntigravityPrintFlag("antigravity", []string{"agy", "--output-format", "stream-json", "-p"}) {
		t.Fatal("expected trailing -p to match antigravity")
	}
	if !trailingAntigravityPrintFlag("", []string{"/usr/local/bin/agy", "--output-format", "stream-json", "--print"}) {
		t.Fatal("expected inferred agy trailing --print to match")
	}
	if trailingAntigravityPrintFlag("claude-code", []string{"claude", "-p"}) {
		t.Fatal("unexpected match for non-antigravity adapter")
	}
}
