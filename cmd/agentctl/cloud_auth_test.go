//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

type cloudAuthDocument struct {
	OK     bool `json:"ok"`
	Result struct {
		ID        string          `json:"id"`
		CloudAuth json.RawMessage `json:"cloud_auth"`
	} `json:"result"`
	Error struct {
		Code        string         `json:"code"`
		ExitCode    int            `json:"exit_code"`
		Details     map[string]any `json:"details"`
		NextActions []struct {
			Argv            []string `json:"argv"`
			SideEffectClass string   `json:"side_effect_class"`
			Preconditions   []string `json:"preconditions"`
		} `json:"next_actions"`
	} `json:"error"`
	Warnings []struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	} `json:"warnings"`
}

func decodeCloudAuth(t *testing.T, out string) cloudAuthDocument {
	t.Helper()
	var doc cloudAuthDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode %v: %s", err, out)
	}
	return doc
}

func (d cloudAuthDocument) warning(code string) map[string]any {
	for _, warning := range d.Warnings {
		if warning.Code == code {
			return warning.Details
		}
	}
	return nil
}

func writeAuthStatus(t *testing.T, launcher, body string) {
	t.Helper()
	if err := os.WriteFile(launcher+".auth", []byte(body+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func probed(launcher string) bool {
	_, err := os.Stat(launcher + ".probes")
	return err == nil
}

// Plans stay offline; a real launch on a signed-out pool account fails
// closed before journaling or launching, and never tries the other account.
func TestCloudAuthPreflightFailsClosedWithoutFailover(t *testing.T) {
	f := newCloudAccountsFixture(t, "git@github.com:owner/project.git", twoAccountEnvironments)
	f.writeFacts(t, map[string]float64{"codex": 0.9, "codex-2": 0.1})
	codex, codex2 := filepath.Join(f.root, "codex"), filepath.Join(f.root, "codex-2")
	writeAuthStatus(t, codex2, `echo 'Not logged in' >&2; exit 1`)

	for _, flags := range [][]string{{"--plan"}, {"--plan", "--detach"}} {
		if code, out := f.invoke("PRIVATE PROMPT", flags...); code != 0 {
			t.Fatalf("plan %v: %d %s", flags, code, out)
		}
	}
	if probed(codex) || probed(codex2) {
		t.Fatal("a plan ran a cloud auth probe")
	}

	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	doc := decodeCloudAuth(t, out)
	if code != 7 || doc.Error.Code != "authentication_required" || doc.Error.Details["diagnostic_code"] != "codex_cloud_auth_required" {
		t.Fatalf("preflight %d %s", code, out)
	}
	details := doc.Error.Details
	if details["harness"] != "codex-cloud" || details["account"] != "codex-2" || details["executable"] != codex2 || details["auth_state"] != "auth_required" || details["reason"] != "logged_out" ||
		details["refresh_command"] != codex2+" login --device-auth" || details["isolated_target"] != "~/.codex-2/auth.json" || !strings.Contains(details["guardrail"].(string), "Do NOT run bare `codex login`") {
		t.Fatalf("details = %+v", details)
	}
	if len(doc.Error.NextActions) != 1 || !slices.Equal(doc.Error.NextActions[0].Argv, []string{codex2, "login", "--device-auth"}) ||
		doc.Error.NextActions[0].SideEffectClass != "external_side_effect" || !slices.Equal(doc.Error.NextActions[0].Preconditions, []string{"interactive sign-in by the account owner"}) {
		t.Fatalf("next actions = %+v", doc.Error.NextActions)
	}
	if _, err := os.Stat(f.ran); !os.IsNotExist(err) {
		t.Fatalf("a launcher ran after the preflight refused: %v", err)
	}
	if probed(codex) {
		t.Fatal("the preflight failed over to the other pool account")
	}
	if journal, err := store.Open(f.journal, store.Options{ReadOnly: true}); err == nil {
		all, listErr := journal.ListExecutions(context.Background(), false)
		journal.Close()
		if listErr != nil || len(all) != 0 {
			t.Fatalf("preflight journaled a run: %+v %v", all, listErr)
		}
	}

	// An unverifiable status launches with a warning.
	writeAuthStatus(t, codex2, `echo 'something new'; exit 3`)
	code, out = f.invoke("PRIVATE PROMPT", "--wait")
	doc = decodeCloudAuth(t, out)
	if code != 0 || !strings.Contains(out, "first by codex-2") || doc.warning("cloud_auth_unverified")["refresh_command"] != codex2+" login --device-auth" {
		t.Fatalf("unverified %d %s", code, out)
	}
	first := doc.Result.ID

	// A follow-up turn checks the same launcher and refuses when it is signed out.
	writeAuthStatus(t, codex2, `exit 78`)
	if code, out := f.command(t, "follow up", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--plan"); code != 0 {
		t.Fatalf("continue plan %d %s", code, out)
	}
	code, out = f.command(t, "follow up", "continue", first, "--request-key", "turn-2", "--prompt-stdin", "--wait")
	doc = decodeCloudAuth(t, out)
	if code != 7 || doc.Error.Details["diagnostic_code"] != "codex_cloud_auth_required" || doc.Error.Details["continues"] != first || len(doc.Error.NextActions) != 1 {
		t.Fatalf("continue %d %s", code, out)
	}
	ran, _ := os.ReadFile(f.ran)
	if strings.Count(string(ran), "\n") != 1 || probed(codex) {
		t.Fatalf("runs after refused follow-up: %q", ran)
	}
}

// A claude.ai login that expires within seven days launches with a warning
// naming the launcher-scoped refresh command.
func TestCloudAuthPreflightWarnsWhenExpiringSoon(t *testing.T) {
	f := newClaudeCloudFixture(t, false)
	launcher := filepath.Join(f.root, "claude-cloud")
	expires := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)
	writeAuthStatus(t, launcher, `echo '{"loggedIn":true,"authMethod":"claude.ai","email":"private@example.com","loginExpiresAt":"`+expires.Format(time.RFC3339)+`"}'; exit 0`)
	if code, out := f.invoke("PRIVATE PROMPT", "--plan"); code != 0 || probed(launcher) {
		t.Fatalf("plan %d %s", code, out)
	}
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	doc := decodeCloudAuth(t, out)
	warning := doc.warning("cloud_auth_expiring_soon")
	if code != 0 || warning == nil || warning["expires_at"] != expires.Format(time.RFC3339) || warning["harness"] != "claude-cloud" ||
		warning["refresh_command"] != launcher+" auth login --claudeai" || !strings.Contains(warning["guardrail"].(string), "CLAUDE_CONFIG_DIR") {
		t.Fatalf("expiring %d %s", code, out)
	}
	if strings.Contains(out, "private@example.com") {
		t.Fatalf("probe output leaked: %s", out)
	}

	// An expired login refuses the follow-up turn with the same guidance.
	writeAuthStatus(t, launcher, `echo '{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"2020-01-01T00:00:00Z"}'; exit 0`)
	code, out = f.command(t, "next", "continue", doc.Result.ID, "--request-key", "turn-2", "--prompt-stdin", "--wait")
	failed := decodeCloudAuth(t, out)
	if code != 7 || failed.Error.Details["diagnostic_code"] != "claude_cloud_auth_required" || failed.Error.Details["reason"] != "expired" || failed.Error.Details["expires_at"] != "2020-01-01T00:00:00Z" {
		t.Fatalf("expired follow-up %d %s", code, out)
	}
}

// A runtime auth failure surfaced by --wait carries the refresh command,
// guardrail and next action.
func TestCodexCloudWaitSurfacesAuthGuidance(t *testing.T) {
	f := cloudFixture(t, "codex-cloud", "git@github.com:owner/project.git", `printf '%s\n' '{"type":"error","message":"Your refresh token was already used (refresh_token_reused); please sign in again"}'; exit 1`, false)
	code, out := f.invoke("PRIVATE PROMPT", "--wait")
	doc := decodeCloudAuth(t, out)
	launcher := filepath.Join(f.root, "cursor-agent")
	failure, _ := doc.Error.Details["failure"].(map[string]any)
	if code != 11 || doc.Error.Details["diagnostic_code"] != "codex_cloud_auth_required" || failure["code"] != "codex_cloud_auth_required" ||
		doc.Error.Details["refresh_command"] != launcher+" login --device-auth" || !strings.Contains(doc.Error.Details["guardrail"].(string), "NEVER copy auth.json") {
		t.Fatalf("wait %d %s", code, out)
	}
	found := false
	for _, action := range doc.Error.NextActions {
		found = found || slices.Equal(action.Argv, []string{launcher, "login", "--device-auth"})
	}
	if !found || strings.Contains(out, "refresh_token_reused") {
		t.Fatalf("actions or leaked text: %s", out)
	}
}

func TestConfigDoctorLiveCloudAuth(t *testing.T) {
	f := newClaudeCloudFixture(t, true)
	adapter := filepath.Join(f.root, "claude-cloud")
	one, two := filepath.Join(f.root, "claude-1-cloud"), filepath.Join(f.root, "claude-2-cloud")
	run := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := testApp(&stdout, &stderr).run(context.Background(), append([]string{"--config", f.config}, args...))
		return code, stdout.String()
	}
	if code, out := run("config", "doctor"); code != 0 || strings.Contains(out, "cloud_auth") || probed(adapter) || probed(one) || probed(two) {
		t.Fatalf("offline doctor %d %s", code, out)
	}
	code, out := run("config", "doctor", "--live")
	doc := decodeCloudAuth(t, out)
	if code != 0 || !strings.Contains(string(doc.Result.CloudAuth), `"status":"ok"`) || len(doc.Warnings) != 0 {
		t.Fatalf("all ok %d %s", code, out)
	}
	for _, launcher := range []string{adapter, one, two} {
		body, _ := os.ReadFile(launcher + ".probes")
		if string(body) != "auth\n" {
			t.Fatalf("%s probed %q", launcher, body)
		}
	}

	// One of two pool accounts signed out: degraded, exit 0, with warnings.
	writeAuthStatus(t, two, `echo '{"loggedIn":false}'; exit 1`)
	code, out = run("config", "doctor", "--live")
	doc = decodeCloudAuth(t, out)
	required := doc.warning("cloud_auth_account_required")
	if code != 0 || !strings.Contains(string(doc.Result.CloudAuth), `"status":"degraded"`) || required == nil || required["account"] != "claude-2" || required["pool"] != "cloud-claude" ||
		required["refresh_command"] != two+" auth login --claudeai" || !strings.Contains(required["guardrail"].(string), "claude-2-oauth-token") {
		t.Fatalf("degraded %d %s", code, out)
	}
	writeAuthStatus(t, one, `echo '{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"`+time.Now().UTC().Add(48*time.Hour).Format(time.RFC3339)+`"}'; exit 0`)
	code, out = run("config", "doctor", "--live")
	doc = decodeCloudAuth(t, out)
	if code != 0 || doc.warning("cloud_auth_expiring_soon") == nil || doc.warning("cloud_auth_account_required") == nil {
		t.Fatalf("expiring %d %s", code, out)
	}
	if code, text := run("--output", "text", "config", "doctor", "--live"); code != 0 || !strings.Contains(text, "config.cloud_auth status=degraded") || !strings.Contains(text, "config.cloud_auth_check") || !strings.Contains(text, "refresh_command=") {
		t.Fatalf("text %d %s", code, text)
	}

	// Every pool account signed out: unavailable, exit 6, with refresh actions.
	writeAuthStatus(t, one, `exit 78`)
	code, out = run("config", "doctor", "--live")
	doc = decodeCloudAuth(t, out)
	if code != 6 || doc.Error.Code != "dependency_unavailable" || doc.Error.Details["diagnostic_code"] != "cloud_auth_unavailable" || len(doc.Error.NextActions) != 2 || !strings.Contains(out, `"unavailable_pools":["cloud-claude"]`) {
		t.Fatalf("unavailable %d %s", code, out)
	}
}

func TestScopeRemoteCloudAuthError(t *testing.T) {
	problem := cloudAuthRequiredError(
		cloudAuthTarget{harness: "claude-cloud", executable: "/remote/bin/claude-2-cloud", account: "2"},
		cloudauth.Check{Status: cloudauth.StatusAuthRequired, Reason: cloudauth.ReasonLoggedOut},
		cloudauth.RefreshGuidance("claude-cloud", "/remote/bin/claude-2-cloud"),
	)
	scopeRemoteCloudAuthError(problem, "m1-mac-studio")
	if problem.Details["remote_host"] != "m1-mac-studio" {
		t.Fatalf("remote_host = %v", problem.Details["remote_host"])
	}
	if len(problem.NextActions) != 1 {
		t.Fatalf("next actions = %+v", problem.NextActions)
	}
	argv := problem.NextActions[0].Argv
	if len(argv) != 5 || argv[0] != "ssh" || argv[1] != "-t" || argv[2] != "--" || argv[3] != "m1-mac-studio" || !strings.Contains(argv[4], "/remote/bin/claude-2-cloud") {
		t.Fatalf("scoped argv = %v", argv)
	}
	if !strings.Contains(problem.NextActions[0].Label, "m1-mac-studio") {
		t.Fatalf("scoped label = %q", problem.NextActions[0].Label)
	}
}
