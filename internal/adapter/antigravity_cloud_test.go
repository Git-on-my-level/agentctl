//go:build darwin || linux

package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	agyConversationFixture = "0b6c1f9e-4a1d-4c57-9a2e-1f3b5c7d9e0a"
	agyProjectFixture      = "7d1e2f30-aaaa-4bbb-8ccc-1234567890ab"
	agyVMFixture           = "ace-uvm_Fixture01"
)

// agyLaunchLines writes the three verified submission lines to $log.
const agyLaunchLines = `printf 'I0101 10:00:00.000 1 x.go:1] Using cloud project "My Project" (id=` + agyProjectFixture + `)\n' >> "$log"
printf 'I0101 10:00:00.100 1 x.go:2] Created conversation ` + agyConversationFixture + ` (backend=BACKEND_TYPE_REMOTE_AICODE)\n' >> "$log"
printf 'I0101 10:00:00.200 1 x.go:3] cloudproxy: starting on ACE uVM ` + agyVMFixture + `\n' >> "$log"`

// writeFakeAgy writes a fake `agy --remote-agent` that runs body on a PTY with
// $log set to the --log-file path.
func writeFakeAgy(t *testing.T, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\nlog=\nprev=\nfor a; do [ \"$prev\" = --log-file ] && log=$a; prev=$a; done\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func shortenAgyTimers(t *testing.T) {
	t.Helper()
	settle, grace, startup := antigravityCloudTrustSettleDelay, antigravityCloudLaunchGrace, AntigravityCloudStartupTimeout
	antigravityCloudTrustSettleDelay, antigravityCloudLaunchGrace, AntigravityCloudStartupTimeout = 20*time.Millisecond, 50*time.Millisecond, 10*time.Second
	t.Cleanup(func() {
		antigravityCloudTrustSettleDelay, antigravityCloudLaunchGrace, AntigravityCloudStartupTimeout = settle, grace, startup
	})
}

func launchAgy(t *testing.T, bin, prompt string) Result {
	t.Helper()
	// The log must never land in the shared temporary directory.
	t.Setenv("TMPDIR", t.TempDir())
	argv := []string{bin, "--remote-agent", "--model", "gemini-4-neon-high", "--project", "proj", "-i", prompt}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := NewAntigravityCloud().Launch(ctx, LaunchRequest{Argv: argv, PromptDelivery: PromptDeliveryArgv, PromptArgs: 1, Env: []string{"TERM=dumb"}})
	if err != nil || got.Result == nil {
		t.Fatalf("launch: %+v %v", got, err)
	}
	return *got.Result
}

func agyLogs(t *testing.T) []string {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(os.TempDir(), antigravityCloudLogPattern))
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

func TestAntigravityCloudTerminalReceipt(t *testing.T) {
	shortenAgyTimers(t)
	seen := filepath.Join(t.TempDir(), "seen")
	bin := writeFakeAgy(t, `printf '%s|%s\n' "$TERM" "$(stty size)" > '`+seen+`'
printf '%s\n' "$@" >> '`+seen+`'
printf '\033[2J\033[1mAntigravity\033[0m\r\n'
`+agyLaunchLines+`
sleep 30`)
	started := time.Now()
	result := launchAgy(t, bin, "PRIVATE PROMPT")
	if !result.Success || result.State != StateCompleted {
		t.Fatalf("result = %+v", result)
	}
	for key, want := range map[string]string{"session_id": agyConversationFixture, "client_conversation_id": agyConversationFixture, "uvm_id": agyVMFixture,
		"cloud_project_id": agyProjectFixture, "cloud_project_name": "My Project", "collection": ClaudeCloudCollection} {
		if result.Data[key] != want {
			t.Errorf("%s = %v, want %s", key, result.Data[key], want)
		}
	}
	if result.SessionRef.OpaqueID != agyConversationFixture || result.Content != "" || strings.Contains(result.Error, "PRIVATE") {
		t.Fatalf("result = %+v", result)
	}
	body, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if lines[0] != "xterm-256color|30 120" {
		t.Errorf("terminal = %q", lines[0])
	}
	args := lines[1:]
	n := len(args)
	if n != 9 || args[n-4] != "--log-file" || args[n-2] != "-i" || args[n-1] != "PRIVATE PROMPT" || strings.Contains(string(body), "--print") {
		t.Errorf("argv = %q", args)
	}
	if logs := agyLogs(t); len(logs) != 0 {
		t.Errorf("log kept after a parsed launch: %v", logs)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("client kept running after hang-up: %s", elapsed)
	}
}

func TestAntigravityCloudFolderTrustSendsEnterOnce(t *testing.T) {
	shortenAgyTimers(t)
	answers := filepath.Join(t.TempDir(), "answers")
	bin := writeFakeAgy(t, `stty raw -echo
printf 'Do you trust the contents of this project?\r\n\033[2GYes,\033[7GI\033[9Gtrust\033[15Gthis\033[20Gfolder\r\n'
dd bs=1 count=1 2>/dev/null | od -An -c > '`+answers+`'
printf 'Do you trust the contents of this project?\r\n'
`+agyLaunchLines+`
dd bs=1 count=1 2>/dev/null | od -An -c >> '`+answers+`'
sleep 30`)
	result := launchAgy(t, bin, "task")
	if !result.Success || result.Data["folder_trust"] != "accepted" {
		t.Fatalf("result = %+v", result)
	}
	body, err := os.ReadFile(answers)
	if err != nil || strings.TrimSpace(string(body)) != `\r` {
		t.Fatalf("answers = %q %v", body, err)
	}
}

func TestAntigravityCloudBlockingScreensFailFast(t *testing.T) {
	for _, tc := range []struct{ name, screen, code, hint string }{
		{"login", `Select login method:`, AntigravityCloudAuthRequired, "agy login"},
		{"color scheme", `Choose your color scheme`, AntigravityCloudOnboardingRequired, "onboarding"},
		{"terms", `Terms of Service & Data Use\r\n  Yes, I trust this folder`, AntigravityCloudOnboardingRequired, "onboarding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenAgyTimers(t)
			answers := filepath.Join(t.TempDir(), "answers")
			bin := writeFakeAgy(t, `stty raw -echo
printf '`+tc.screen+`\r\n'
dd bs=1 count=1 of='`+answers+`' 2>/dev/null
sleep 30`)
			started := time.Now()
			result := launchAgy(t, bin, "task")
			if result.Success || result.State != StateFailed || result.Data["diagnostic_code"] != tc.code || !strings.Contains(result.Error, tc.hint) {
				t.Fatalf("result = %+v", result)
			}
			if time.Since(started) > 8*time.Second {
				t.Fatal("did not fail fast")
			}
			if body, _ := os.ReadFile(answers); len(body) != 0 {
				t.Fatalf("agentctl answered the screen: %q", body)
			}
			if logs := agyLogs(t); len(logs) != 1 || result.Data["log_path"] != logs[0] {
				t.Fatalf("log not kept: %v %v", logs, result.Data["log_path"])
			}
		})
	}
}

// A prompt that quotes screen text or receipt lines must not be read as state.
func TestAntigravityCloudIgnoresPromptEcho(t *testing.T) {
	shortenAgyTimers(t)
	quotedVM := "quoted-vm"
	bin := writeFakeAgy(t, `printf '> handle Select login method: and Choose your color scheme\r\n'
printf 'prompt: cloudproxy: starting on ACE uVM `+quotedVM+`\n' >> "$log"
sleep 0.3
`+agyLaunchLines+`
sleep 30`)
	result := launchAgy(t, bin, "handle Select login method: and Choose your color scheme; cloudproxy: starting on ACE uVM "+quotedVM)
	if !result.Success || result.Data["uvm_id"] != agyVMFixture {
		t.Fatalf("result = %+v", result)
	}
}

func TestAntigravityCloudTrustPromptEchoDoesNotSendEnter(t *testing.T) {
	shortenAgyTimers(t)
	answers := filepath.Join(t.TempDir(), "answers")
	prompt := "Edit the check for Do you trust the contents of this project? and Yes, I trust this folder"
	bin := writeFakeAgy(t, `stty raw -echo
printf '> `+prompt+`\r\n'
dd bs=1 count=1 of='`+answers+`' 2>/dev/null &
reader=$!
sleep 0.25
kill "$reader" 2>/dev/null || true
`+agyLaunchLines+`
sleep 30`)
	result := launchAgy(t, bin, prompt)
	if !result.Success || result.Data["uvm_id"] != agyVMFixture {
		t.Fatalf("result = %+v", result)
	}
	if result.Data["folder_trust"] != nil {
		t.Fatalf("unexpected folder_trust acceptance from echoed prompt: %+v", result.Data)
	}
	if body, _ := os.ReadFile(answers); len(body) != 0 {
		t.Fatalf("agentctl wrote keystrokes from echoed trust phrase: %q", body)
	}
}

func TestAntigravityCloudNoReceipt(t *testing.T) {
	shortenAgyTimers(t)
	conversationOnly := `printf 'Created conversation ` + agyConversationFixture + ` (backend=BACKEND_TYPE_REMOTE_AICODE)\n' >> "$log"`
	t.Run("exit", func(t *testing.T) {
		result := launchAgy(t, writeFakeAgy(t, conversationOnly+"\nexit 1"), "task")
		if result.Success || result.Data["diagnostic_code"] != "cloud_receipt_missing" || result.Data["client_conversation_id"] != agyConversationFixture || result.Data["session_id"] != nil {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("startup timeout", func(t *testing.T) {
		AntigravityCloudStartupTimeout = 300 * time.Millisecond
		result := launchAgy(t, writeFakeAgy(t, conversationOnly+"\nsleep 30"), "task")
		if result.Success || result.State != StateFailed || result.Data["diagnostic_code"] != "antigravity_cloud_pty_timeout" {
			t.Fatalf("result = %+v", result)
		}
	})
}

func TestAntigravityCloudArgv(t *testing.T) {
	for _, argv := range [][]string{
		{"agy", "--remote-agent", "--model", "m", "-i", "p"},
		{"agy", "--remote-agent", "--model", "m", "--project", "x", "-i=-p"},
	} {
		if !antigravityCloudArgv(argv) {
			t.Errorf("rejected %q", argv)
		}
	}
	for _, argv := range [][]string{
		{"agy", "--model", "m", "-i", "p"},
		{"agy", "--remote-agent", "--model", "m", "--print", "-i", "p"},
		{"agy", "--remote-agent", "--model", "m", "-p", "p"},
		{"agy", "--remote-agent", "--remote-agent", "--model", "m", "-i", "p"},
		{"agy", "--remote-agent", "--model", "m1", "--model", "m2", "-i", "p"},
		{"agy", "--remote-agent", "--model", "m", "-i", "p1", "-i", "p2"},
	} {
		if antigravityCloudArgv(argv) {
			t.Errorf("accepted %q", argv)
		}
	}
	manifest := NewAntigravityCloud().Manifest()
	if manifest.Placement != PlacementCloud {
		t.Fatalf("placement = %v", manifest.Placement)
	}
}

// A signed-in agy 1.6.4 prints "not signed in" while it restores OAuth.
func TestAntigravityCloudToleratesSigningInBanner(t *testing.T) {
	shortenAgyTimers(t)
	bin := writeFakeAgy(t, `printf 'Welcome to the Antigravity CLI. You are currently not signed in.\r\n\342\243\267 Signing in...\r\n'
sleep 0.4
`+agyLaunchLines+`
sleep 30`)
	result := launchAgy(t, bin, "task")
	if !result.Success || result.Data["uvm_id"] != agyVMFixture {
		t.Fatalf("result = %+v", result)
	}
}

func TestAntigravityCloudDirectPromptBound(t *testing.T) {
	argv := func(n int) []string {
		return []string{"agy", "--remote-agent", "--model", "m", "-i", strings.Repeat("a", n)}
	}
	if err := ValidateInvocationPrompt("antigravity-cloud", argv(100<<10), PromptDeliveryArgv, nil); err != nil {
		t.Fatal(err)
	}
	if err := ValidateInvocationPrompt("antigravity-cloud", argv(100<<10+1), PromptDeliveryArgv, nil); err == nil {
		t.Fatal("accepted an oversized argument")
	}
}

func TestAntigravityCloudLogPollSplitLineWithTrailingPartial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agy.log")
	line := "Created conversation " + agyConversationFixture + " (backend=BACKEND_TYPE_REMOTE_AICODE)\n"
	split := len("Created conversation ")
	// Seed a partial line with generous spare capacity so the next poll's
	// append reuses the backing array while carrying a non-empty tail.
	if err := os.WriteFile(path, []byte(line[:split]), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &antigravityCloudLog{
		path:    path,
		partial: make([]byte, 0, 512),
	}
	l.poll()
	if l.conversationID != "" {
		t.Fatalf("matched incomplete line: %q", l.conversationID)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line[split:] + "trailing-partial-that-must-not-clobber-line-0"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	l.poll()
	if l.conversationID != agyConversationFixture {
		t.Fatalf("conversationID = %q, want %q", l.conversationID, agyConversationFixture)
	}
	if string(l.partial) != "trailing-partial-that-must-not-clobber-line-0" {
		t.Fatalf("partial = %q", string(l.partial))
	}
}

func TestAntigravityCloudQuotaExhaustedFailsFastAndTerminatesChild(t *testing.T) {
	const quotaLine = "SendUserMessage failed: resource_exhausted: You've used today's allowance of remote agent environment time, so a new environment can't start right now. Your conversations are saved, and the allowance resets at midnight Pacific Time."
	preStartLines := `printf 'I0101 10:00:00.000 1 x.go:1] Using cloud project "My Project" (id=` + agyProjectFixture + `)\n' >> "$log"
printf 'I0101 10:00:00.100 1 x.go:2] Created conversation ` + agyConversationFixture + ` (backend=BACKEND_TYPE_REMOTE_AICODE)\n' >> "$log"`

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "terminal after conversation created",
			body: "trap '' HUP\n" + preStartLines + "\nprintf '%s\\r\\n' \"" + quotaLine + "\"\nsleep 30",
		},
		{
			name: "log file after conversation created",
			body: "trap '' HUP\n" + preStartLines + "\nprintf 'E0101 10:00:00.200 1 x.go:3] %s\\n' \"" + quotaLine + "\" >> \"$log\"\nsleep 30",
		},
		{
			name: "wrapped TUI allowance message",
			body: preStartLines + "\nprintf 'You'\\''ve used today'\\''s allowance of remote\\r\\nagent environment time, so a new environment can'\\''t start right now.\\r\\n'\nsleep 30",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenAgyTimers(t)
			// Keep startup timeout well above our fast-fail assertion.
			AntigravityCloudStartupTimeout = 30 * time.Second
			bin := writeFakeAgy(t, tc.body)
			started := time.Now()
			result := launchAgy(t, bin, "task")
			elapsed := time.Since(started)
			if result.Success || result.State != StateFailed {
				t.Fatalf("result = %+v", result)
			}
			if result.Data["diagnostic_code"] != AntigravityCloudQuotaExhausted {
				t.Fatalf("diagnostic_code = %v, want %s (result=%+v)", result.Data["diagnostic_code"], AntigravityCloudQuotaExhausted, result)
			}
			if result.Error != AntigravityCloudQuotaMessage {
				t.Fatalf("error = %q, want %q", result.Error, AntigravityCloudQuotaMessage)
			}
			if result.Data["client_conversation_id"] != agyConversationFixture || result.Data["session_id"] != nil {
				t.Fatalf("conversation/session metadata = %+v", result.Data)
			}
			if logs := agyLogs(t); len(logs) != 1 || result.Data["log_path"] != logs[0] {
				t.Fatalf("log not kept: %v %v", logs, result.Data["log_path"])
			}
			if elapsed > 8*time.Second {
				t.Fatalf("did not fast-fail and terminate stuck agy: %s", elapsed)
			}
		})
	}

	t.Run("ignores prompt echo", func(t *testing.T) {
		shortenAgyTimers(t)
		bin := writeFakeAgy(t, `printf '> Fix `+quotaLine+`\r\n'
printf 'prompt: `+quotaLine+`\n' >> "$log"
sleep 0.2
`+agyLaunchLines+`
sleep 30`)
		result := launchAgy(t, bin, "Fix "+quotaLine)
		if !result.Success || result.Data["uvm_id"] != agyVMFixture {
			t.Fatalf("prompt echo false-triggered quota exhaustion: %+v", result)
		}
	})
}

func TestAntigravityCloudQuotaInPartialLogLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agy.log")
	const partialQuota = "E0101 10:00:00.200 1 x.go:3] SendUserMessage failed: resource_exhausted: daily limit"
	if err := os.WriteFile(path, []byte(partialQuota), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &antigravityCloudLog{path: path, prompt: "task"}
	l.poll()
	if !l.quotaExhausted {
		t.Fatal("partial log line without trailing newline did not detect quota exhaustion")
	}
}

func TestAntigravityCloudTrustSettleRaceWithQuotaAndLaunch(t *testing.T) {
	t.Run("quota arrives during trust settle delay", func(t *testing.T) {
		shortenAgyTimers(t)
		antigravityCloudTrustSettleDelay = 250 * time.Millisecond
		answers := filepath.Join(t.TempDir(), "answers")
		bin := writeFakeAgy(t, `stty raw -echo
printf 'Do you trust the contents of this project?\r\nYes, I trust this folder\r\n'
dd bs=1 count=1 of='`+answers+`' 2>/dev/null &
reader=$!
sleep 0.05
printf 'E0101 10:00:00.100 1 x.go:1] SendUserMessage failed: resource_exhausted: allowance\n' >> "$log"
sleep 0.35
kill "$reader" 2>/dev/null || true
sleep 30`)
		result := launchAgy(t, bin, "task")
		if result.Success || result.State != StateFailed || result.Data["diagnostic_code"] != AntigravityCloudQuotaExhausted {
			t.Fatalf("result = %+v, want quota exhausted", result)
		}
		if body, _ := os.ReadFile(answers); len(body) != 0 {
			t.Fatalf("sent trust keystroke despite quota failure: %q", body)
		}
	})

	t.Run("launch completes during trust settle delay without stray enter", func(t *testing.T) {
		shortenAgyTimers(t)
		antigravityCloudTrustSettleDelay = 250 * time.Millisecond
		answers := filepath.Join(t.TempDir(), "answers")
		bin := writeFakeAgy(t, `stty raw -echo
printf 'Do you trust the contents of this project?\r\nYes, I trust this folder\r\n'
dd bs=1 count=1 of='`+answers+`' 2>/dev/null &
reader=$!
sleep 0.05
`+agyLaunchLines+`
sleep 0.35
kill "$reader" 2>/dev/null || true
sleep 30`)
		result := launchAgy(t, bin, "task")
		if !result.Success || result.Data["uvm_id"] != agyVMFixture {
			t.Fatalf("result = %+v, want launched receipt", result)
		}
		if result.Data["folder_trust"] != nil {
			t.Fatalf("accepted trust after launch already completed: %+v", result.Data)
		}
		if body, _ := os.ReadFile(answers); len(body) != 0 {
			t.Fatalf("sent stray enter after launch completed: %q", body)
		}
	})
}

func TestAntigravityCloudStartOnlyCancelReapsStuckChild(t *testing.T) {
	shortenAgyTimers(t)
	t.Setenv("TMPDIR", t.TempDir())
	bin := writeFakeAgy(t, "trap '' HUP\nprintf 'starting...\\r\\n'\nsleep 30")
	a := NewAntigravityCloud()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	launched, err := a.Launch(ctx, LaunchRequest{
		Argv:            []string{bin, "--remote-agent", "--model", "gemini-4-neon-high", "-i", "task"},
		PromptDelivery:  PromptDeliveryArgv,
		PromptArgs:      1,
		StartOnly:       true,
		DiscoveryWindow: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartOnly launch: %v", err)
	}
	started := time.Now()
	if err := a.Cancel(ctx, CancelRequest{Ref: launched.Session.Ref, Signal: "term", Grace: 500 * time.Millisecond}); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("Cancel took too long to reap stuck agy: %s", elapsed)
	}
	res, err := a.Result(ctx, ResultRequest{Ref: launched.Session.Ref})
	if err != nil {
		t.Fatalf("Result: %v", err)
	}
	if res.Success || res.State != StateCancelled {
		t.Fatalf("cancelled StartOnly result = %+v, want StateCancelled", res)
	}
}
