//go:build darwin || linux

package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const claudeCloudSessionFixture = "session_01BkbAZnKzKaF9LfbTfkczuJ"

// writeClaudeCloudLauncher writes a fake interactive `claude --cloud` that
// runs body on a PTY. The prompt is its last argument.
func writeClaudeCloudLauncher(t *testing.T, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func launchClaudeCloud(t *testing.T, bin string, env ...string) Result {
	t.Helper()
	if len(env) == 0 {
		// Keep the settings guard off the operator's real profile.
		env = []string{"CLAUDE_CONFIG_DIR=" + t.TempDir()}
	}
	argv := []string{bin, "--settings", `{"remote":{"defaultEnvironmentId":"env_01SWw2cSa9AJwhe7ZWVy5WYF"}}`, "--model", "claude-opus-5-5", "--cloud", "PRIVATE PROMPT"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := NewClaudeCloud().Launch(ctx, LaunchRequest{Argv: argv, PromptDelivery: PromptDeliveryArgv, PromptArgs: 1, Env: env})
	if err != nil || got.Result == nil {
		t.Fatalf("launch: %+v %v", got, err)
	}
	return *got.Result
}

// The created-session banner arrives with styling, cursor motion and a
// carriage return. The launcher would keep its TUI open; closing the PTY ends
// it and the receipt stands.
func TestClaudeCloudTerminalReceipt(t *testing.T) {
	bin := writeClaudeCloudLauncher(t, `printf '\033[?25l\033[2K\033[1G\033[1mCreated cloud session:\033[0m Fix the bug\r\n'
printf '\033]0;title\007  View: \033[4mhttps://claude.ai/code/`+claudeCloudSessionFixture+`\033[0m\033[K\r\n'
sleep 30`)
	started := time.Now()
	result := launchClaudeCloud(t, bin)
	if !result.Success || result.State != StateCompleted || result.Data["session_id"] != claudeCloudSessionFixture || result.Data["session_url"] != "https://claude.ai/code/"+claudeCloudSessionFixture || result.Data["collection"] != ClaudeCloudCollection {
		t.Fatalf("result = %+v", result)
	}
	if result.SessionRef.OpaqueID != claudeCloudSessionFixture {
		t.Fatalf("session ref = %+v", result.SessionRef)
	}
	if result.Content != "" || strings.Contains(result.Error, "PRIVATE") {
		t.Fatalf("receipt carried terminal text: %+v", result)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("launcher kept running after hang-up: %s", elapsed)
	}
}

// The folder-trust prompt is answered with Down then Enter, exactly once.
func TestClaudeCloudTerminalAcceptsFolderTrust(t *testing.T) {
	answers := filepath.Join(t.TempDir(), "answers")
	bin := writeClaudeCloudLauncher(t, `stty -echo
printf 'Do you trust the files in this folder?\r\n 1. No, exit\r\n 2. Yes, I trust this folder\r\n'
IFS= read -r answer
printf '%s\n' "$answer" | od -An -c | tr -s ' ' >> '`+answers+`'
case "$answer" in *'[B'*) ;; *) echo 'refused'; exit 3 ;; esac
printf 'Created cloud session: x\r\nView: https://claude.ai/code/`+claudeCloudSessionFixture+`\r\n'
sleep 30`)
	result := launchClaudeCloud(t, bin)
	if !result.Success || result.Data["session_id"] != claudeCloudSessionFixture || result.Data["folder_trust"] != "accepted" {
		t.Fatalf("result = %+v", result)
	}
	body, err := os.ReadFile(answers)
	if err != nil || strings.Count(string(body), "033") != 1 {
		t.Fatalf("answers = %q %v", body, err)
	}
}

// Claude Code 2.1.345 draws the trust dialog with an absolute column move
// between words, never a space. Bytes captured from its terminal output.
func TestClaudeCloudTerminalAcceptsColumnPositionedFolderTrust(t *testing.T) {
	answers := filepath.Join(t.TempDir(), "answers")
	bin := writeClaudeCloudLauncher(t, `stty -echo
printf '\033[2GQuick\033[8Gsafety\033[15Gcheck:\r\r\n\033[2G\342\235\257\033[4GNo,\033[8Gexit\r\r\n\033[4GYes,\033[9GI\033[11Gtrust\033[17Gthis\033[22Gfolder\r\r\n'
IFS= read -r answer
printf '%s\n' "$answer" > '`+answers+`'
printf '\033[2K\033[1A\033[2K\033[G\r\033[15ACreated cloud session: x\r\nView: https://claude.ai/code/`+claudeCloudSessionFixture+`?from=cli&m=0\r\n'
sleep 30`)
	previous := claudeCloudStartupTimeout
	claudeCloudStartupTimeout = 10 * time.Second
	t.Cleanup(func() { claudeCloudStartupTimeout = previous })
	result := launchClaudeCloud(t, bin)
	if !result.Success || result.Data["session_id"] != claudeCloudSessionFixture || result.Data["folder_trust"] != "accepted" {
		t.Fatalf("result = %+v", result)
	}
	if body, err := os.ReadFile(answers); err != nil || string(body) != "\x1b[B\n" {
		t.Fatalf("answer = %q %v", body, err)
	}
}

// trustDialogTerminal fakes Claude Code's trust dialog: Enter confirms only
// when Down arrived earlier as its own write. A burst leaves it hanging.
type trustDialogTerminal struct {
	*io.PipeReader
	output  *io.PipeWriter
	onWrite func()
	writes  []string
	at      []time.Time
}

func (f *trustDialogTerminal) Write(p []byte) (int, error) {
	f.writes, f.at = append(f.writes, string(p)), append(f.at, time.Now())
	if f.onWrite != nil {
		f.onWrite()
	}
	if len(f.writes) == 2 && f.writes[0] == "\x1b[B" && f.writes[1] == "\r" {
		go io.WriteString(f.output, "Created cloud session: x\r\nView: https://claude.ai/code/"+claudeCloudSessionFixture+"\r\n")
	}
	return len(p), nil
}

func TestClaudeCloudFolderTrustKeysAreSplit(t *testing.T) {
	settle, key := claudeCloudTrustSettleDelay, claudeCloudTrustKeyDelay
	claudeCloudTrustSettleDelay, claudeCloudTrustKeyDelay = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { claudeCloudTrustSettleDelay, claudeCloudTrustKeyDelay = settle, key })
	drive := func(cancelAfterDown bool) (parsedObservation, *trustDialogTerminal, time.Time) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		reader, writer := io.Pipe()
		defer reader.Close()
		terminal := &trustDialogTerminal{PipeReader: reader, output: writer}
		if cancelAfterDown {
			claudeCloudTrustKeyDelay = time.Minute
			terminal.onWrite = cancel
		}
		started := time.Now()
		go io.WriteString(writer, "Yes, I trust this folder\r\n")
		return driveClaudeCloudTerminal(ctx, terminal, []string{"claude", "--cloud", "x"}), terminal, started
	}
	got, terminal, started := drive(false)
	if !got.Success || got.Data["folder_trust"] != "accepted" || !reflect.DeepEqual(terminal.writes, []string{"\x1b[B", "\r"}) {
		t.Fatalf("result = %+v, writes = %q", got, terminal.writes)
	}
	if terminal.at[0].Sub(started) < claudeCloudTrustSettleDelay || terminal.at[1].Sub(terminal.at[0]) < claudeCloudTrustKeyDelay {
		t.Fatalf("keys were not delayed: started %v, writes %v", started, terminal.at)
	}
	// Cancelling between the keys never sends Enter.
	got, terminal, _ = drive(true)
	if got.State != StateCancelled || got.Data["folder_trust"] != nil || len(terminal.writes) != 1 {
		t.Fatalf("cancelled result = %+v, writes = %q", got, terminal.writes)
	}
}

func TestANSIStripperColumnMotion(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"forward gap", "\x1b[4GYes,\x1b[9GI\x1b[11Gtrust", " Yes, I trust"},
		{"after wide-byte rune", "\u276f\x1b[3GNo", "\u276f No"},
		{"same column", "ab\x1b[3Gcd", "abcd"},
		{"backward redraw", "stale\x1b[Gnew", "stale\nnew"},
		{"new line resets the column", "long line\r\n\x1b[2Gx", "long line\n\n x"},
		{"relative motion", "ab\x1b[4C\x1b[7Gc", "ab c"},
	} {
		if got := string(StripANSI([]byte(tc.input))); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestClaudeCloudTerminalFailures(t *testing.T) {
	for _, tc := range []struct{ name, body, code string }{
		{"auth", `printf 'Not logged in \302\267 Please run /login\r\n'; exit 1`, "claude_cloud_auth_required"},
		{"environment", `printf 'Error: environment env_01SWw2cSa9AJwhe7ZWVy5WYF not found\r\n'; exit 1`, "claude_cloud_env_invalid"},
		{"no receipt", `printf 'Something else happened\r\n'; exit 0`, "cloud_receipt_missing"},
		{"url without banner", `printf 'View: https://claude.ai/code/` + claudeCloudSessionFixture + `\r\n'; exit 0`, "cloud_receipt_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := launchClaudeCloud(t, writeClaudeCloudLauncher(t, tc.body))
			if result.Success || result.State != StateFailed || result.Data["diagnostic_code"] != tc.code {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestClaudeCloudTerminalTimeout(t *testing.T) {
	previous := claudeCloudStartupTimeout
	claudeCloudStartupTimeout = 300 * time.Millisecond
	t.Cleanup(func() { claudeCloudStartupTimeout = previous })
	started := time.Now()
	result := launchClaudeCloud(t, writeClaudeCloudLauncher(t, `printf 'Starting\r\n'; sleep 30`))
	if result.Success || result.Data["diagnostic_code"] != "claude_cloud_pty_timeout" {
		t.Fatalf("result = %+v", result)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("timed-out launcher kept running: %s", elapsed)
	}
}

// The interactive launcher may rewrite permissions.defaultMode; the guard
// restores the exact bytes and file mode atomically after it exits.
func TestClaudeCloudSettingsGuardRestores(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	original := []byte("{\n  \"permissions\": {\"defaultMode\": \"bypassPermissions\"}\n}\n")
	if err := os.WriteFile(settings, original, 0640); err != nil {
		t.Fatal(err)
	}
	bin := writeClaudeCloudLauncher(t, `printf '{"permissions":{"defaultMode":"auto"}}' > "$CLAUDE_CONFIG_DIR/settings.json"
printf 'Created cloud session: x\r\nView: https://claude.ai/code/`+claudeCloudSessionFixture+`\r\n'`)
	result := launchClaudeCloud(t, bin, "CLAUDE_CONFIG_DIR="+dir)
	if !result.Success {
		t.Fatalf("result = %+v", result)
	}
	got, err := os.ReadFile(settings)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("settings = %q %v", got, err)
	}
	if info, err := os.Stat(settings); err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("mode = %v %v", info, err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, ".settings.json.agentctl-*"))
	if len(matches) != 0 {
		t.Fatalf("temp files left: %v", matches)
	}
}

func TestClaudeCloudSettingsGuardLeavesUnchangedFile(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settings, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(settings)
	release, _, err := prepareClaudeCloudLaunch(dir, []string{"claude"}, []string{"CLAUDE_CONFIG_DIR=" + dir})
	if err != nil || release == nil {
		t.Fatalf("prepare: %v", err)
	}
	release()
	after, _ := os.Stat(settings)
	if !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("an unchanged settings file was rewritten")
	}
	// No file: nothing to guard, nothing created.
	empty := t.TempDir()
	if release, _, err := prepareClaudeCloudLaunch(empty, []string{"claude"}, []string{"CLAUDE_CONFIG_DIR=" + empty}); err != nil || release != nil {
		t.Fatalf("guarded a missing file: %v", err)
	}
}

func TestClaudeSettingsPath(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		env  []string
		want string
	}{
		{[]string{"/x/claude-2-cloud"}, []string{"HOME=/h", "CLAUDE_CONFIG_DIR=/cfg"}, "/h/.claude-2/settings.json"},
		{[]string{"claude"}, []string{"HOME=/h", "CLAUDE_CONFIG_DIR=/cfg"}, "/cfg/settings.json"},
		{[]string{"/x/claude-2-cloud"}, []string{"HOME=/h"}, "/h/.claude-2/settings.json"},
		{[]string{"/x/claude-1"}, []string{"HOME=/h"}, "/h/.claude-1/settings.json"},
		{[]string{"claude"}, []string{"HOME=/h"}, "/h/.claude/settings.json"},
	} {
		if got := claudeSettingsPath(tc.argv, tc.env); got != tc.want {
			t.Errorf("claudeSettingsPath(%v, %v) = %q, want %q", tc.argv, tc.env, got, tc.want)
		}
	}
}

func TestClaudeSettingsGuardOverlappingAndPreservesUnrelatedEdits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	original := []byte("{\n  \"permissions\": {\n    \"defaultMode\": \"bypassPermissions\"\n  },\n  \"theme\": \"dark\"\n}\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"CLAUDE_CONFIG_DIR=" + dir}
	relA, _, err := prepareClaudeCloudLaunch(dir, []string{"claude"}, env)
	if err != nil || relA == nil {
		t.Fatalf("acquire A: %v", err)
	}
	// Simulate launcher A drifting defaultMode and an operator editing theme.
	drifted := []byte("{\n  \"permissions\": {\n    \"defaultMode\": \"auto\"\n  },\n  \"theme\": \"light\"\n}\n")
	if err := os.WriteFile(path, drifted, 0o600); err != nil {
		t.Fatal(err)
	}
	// Overlapping launch B must share A's pre-launch snapshot, not snapshot drifted.
	relB, _, err := prepareClaudeCloudLaunch(dir, []string{"claude"}, env)
	if err != nil || relB == nil {
		t.Fatalf("acquire B: %v", err)
	}
	relA()
	relB()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("invalid json after restore: %v %s", err, got)
	}
	if perms := doc["permissions"].(map[string]any); perms["defaultMode"] != "bypassPermissions" {
		t.Fatalf("defaultMode = %v, want bypassPermissions", perms["defaultMode"])
	}
	if doc["theme"] != "light" {
		t.Fatalf("unrelated edit lost: theme = %v, want light", doc["theme"])
	}
}

func TestANSIStripperAcrossReads(t *testing.T) {
	var s ansiStripper
	input := "\x1b[1mCreated\x1b[0m\x1b[1Ccloud\x1b]0;t\x07 session:\r\nView: \x1b[4mhttps://claude.ai/code/" + claudeCloudSessionFixture + "\x1b[0m\x1b[K"
	var out []byte
	for i := 0; i < len(input); i += 3 {
		out = append(out, s.feed([]byte(input[i:min(i+3, len(input))]))...)
	}
	want := "Created cloud session:\n\nView: https://claude.ai/code/" + claudeCloudSessionFixture + "\n"
	if string(out) != want {
		t.Fatalf("stripped = %q, want %q", out, want)
	}
	if id, _ := claudeCloudSession([]byte("View: https://claude.ai/code/session_01Bk"), false); id != "" {
		t.Fatalf("accepted a URL that may continue in the next read: %q", id)
	}
	if id, _ := claudeCloudSession([]byte("View: https://claude.ai/code/session_01Bk"), true); id != "session_01Bk" {
		t.Fatalf("missed a URL at end of stream: %q", id)
	}
}

func TestClaudeCloudFollowUpParser(t *testing.T) {
	for _, tc := range []struct {
		name, document, code string
		success              bool
	}{
		{"queued", `{"ok":true,"session_id":"` + claudeCloudSessionFixture + `","url":"https://claude.ai/code/` + claudeCloudSessionFixture + `"}`, "", true},
		{"not ok", `{"ok":false,"error":{"message":"session archived"}}`, "claude_cloud_follow_up_failed", false},
		{"no ok", `{"session_id":"` + claudeCloudSessionFixture + `"}`, "claude_cloud_follow_up_failed", false},
		{"no session", `{"ok":true}`, "cloud_receipt_missing", false},
		{"bad session", `{"ok":true,"session_id":"--flag"}`, "cloud_receipt_missing", false},
		{"not json", `Error: something broke`, "cloud_receipt_missing", false},
		{"not json auth", `Error: not logged in`, "claude_cloud_auth_required", false},
		{"auth error", `{"ok":false,"error":{"message":"Please run /login"}}`, "claude_cloud_auth_required", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := claudeCloudParser{}.Parse([]byte(tc.document), false)
			code, _ := obs.Data["diagnostic_code"].(string)
			if obs.Success != tc.success || code != tc.code || !obs.Terminal {
				t.Fatalf("obs = %+v", obs)
			}
			if tc.success && (obs.Data["session_id"] != claudeCloudSessionFixture || obs.Data["session_url"] != "https://claude.ai/code/"+claudeCloudSessionFixture) {
				t.Fatalf("obs = %+v", obs)
			}
		})
	}
}

// The follow-up turn runs without a PTY through ordinary pipes, and its exit
// status decides failure.
func TestClaudeCloudFollowUpLaunch(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	bin := writeClaudeCloudLauncher(t, `[ -t 1 ] && exit 8
printf '%s\n' "$*" > '`+ran+`'
printf '{"ok":true,"session_id":"%s","url":"https://claude.ai/code/%s"}\n' "$3" "$3"`)
	base := []string{bin, "--settings", `{}`, "--model", "m", "--cloud"}
	argv, err := ContinuationArgv("claude-cloud", base, PromptDeliveryArgv, claudeCloudSessionFixture)
	want := []string{bin, "-p", "--cloud", claudeCloudSessionFixture, "--output-format", "json"}
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %v %v", argv, err)
	}
	got, err := NewClaudeCloud().Launch(context.Background(), LaunchRequest{Argv: append(argv, "next step"), PromptDelivery: PromptDeliveryArgv, PromptArgs: 1, Env: []string{"CLAUDE_CONFIG_DIR=" + t.TempDir()}})
	if err != nil || got.Result == nil || !got.Result.Success || got.Result.Data["session_id"] != claudeCloudSessionFixture {
		t.Fatalf("launch = %+v %v", got.Result, err)
	}
	body, _ := os.ReadFile(ran)
	if strings.TrimSpace(string(body)) != "-p --cloud "+claudeCloudSessionFixture+" --output-format json next step" {
		t.Fatalf("ran %q", body)
	}
	if _, err := NewClaudeCloud().Launch(context.Background(), LaunchRequest{Argv: []string{bin, "-p", "--cloud", "not-a-session", "--output-format", "json", "x"}, PromptDelivery: PromptDeliveryArgv, PromptArgs: 1}); err == nil {
		t.Fatal("continued a non-session ID")
	}
	if _, err := ContinuationArgv("claude-cloud", base, PromptDeliveryStdin, claudeCloudSessionFixture); err == nil {
		t.Fatal("continued with stdin delivery")
	}
}

func TestClaudeCloudRefusesOtherArgv(t *testing.T) {
	for _, argv := range [][]string{{"claude", "-p", "x"}, {"claude", "--model", "m"}, {"claude", "-p", "--cloud", "--flag", "--output-format", "json", "x"}} {
		if _, err := NewClaudeCloud().Launch(context.Background(), LaunchRequest{Argv: argv, PromptDelivery: PromptDeliveryArgv, PromptArgs: 1}); err == nil {
			t.Errorf("accepted %v", argv)
		}
	}
}

type streamingTerminalStub struct {
	bannerOnce bool
	reads      chan struct{}
	closed     chan struct{}
}

func (s *streamingTerminalStub) Read(p []byte) (int, error) {
	if !s.bannerOnce {
		s.bannerOnce = true
		msg := "Created cloud session:\nView: https://claude.ai/code/" + claudeCloudSessionFixture + "\n"
		return copy(p, msg), nil
	}
	select {
	case s.reads <- struct{}{}:
		return copy(p, "more terminal output\n"), nil
	case <-s.closed:
		return 0, io.EOF
	}
}

func (s *streamingTerminalStub) Write(p []byte) (int, error) { return len(p), nil }

func TestDriveClaudeCloudTerminalExitsReaderOnEarlyReturn(t *testing.T) {
	stub := &streamingTerminalStub{reads: make(chan struct{}), closed: make(chan struct{})}
	defer close(stub.closed)
	obs := driveClaudeCloudTerminal(context.Background(), stub, []string{"claude", "--cloud", "task"})
	if !obs.Success || obs.Data["session_id"] != claudeCloudSessionFixture {
		t.Fatalf("obs = %+v", obs)
	}
	// After driveClaudeCloudTerminal returns, its reader goroutine must exit via
	// done rather than blocking forever on the buffered chunks channel.
	// Send >16 chunks so any leaked goroutine blocked on chunks<- would stall.
	for range 32 {
		select {
		case <-stub.reads:
		case <-time.After(200 * time.Millisecond):
			return
		}
	}
	t.Fatal("reader goroutine continued pumping chunks after driveClaudeCloudTerminal returned")
}

func TestClaudeCloudSettingsGuardIdempotentReleaseAndSerializedRestore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	orig := `{"permissions":{"defaultMode":"plan"},"theme":"dark"}` + "\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	rel1, ok1 := acquireSettingsGuard(path)
	rel2, ok2 := acquireSettingsGuard(path)
	if !ok1 || !ok2 {
		t.Fatalf("acquireSettingsGuard failed: %v %v", ok1, ok2)
	}
	drifted := `{"permissions":{"defaultMode":"bypassPermissions"},"theme":"light"}` + "\n"
	if err := os.WriteFile(path, []byte(drifted), 0o600); err != nil {
		t.Fatal(err)
	}
	// Double-releasing the first guard must not decrement the second holder's refcount.
	rel1()
	rel1()
	gotMid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotMid) != drifted {
		t.Fatalf("double release restored early while second launch held guard: %s", gotMid)
	}
	rel2()
	gotAfter, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotAfter), `"defaultMode": "plan"`) || !strings.Contains(string(gotAfter), `"theme": "light"`) {
		t.Fatalf("restore did not repair defaultMode while preserving theme: %s", gotAfter)
	}
}

func TestWriteFileAtomicClampsModeAndRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Existing 0600 mode must not widen when ceiling is 0644.
	if err := writeFileAtomic(path, []byte(`{"a":2}`), 0o644); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %#o, want 0600", info.Mode().Perm())
	}

	// Symlink target must be rejected without modifying the linked file.
	victim := filepath.Join(dir, "victim.json")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(link, []byte("evil"), 0o600); err == nil {
		t.Fatal("writeFileAtomic wrote to symlink destination")
	}
	gotVictim, err := os.ReadFile(victim)
	if err != nil || string(gotVictim) != "untouched" {
		t.Fatalf("victim = %q err=%v", gotVictim, err)
	}

	// settingsGuard.restore must refuse if the guarded path was swapped for a symlink.
	guarded := filepath.Join(dir, "guarded.json")
	if err := os.WriteFile(guarded, []byte(`{"permissions":{"defaultMode":"plan"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	release, ok := acquireSettingsGuard(guarded)
	if !ok {
		t.Fatal("acquireSettingsGuard failed")
	}
	if err := os.Remove(guarded); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, guarded); err != nil {
		t.Fatal(err)
	}
	release()
	if cur, err := os.Lstat(guarded); err != nil || cur.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("restore replaced symlink: stat=%v err=%v", cur, err)
	}
	if gotVictim, _ := os.ReadFile(victim); string(gotVictim) != "untouched" {
		t.Fatalf("restore modified symlink target: %q", gotVictim)
	}
}
