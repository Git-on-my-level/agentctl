package cloudauth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake launchers are POSIX shell scripts")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbeClaude(t *testing.T) {
	dir := t.TempDir()
	soon := fixedNow.Add(3 * 24 * time.Hour).Format(time.RFC3339)
	later := fixedNow.Add(30 * 24 * time.Hour).Format(time.RFC3339Nano)
	past := fixedNow.Add(-time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name, body, status, reason, method string
		expires                            bool
	}{
		{"ok", `echo '{"loggedIn":true,"authMethod":"claude.ai","email":"private@example.com","orgId":"org-private","loginExpiresAt":"` + later + `"}'`, StatusOK, "", "claude.ai", true},
		{"ok_no_expiry", `echo '{"loggedIn":true,"authMethod":"claude.ai"}'`, StatusOK, "", "claude.ai", false},
		{"stored_login", `echo '{"loggedIn":true,"authMethod":"oauth_token","storedClaudeAiLogin":true}'`, StatusOK, "", "oauth_token", false},
		{"expiring_soon", `echo '{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"` + soon + `"}'`, StatusExpiringSoon, ReasonExpiringSoon, "claude.ai", true},
		{"expired", `echo '{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"` + past + `"}'`, StatusAuthRequired, ReasonExpired, "claude.ai", true},
		{"logged_out", `echo '{"loggedIn":false}'; exit 1`, StatusAuthRequired, ReasonLoggedOut, "", false},
		{"missing_logged_in_field", `echo '{"authenticated":true}'`, StatusUnverified, ReasonProbeFailed, "", false},
		{"empty_json_object", `echo '{}'`, StatusUnverified, ReasonProbeFailed, "", false},
		{"oauth_token", `echo '{"loggedIn":true,"authMethod":"oauth_token"}'`, StatusAuthRequired, ReasonUnsupportedOAuthMethod, "oauth_token", false},
		{"api_key", `echo '{"loggedIn":true,"authMethod":"api_key"}'`, StatusAuthRequired, ReasonWrongAuthMethod, "api_key", false},
		{"banner_then_json", `echo 'notice'; echo '{"loggedIn":true,"authMethod":"claude.ai"}'`, StatusOK, "", "claude.ai", false},
		{"exit_78", `echo 'Not logged in' >&2; exit 78`, StatusAuthRequired, ReasonLoggedOut, "", false},
		{"unknown_output", `echo 'usage: claude'; exit 2`, StatusUnverified, ReasonProbeFailed, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := script(t, dir, "claude-"+tc.name, `[ "$1 $2 $3 $#" = "auth status --json 3" ] || exit 64
[ -t 0 ] && exit 65
`+tc.body)
			check := Probe(context.Background(), ClaudeCloud, exe, fixedNow)
			if check.Status != tc.status || check.Reason != tc.reason || check.AuthMethod != tc.method || (check.ExpiresAt != nil) != tc.expires {
				t.Fatalf("check = %+v", check)
			}
			raw, _ := json.Marshal(check)
			if strings.Contains(string(raw), "private") {
				t.Fatalf("check retained account text: %s", raw)
			}
		})
	}
}

func TestProbeCodex(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, body, status, reason, method string
	}{
		{"chatgpt", `echo 'Logged in using ChatGPT' >&2`, StatusOK, "", "chatgpt"},
		{"api_key", `echo 'Logged in using an API key - sk-***' >&2`, StatusAuthRequired, ReasonUnsupportedAPIMethod, "api_key"},
		{"not_logged_in", `echo 'Not logged in'; exit 1`, StatusAuthRequired, ReasonLoggedOut, ""},
		{"exit_78", `exit 78`, StatusAuthRequired, ReasonLoggedOut, ""},
		{"refresh_reused", `echo 'refresh_token_reused'; exit 1`, StatusAuthRequired, ReasonLoggedOut, ""},
		{"logged_in_other", `echo 'Logged in'`, StatusOK, "", ""},
		{"garbage", `echo 'unexpected'; exit 3`, StatusUnverified, ReasonProbeFailed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := script(t, dir, "codex-"+tc.name, `[ "$1 $2 $#" = "login status 2" ] || exit 64
`+tc.body)
			check := Probe(context.Background(), CodexCloud, exe, fixedNow)
			if check.Status != tc.status || check.Reason != tc.reason || check.AuthMethod != tc.method {
				t.Fatalf("check = %+v", check)
			}
		})
	}
}

func TestProbeMissingExecutableAndTimeout(t *testing.T) {
	missing := Probe(context.Background(), ClaudeCloud, filepath.Join(t.TempDir(), "absent"), fixedNow)
	if missing.Status != StatusUnverified || missing.Reason != ReasonExecutableNotFound {
		t.Fatalf("missing = %+v", missing)
	}
	bare := Probe(context.Background(), CodexCloud, "agentctl-no-such-codex-launcher", fixedNow)
	if bare.Status != StatusUnverified || bare.Reason != ReasonExecutableNotFound {
		t.Fatalf("bare = %+v", bare)
	}
	exe := script(t, t.TempDir(), "codex-slow", `sleep 30`)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	slow := Probe(ctx, CodexCloud, exe, fixedNow)
	if slow.Status != StatusUnverified || slow.Reason != ReasonProbeFailed || time.Since(started) > 3*time.Second {
		t.Fatalf("slow = %+v after %s", slow, time.Since(started))
	}
	if got := Probe(context.Background(), "codex", exe, fixedNow); got.Status != StatusUnverified {
		t.Fatalf("unsupported harness = %+v", got)
	}
}

func TestProbeBoundsOutput(t *testing.T) {
	exe := script(t, t.TempDir(), "claude-big", `head -c 1048576 /dev/zero | tr '\0' 'x'; echo '{"loggedIn":true,"authMethod":"claude.ai"}'`)
	if check := Probe(context.Background(), ClaudeCloud, exe, fixedNow); check.Status != StatusUnverified {
		t.Fatalf("oversized output must not parse: %+v", check)
	}
}

func TestProbeInDirUsesTargetWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	wantDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(wantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantReal, err := filepath.EvalSymlinks(wantDir)
	if err != nil {
		t.Fatal(err)
	}
	exe := script(t, dir, "codex-cwd", `if [ "$(pwd -P)" = "`+wantReal+`" ]; then echo 'Logged in using ChatGPT'; exit 0; fi; echo 'Not logged in'; exit 1`)
	if check := ProbeInDir(context.Background(), CodexCloud, exe, wantDir, fixedNow); check.Status != StatusOK {
		t.Fatalf("ProbeInDir in target cwd = %+v", check)
	}
	if check := ProbeInDir(context.Background(), CodexCloud, exe, dir, fixedNow); check.Status != StatusAuthRequired {
		t.Fatalf("ProbeInDir in other cwd = %+v", check)
	}
}

func TestRefreshGuidanceClaude(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)

	cloud := RefreshGuidance(ClaudeCloud, "/opt/bin/claude-2-cloud")
	if !slices.Equal(cloud.Argv, []string{"/opt/bin/claude-2-cloud", "auth", "login", "--claudeai"}) || cloud.IsolatedTarget != "~/.claude-2" || cloud.Command != "/opt/bin/claude-2-cloud auth login --claudeai" {
		t.Fatalf("cloud = %+v", cloud)
	}
	for _, want := range []string{"~/.claude-2", "claude-2-oauth-token", "Do NOT run bare `claude auth login`", "claude-2-login", "claude setup-token"} {
		if !strings.Contains(cloud.Guardrail, want) {
			t.Fatalf("cloud guardrail misses %q: %s", want, cloud.Guardrail)
		}
	}

	local := RefreshGuidance(ClaudeCloud, filepath.Join(dir, "claude-2"))
	if local.Argv[0] != "env" || !slices.Contains(local.Argv, "CLAUDE_CONFIG_DIR="+filepath.Join(dir, ".claude-2")) || local.IsolatedTarget != "~/.claude-2" {
		t.Fatalf("local = %+v", local)
	}
	for _, want := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "claude-2-cloud auth login --claudeai", "Do NOT run bare `claude auth login`", "claude-2-login"} {
		if !strings.Contains(local.Guardrail, want) {
			t.Fatalf("local guardrail misses %q: %s", want, local.Guardrail)
		}
	}
	sibling := script(t, dir, "claude-2-cloud", "exit 0")
	if local := RefreshGuidance(ClaudeCloud, filepath.Join(dir, "claude-2")); !slices.Equal(local.Argv, []string{sibling, "auth", "login", "--claudeai"}) {
		t.Fatalf("local with sibling = %+v", local)
	}

	bare := RefreshGuidance(ClaudeCloud, "claude")
	if !slices.Equal(bare.Argv, []string{"claude", "auth", "login", "--claudeai"}) || bare.IsolatedTarget != "" {
		t.Fatalf("bare = %+v", bare)
	}
	for _, want := range []string{"CLAUDE_CONFIG_DIR", "~/.claude", "claude setup-token", "claude-<N>-login"} {
		if !strings.Contains(bare.Guardrail, want) {
			t.Fatalf("bare guardrail misses %q: %s", want, bare.Guardrail)
		}
	}
	if quoted := RefreshGuidance(ClaudeCloud, "/tmp/my dir/claude"); quoted.Command != "'/tmp/my dir/claude' auth login --claudeai" {
		t.Fatalf("quoted = %q", quoted.Command)
	}
}

func TestRefreshGuidanceCodex(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	without := RefreshGuidance(CodexCloud, filepath.Join(dir, "codex-2"))
	if !slices.Equal(without.Argv, []string{filepath.Join(dir, "codex-2"), "login", "--device-auth"}) || without.IsolatedTarget != "~/.codex-2/auth.json" || !strings.Contains(without.Guardrail, "CODEX_HOME=~/.codex-2") {
		t.Fatalf("without sibling = %+v", without)
	}
	login := script(t, dir, "codex-2-login", "exit 0")
	with := RefreshGuidance(CodexCloud, filepath.Join(dir, "codex-2"))
	if !slices.Equal(with.Argv, []string{login}) || with.IsolatedTarget != "~/.codex-2/auth.json" {
		t.Fatalf("with sibling = %+v", with)
	}
	for _, want := range []string{"~/.codex-2/auth.json", "Do NOT run bare `codex login`", "NEVER copy auth.json"} {
		if !strings.Contains(with.Guardrail, want) {
			t.Fatalf("guardrail misses %q: %s", want, with.Guardrail)
		}
	}
	if onPath := RefreshGuidance(CodexCloud, "codex-2"); !slices.Equal(onPath.Argv, []string{"codex-2-login"}) {
		t.Fatalf("bare account launcher = %+v", onPath)
	}
	bare := RefreshGuidance(CodexCloud, "codex")
	if !slices.Equal(bare.Argv, []string{"codex", "login", "--device-auth"}) || !strings.Contains(bare.Guardrail, "NEVER copy auth.json") {
		t.Fatalf("bare = %+v", bare)
	}
	if loginItself := RefreshGuidance(CodexCloud, "codex-2-login"); loginItself.IsolatedTarget != "~/.codex/auth.json" {
		t.Fatalf("a -login launcher is not an account launcher: %+v", loginItself)
	}
	if generic := RefreshGuidance(ClaudeCloud, "/x/claude-cloud"); generic.IsolatedTarget != "" || !slices.Equal(generic.Argv, []string{"/x/claude-cloud", "auth", "login", "--claudeai"}) {
		t.Fatalf("generic claude-cloud launcher = %+v", generic)
	}
	if Account(CodexCloud, "/x/codex-2") != "2" || Account(ClaudeCloud, "claude-3-cloud") != "3" || Account(ClaudeCloud, "claude-3") != "3" ||
		Account(ClaudeCloud, "claude") != "" || Account(ClaudeCloud, "claude-cloud") != "" || Account(CodexCloud, "codex-cloud") != "" || Account(CodexCloud, "codex-2-login") != "" {
		t.Fatal("account extraction")
	}
}

func TestEvaluate(t *testing.T) {
	statuses := map[string]string{}
	calls := map[string]int{}
	probe := func(_ context.Context, harness, exe string, now time.Time) Check {
		calls[harness+" "+exe]++
		return Check{Harness: harness, Executable: exe, Status: statuses[exe]}
	}
	pool := func(exe, account string) Target {
		return Target{Harness: ClaudeCloud, Scope: ScopePool, Pool: "cloud-claude", Account: account, Executable: exe}
	}
	adapter := Target{Harness: ClaudeCloud, Scope: ScopeAdapter, Executable: "claude-1-cloud"}
	for _, tc := range []struct {
		name       string
		a, b, c    string
		want       string
		pools      []string
		adapters   []string
		withPool   bool
		withAdapt  bool
		adapterExe string
	}{
		{name: "all_ok", a: StatusOK, b: StatusOK, want: ReportOK, withPool: true},
		{name: "one_required", a: StatusAuthRequired, b: StatusOK, want: ReportDegraded, withPool: true},
		{name: "one_expiring", a: StatusOK, b: StatusExpiringSoon, want: ReportDegraded, withPool: true},
		{name: "unverified_only", a: StatusUnverified, b: StatusUnverified, want: ReportDegraded, withPool: true},
		{name: "all_required", a: StatusAuthRequired, b: StatusAuthRequired, want: ReportUnavailable, pools: []string{"cloud-claude"}, withPool: true},
		{name: "adapter_required_pool_healthy", a: StatusAuthRequired, b: StatusOK, c: StatusAuthRequired, want: ReportDegraded, withPool: true, withAdapt: true},
		{name: "adapter_required_alone", c: StatusAuthRequired, want: ReportUnavailable, adapters: []string{ClaudeCloud}, withAdapt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clear(calls)
			statuses["claude-1-cloud"], statuses["claude-2-cloud"] = tc.a, tc.b
			var targets []Target
			if tc.withPool {
				targets = append(targets, pool("claude-1-cloud", "claude-1"), pool("claude-2-cloud", "claude-2"))
			}
			if tc.withAdapt {
				statuses["claude-adapter"] = tc.c
				adapter.Executable = "claude-adapter"
				targets = append(targets, adapter)
			}
			report := Evaluate(context.Background(), targets, fixedNow, probe)
			if report.Status != tc.want || !slices.Equal(report.UnavailablePools, tc.pools) || !slices.Equal(report.UnavailableAdapters, tc.adapters) {
				t.Fatalf("report = %+v", report)
			}
			for _, entry := range report.Targets {
				if entry.RefreshCommand == "" || entry.Guardrail == "" || len(entry.RefreshArgv) == 0 {
					t.Fatalf("entry lacks guidance: %+v", entry)
				}
			}
		})
	}
	clear(calls)
	statuses["claude-1-cloud"] = StatusOK
	Evaluate(context.Background(), []Target{pool("claude-1-cloud", "a"), {Harness: ClaudeCloud, Scope: ScopeAdapter, Executable: "claude-1-cloud"}, {Harness: ClaudeCloud, Scope: ScopePool, Pool: "other", Executable: "claude-1-cloud"}}, fixedNow, probe)
	if calls[ClaudeCloud+" claude-1-cloud"] != 1 {
		t.Fatalf("probes were not deduplicated: %v", calls)
	}

	// Mixed pool (cloud + non-cloud candidate): even if all cloud candidates need
	// sign-in, the pool stays degraded rather than unavailable.
	statuses["codex-cloud-only"] = StatusAuthRequired
	mixed := Evaluate(context.Background(), []Target{{Harness: CodexCloud, Scope: ScopePool, Pool: "mixed", Account: "codex", Executable: "codex-cloud-only", PoolHasNonCloud: true}}, fixedNow, probe)
	if mixed.Status != ReportDegraded || len(mixed.UnavailablePools) != 0 {
		t.Fatalf("mixed pool = %+v", mixed)
	}
}

func TestCodexCloudProbeIsolatesHome(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "/tmp/parent-codex-2")

	bare := script(t, dir, "codex", `printf '%s' "${CODEX_HOME-unset}" > "$0.home"; echo "Logged in using ChatGPT"`)
	if got := Probe(context.Background(), CodexCloud, bare, fixedNow); got.Status != StatusOK {
		t.Fatalf("bare codex probe = %+v", got)
	}
	if got, err := os.ReadFile(bare + ".home"); err != nil || string(got) != "unset" {
		t.Fatalf("bare codex CODEX_HOME = %q err=%v, want unset", got, err)
	}

	wrapper := script(t, dir, "codex-2", `export CODEX_HOME="$HOME/.codex-2"; printf '%s' "$CODEX_HOME" > "$0.home"; echo "Logged in using ChatGPT"`)
	if got := Probe(context.Background(), CodexCloud, wrapper, fixedNow); got.Status != StatusOK {
		t.Fatalf("codex-2 wrapper probe = %+v", got)
	}
	wantWrapper := filepath.Join(home, ".codex-2")
	if got, err := os.ReadFile(wrapper + ".home"); err != nil || string(got) != wantWrapper {
		t.Fatalf("codex-2 CODEX_HOME = %q err=%v, want %q", got, err, wantWrapper)
	}
}

func TestDecodeClaudeStatusToleratesBracesInBanner(t *testing.T) {
	stdout := []byte("notice: using profile {default}\n" + `{"loggedIn":true,"authMethod":"claude.ai"}` + "\n")
	got := classifyClaude(Check{Harness: ClaudeCloud, Executable: "claude"}, stdout, 0, fixedNow)
	if got.Status != StatusOK || got.AuthMethod != "claude.ai" {
		t.Fatalf("classifyClaude with braced banner = %+v, want StatusOK", got)
	}
}

func TestClaudeGuidanceBareLauncherIgnoresCWDSpoof(t *testing.T) {
	cwd := t.TempDir()
	pathDir := t.TempDir()
	t.Setenv("PATH", pathDir)
	t.Setenv("HOME", t.TempDir())
	script(t, cwd, "claude-2-cloud", "exit 0")
	t.Chdir(cwd)

	got := RefreshGuidance(ClaudeCloud, "claude-2")
	if len(got.Argv) == 0 || got.Argv[0] != "env" {
		t.Fatalf("bare claude-2 trusted CWD claude-2-cloud file not on PATH: %+v", got)
	}
}

func TestEvaluateDeduplicatesAndSortsUnavailableAdapters(t *testing.T) {
	probe := func(_ context.Context, harness, exe string, _ time.Time) Check {
		return Check{Harness: harness, Executable: exe, Status: StatusAuthRequired}
	}
	report := Evaluate(context.Background(), []Target{
		{Harness: CodexCloud, Scope: ScopeAdapter, Executable: "codex-a"},
		{Harness: ClaudeCloud, Scope: ScopeAdapter, Executable: "claude-a"},
		{Harness: CodexCloud, Scope: ScopeAdapter, Executable: "codex-b"},
	}, fixedNow, probe)
	want := []string{ClaudeCloud, CodexCloud}
	if !slices.Equal(report.UnavailableAdapters, want) {
		t.Fatalf("UnavailableAdapters = %v, want %v", report.UnavailableAdapters, want)
	}
}
