//go:build darwin || linux

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

// antigravityCloudFixture reuses the claude-cloud checkout and origin with a
// fake agy as the antigravity-cloud launcher.
func antigravityCloudFixture(t *testing.T) claudeCloudFixture {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	f := newClaudeCloudFixture(t, false)
	agy := filepath.Join(f.root, "agy")
	script := `#!/bin/sh
if [ "$1" = '--version' ]; then echo 1.6.4; exit 0; fi
log=; prev=
for a; do [ "$prev" = --log-file ] && log=$a; prev=$a; done
echo "$1 $2 $3 $4 $5" >> '` + f.ran + `'
printf 'Using cloud project "widgets" (id=7d1e2f30-aaaa-4bbb-8ccc-1234567890ab)\n' >> "$log"
printf 'Created conversation 0b6c1f9e-4a1d-4c57-9a2e-1f3b5c7d9e0a (backend=BACKEND_TYPE_REMOTE_AICODE)\n' >> "$log"
printf 'cloudproxy: starting on ACE uVM uvm-1\n' >> "$log"
sleep 30
`
	if err := os.WriteFile(agy, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"schema_version": 1, "default_profile": "test", "profiles": map[string]any{"test": map[string]any{
		"adapters":          map[string]any{"antigravity-cloud": map[string]any{"executable": agy, "environments": map[string]string{"acme/widgets": "widgets-project"}}},
		"agent_preferences": map[string]any{"mode": "advisory", "preferred": []any{map[string]any{"agent": "antigravity-cloud", "model": "gemini-4-neon-high", "family": "cloud-gemini-family"}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"harness":"antigravity-cloud","model":"gemini-4-neon-high"}`)
	return f
}

func TestAntigravityCloudDelegateAndWatch(t *testing.T) {
	f := antigravityCloudFixture(t)
	tag := cloudRunTag("antigravity-cloud", "test", "test-work-1")
	plan := f.plan(t)
	if strings.Join(plan.Result.Native.Argv, " ") != filepath.Join(f.root, "agy")+" --remote-agent --model gemini-4-neon-high --project widgets-project -i" {
		t.Fatalf("argv = %q", plan.Result.Native.Argv)
	}
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code != 0 {
		t.Fatalf("delegate: %d %s", code, out)
	}
	execution := f.execution(t, out)
	receipt := execution.CloudReceipt
	if receipt == nil || receipt.SessionID != "0b6c1f9e-4a1d-4c57-9a2e-1f3b5c7d9e0a" || receipt.ClientConversationID != receipt.SessionID ||
		receipt.UVMID != "uvm-1" || receipt.CloudProjectName != "widgets" || receipt.CloudProjectID == "" || receipt.EnvironmentID != "widgets-project" ||
		receipt.Collection != model.CloudCollectionAsyncSession || receipt.RunTag != tag || receipt.Watch == nil {
		t.Fatalf("receipt = %+v", receipt)
	}
	if !strings.Contains(out, "antigravity_cloud_async_submission") {
		t.Fatalf("no submission warning: %s", out)
	}
	if !strings.Contains(out, `"--watch-remote"`) || strings.Contains(out, `"--content"`) {
		t.Fatalf("next actions must watch, not read an answer: %s", out)
	}
	f.push(t, "antigravity/agentctl-"+tag, "done: work", "Agentctl-Run: "+tag+"\nAgentctl-Status: done")
	code, watch := f.watch(t, execution.ID.String())
	if len(watch.NextActions) != 1 || !strings.HasSuffix(strings.Join(watch.NextActions[0].Argv, " "), "--journal "+f.journal) {
		t.Fatalf("watch actions lost the journal: %+v", watch.NextActions)
	}
	if code != 0 || watch.Result.WatchState != watchDone || watch.Result.Branch != "antigravity/agentctl-"+tag {
		t.Fatalf("watch: %d %+v", code, watch)
	}
}

func TestAntigravityCloudDelegateRefusesContent(t *testing.T) {
	f := antigravityCloudFixture(t)
	code, out := f.invoke("task", "--wait", "--content")
	if code == 0 {
		t.Fatalf("content accepted: %s", out)
	}
	if _, err := os.Stat(f.ran); err == nil {
		t.Fatal("launched despite refusal")
	}
}

func TestAntigravityCloudDelegateNotSignedIn(t *testing.T) {
	f := antigravityCloudFixture(t)
	if err := os.WriteFile(filepath.Join(f.root, "agy"), []byte("#!/bin/sh\nprintf 'Select login method:\\r\\n'\nsleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code == 0 || !strings.Contains(out, "antigravity_cloud_auth_required") || !strings.Contains(out, "agy login") {
		t.Fatalf("delegate: %d %s", code, out)
	}
}

func TestAntigravityCloudDelegateQuotaExhaustedFailsFast(t *testing.T) {
	f := antigravityCloudFixture(t)
	script := `#!/bin/sh
log=; prev=
for a; do [ "$prev" = --log-file ] && log=$a; prev=$a; done
printf 'Using cloud project "widgets" (id=7d1e2f30-aaaa-4bbb-8ccc-1234567890ab)\n' >> "$log"
printf 'Created conversation 0b6c1f9e-4a1d-4c57-9a2e-1f3b5c7d9e0a (backend=BACKEND_TYPE_REMOTE_AICODE)\n' >> "$log"
printf "SendUserMessage failed: resource_exhausted: You've used today's allowance of remote agent environment time, so a new environment can't start right now.\r\n"
sleep 30
`
	if err := os.WriteFile(filepath.Join(f.root, "agy"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	if code == 0 || !strings.Contains(out, `"code":"antigravity_cloud_quota_exhausted"`) || !strings.Contains(out, `"kind":"quota"`) || !strings.Contains(out, "resource_exhausted") {
		t.Fatalf("delegate: %d %s", code, out)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatalf("did not fail fast: %s", time.Since(started))
	}
}

func TestAntigravityCloudDelegateKeepsRecoveryCodes(t *testing.T) {
	for _, tc := range []struct{ name, script, code string }{
		{"exit", "exit 1", "cloud_receipt_missing"},
		// The launch bound ends this one before a microVM is reported.
		{"timeout", "sleep 30", "antigravity_cloud_pty_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := antigravityCloudFixture(t)
			if err := os.WriteFile(filepath.Join(f.root, "agy"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.name == "timeout" {
				previous := adapter.AntigravityCloudStartupTimeout
				adapter.AntigravityCloudStartupTimeout = time.Second
				t.Cleanup(func() { adapter.AntigravityCloudStartupTimeout = previous })
			}
			code, out := f.invoke("PRIVATE PROMPT", "--wait")
			if code == 0 || !strings.Contains(out, `"code":"`+tc.code+`"`) || !strings.Contains(out, "check for a running remote agent before retrying") {
				t.Fatalf("delegate: %d %s", code, out)
			}
		})
	}
}

func TestAntigravityCloudDelegateBoundsComposedPrompt(t *testing.T) {
	f := antigravityCloudFixture(t)
	// Fits alone, but not once the handoff footer is appended.
	code, out := f.invoke(strings.Repeat("a", 100<<10-10), "--plan")
	if code != 2 || !strings.Contains(out, "delegate_cloud_prompt_too_large") {
		t.Fatalf("plan: %d %.400s", code, out)
	}
	if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
		t.Fatalf("admitted an oversized prompt: %v", err)
	}
}
