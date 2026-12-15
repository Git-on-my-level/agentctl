package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrokDoctorDelegateAndContinue(t *testing.T) {
	f := newDelegateFixture(t, `case " $* " in
*" bypassPermissions "*|*" --always-approve "*) exit 2;;
*" --permission-mode plan "*) ;;
*) exit 3;;
esac
case " $* " in
*" -r fixture-grok -p next "*) answer=resumed;;
*" -p=--always-approve "*) answer=first;;
*) exit 4;;
esac
echo 'Hooks loaded with 2 errors. See /hooks or grok inspect.'
printf '{"type":"result","session_id":"fixture-grok","subtype":"success","is_error":false,"result":"%s answer"}\n' "$answer"`)
	cfg := fmt.Sprintf(`{"schema_version":1,"default_profile":"test","profiles":{"test":{"adapters":{"grok":{"executable":%q}},"delegation":{"unattended_coding_permissions":true},"agent_preferences":{"mode":"advisory","preferred":[{"agent":"grok","model":"grok-4.7","use_for":"alias:grok-xai"}]}}}}`, filepath.Join(f.root, "cursor-agent"))
	if err := os.WriteFile(f.config, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if code, out := f.command(t, "", "config", "doctor"); code != 0 || !strings.Contains(out, `"harness":"grok"`) || !strings.Contains(out, `"compatible":true`) {
		t.Fatalf("doctor %d %s", code, out)
	}
	f.selectRequest(t, `{"family":"grok-xai","settings":{"access":"read_only"}}`)
	code, out := f.invoke("--always-approve", "--wait")
	if code != 0 || !strings.Contains(out, "first answer") || strings.Contains(out, "--always-approve") {
		t.Fatalf("delegate %d %s", code, out)
	}
	if !strings.Contains(out, "Send a follow-up turn to the same native session") {
		t.Fatalf("dash-leading prompt hid the same-session follow-up action: %s", out)
	}
	if err := os.WriteFile(f.request, []byte(`{"schema_version":1,"request_key":"test-work-big","selector":{"family":"grok-xai","settings":{"access":"read_only"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if code, out := f.invoke(strings.Repeat("x", 101<<10), "--plan"); code == 0 || !strings.Contains(out, "grok_prompt_too_large") {
		t.Fatalf("oversized argv prompt was admitted %d %s", code, out)
	}
	first := resultID(t, out)
	code, plan := f.command(t, "next", "continue", first, "--request-key", "grok-2", "--prompt-stdin", "--plan")
	if code != 0 || !strings.Contains(plan, `"-r","<native-session>","-p"`) || strings.Contains(plan, "fixture-grok") {
		t.Fatalf("plan %d %s", code, plan)
	}
	code, out = f.command(t, "next", "continue", first, "--request-key", "grok-2", "--prompt-stdin", "--wait", "--content")
	if code != 0 || !strings.Contains(out, "resumed answer") || f.launches(t) != 2 {
		t.Fatalf("continue %d %s", code, out)
	}
}
