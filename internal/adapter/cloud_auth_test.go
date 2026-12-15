//go:build darwin || linux

package adapter

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeNamedLauncher(t *testing.T, name, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func assertCloudAuthGuidance(t *testing.T, result *Result, code, command, target string) {
	t.Helper()
	if result.Success || result.State != StateFailed || result.Data["diagnostic_code"] != code {
		t.Fatalf("result = %+v", result)
	}
	argv, _ := result.Data["refresh_argv"].([]string)
	guardrail, _ := result.Data["guardrail"].(string)
	if result.Data["refresh_command"] != command || len(argv) == 0 || guardrail == "" || result.Data["isolated_target"] != target {
		t.Fatalf("guidance = %+v", result.Data)
	}
	if !strings.Contains(result.Error, command) || !strings.Contains(result.Error, guardrail) || strings.Contains(result.Error, "(claude auth login)") {
		t.Fatalf("error = %q", result.Error)
	}
}

// An expired or revoked Codex login fails before thread.started; the JSON
// error event, auth stderr or exit 78 all name codex_cloud_auth_required.
func TestCodexCloudAuthFailures(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"json error without thread", `printf '%s\n' '{"type":"error","message":"Your access token could not be refreshed because your refresh token was already used (refresh_token_reused). Please log out and sign in again."}'; exit 1`},
		{"turn failed after thread", `printf '%s\n' '{"type":"thread.started","thread_id":"` + cloudThreadFixture + `"}' '{"type":"turn.failed","error":{"message":"401 Unauthorized"}}'; exit 1`},
		{"stderr only", `echo 'Error: Not logged in. Run codex login.' >&2; exit 1`},
		{"warning before auth stderr", `echo 'Warning: deprecated flag' >&2; echo 'Error: Not logged in.' >&2; exit 1`},
		{"exit 78", `exit 78`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeNamedLauncher(t, "codex-2", tc.body)
			got, err := NewCodexCloud().Launch(context.Background(), LaunchRequest{Argv: []string{bin, "exec", "--cloud", "--env", "fixture", "task"}})
			if err != nil || got.Result == nil {
				t.Fatalf("launch: %+v %v", got, err)
			}
			assertCloudAuthGuidance(t, got.Result, CodexCloudAuthRequired, bin+" login --device-auth", "~/.codex-2/auth.json")
			if got.Result.Data["account"] != "2" {
				t.Fatalf("account = %v", got.Result.Data["account"])
			}
		})
	}
	// A non-auth turn failure keeps its own code and gains no guidance.
	bin := writeNamedLauncher(t, "codex-2", `printf '%s\n' '{"type":"thread.started","thread_id":"`+cloudThreadFixture+`"}' '{"type":"turn.failed","error":{"message":"quota exhausted"}}'`)
	got, err := NewCodexCloud().Launch(context.Background(), LaunchRequest{Argv: []string{bin, "exec", "--cloud", "--env", "fixture", "task"}})
	if err != nil || got.Result.Data["diagnostic_code"] != "cloud_turn_failed" || got.Result.Data["refresh_command"] != nil {
		t.Fatalf("non-auth failure = %+v %v", got.Result, err)
	}
}

func TestClaudeCloudAuthFailuresNameTheLauncher(t *testing.T) {
	t.Run("pty", func(t *testing.T) {
		bin := writeNamedLauncher(t, "claude-2-cloud", `printf 'Not logged in \302\267 Please run /login\r\n'; exit 1`)
		result := launchClaudeCloud(t, bin)
		assertCloudAuthGuidance(t, &result, ClaudeCloudAuthRequired, bin+" auth login --claudeai", "~/.claude-2")
		if !strings.Contains(result.Error, "claude-2-oauth-token") {
			t.Fatalf("guardrail lacks the OAuth token note: %q", result.Error)
		}
	})
	t.Run("pty prompt echo is not auth failure", func(t *testing.T) {
		bin := writeNamedLauncher(t, "claude-2-cloud", `printf 'Task: fix the sign in redirect and session expired banner\r\n'; exit 1`)
		result := launchClaudeCloud(t, bin)
		if result.Data["diagnostic_code"] != "cloud_receipt_missing" || result.Data["refresh_command"] != nil {
			t.Fatalf("echoed task prose must not classify as auth failure: %+v", result)
		}
	})
	for _, tc := range []struct{ name, body string }{
		{"follow-up json", `printf '{"ok":false,"error":{"message":"OAuth token has expired. Please run /login"}}\n'; exit 1`},
		{"follow-up stderr", `echo 'Error: not logged in' >&2; exit 1`},
		{"follow-up exit 78", `exit 78`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeNamedLauncher(t, "claude-2-cloud", tc.body)
			argv := []string{bin, "-p", "--cloud", claudeCloudSessionFixture, "--output-format", "json", "next"}
			got, err := NewClaudeCloud().Launch(context.Background(), LaunchRequest{Argv: argv, PromptDelivery: PromptDeliveryArgv, PromptArgs: 1, Env: []string{"CLAUDE_CONFIG_DIR=" + t.TempDir()}})
			if err != nil || got.Result == nil {
				t.Fatalf("launch: %+v %v", got, err)
			}
			assertCloudAuthGuidance(t, got.Result, ClaudeCloudAuthRequired, bin+" auth login --claudeai", "~/.claude-2")
			if !reflect.DeepEqual(got.Result.Data["refresh_argv"], []string{bin, "auth", "login", "--claudeai"}) {
				t.Fatalf("argv = %v", got.Result.Data["refresh_argv"])
			}
		})
	}
}
