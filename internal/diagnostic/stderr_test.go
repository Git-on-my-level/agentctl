package diagnostic

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestStderrMetadataNeverRetainsSourceText(t *testing.T) {
	for _, line := range []string{
		"fatal: unable to process verbatim confidential user prompt",
		"fatal: opaque-token-Xb7sQ9",
		"model not found: verbatim confidential user prompt opaque-token-Xb7sQ9",
		`{"error":"opaque-token-Xb7sQ9","prompt":"verbatim confidential user prompt"}`,
	} {
		got := FromStderrLine([]byte(line))
		sum := sha256.Sum256([]byte(line))
		if err := got.Validate(); err != nil {
			t.Fatal(err)
		}
		if got.Hash != "sha256:"+hex.EncodeToString(sum[:12]) || got.Bytes != len(line) {
			t.Fatalf("incorrect correlation: %#v", got)
		}
		encoded, _ := json.Marshal(got)
		for _, secret := range []string{"verbatim confidential user prompt", "opaque-token-Xb7sQ9", line} {
			if strings.Contains(string(encoded)+got.Message(), secret) {
				t.Fatal("source text escaped metadata boundary")
			}
		}
	}
}

func TestStderrClassifierIsBoundedAndAllowlisted(t *testing.T) {
	for _, tc := range []struct{ line, code string }{
		{CodexCapacityMessage, "provider_capacity"},
		{"HTTP 429", "unclassified"},
		{"not at capacity; authentication required", "authentication_required"},
		{"not at capacity", "unclassified"},
		{"earlier request was at capacity", "unclassified"},
		{CodexCapacityMessage + " private task", "unclassified"},
		{"workspace trust required", "workspace_trust_required"},
		{"Authentication required", "authentication_required"},
		{"OAuthRefreshFailureError: invalid refresh token private-value", "authentication_required"},
		{"unknown model private-model-id", "model_not_found"},
		{"command not found: private-command", "executable_not_found"},
		{"operation not permitted private-path", "permission_denied"},
		{"connection refused private-host", "network"},
		{"unexpected argument '--private-flag'", "invalid_arguments"},
		{strings.Repeat("x", 4096) + " at capacity", "unclassified"},
	} {
		got := FromStderrLine([]byte(tc.line), "codex")
		if got.Code != tc.code {
			t.Fatalf("code=%s want=%s", got.Code, tc.code)
		}
	}
	if FromStderrLine([]byte("   ")) != nil {
		t.Fatal("empty line must be skipped")
	}
	for _, invalid := range []*Stderr{
		{Code: "arbitrary source text", Hash: "sha256:" + strings.Repeat("a", 24), Bytes: 1},
		{Code: "unclassified", Hash: "arbitrary source text", Bytes: 1},
		{Code: "unclassified", Hash: "sha256:" + strings.Repeat("a", 24), Bytes: 0},
	} {
		if invalid.Validate() == nil {
			t.Fatal("invalid metadata accepted")
		}
	}
}

func TestAuthenticationRequiredCloudPhrases(t *testing.T) {
	for _, message := range []string{
		"Error: Not logged in. Run codex login.",
		"no login in this CODEX_HOME",
		"access token expired",
		"Your session expired; please re-authenticate",
		"refresh_token_reused",
		"HTTP 401 Unauthorized",
		"OAuth token has expired",
	} {
		if !AuthenticationRequired(message) {
			t.Fatalf("%q was not classified as authentication", message)
		}
		if got := FromStderrLine([]byte(message)); got.Code != "authentication_required" {
			t.Fatalf("%q stderr code = %s", message, got.Code)
		}
	}
	if AuthenticationRequired("Selected model is at capacity. Please try a different model.") {
		t.Fatal("capacity text classified as authentication")
	}
}

func TestCodexStreamDisconnects(t *testing.T) {
	for _, harness := range []string{"codex", "codex-cloud"} {
		for _, phrase := range []string{
			"Stream disconnected before completion: error sending request for url",
			"idle timeout waiting for SSE",
			"stream closed before response.completed",
			"idle timeout waiting for WebSocket",
		} {
			line := []byte("ERROR: " + phrase + " private-value")
			got := FromStderrLine(line, harness)
			if got.Code != "stream_disconnected" || got.Validate() != nil || got.Bytes != len(line) ||
				!strings.Contains(got.Message(), "retrying") || strings.Contains(got.Message(), "private-value") {
				t.Errorf("%s %q: %#v %s", harness, phrase, got, got.Message())
			}
		}
		for line, want := range map[string]string{
			"stream disconnected before completion: 401 Unauthorized": "authentication_required",
			"stream closed": "unclassified",
			strings.Repeat("x", 4096) + "idle timeout waiting for SSE": "unclassified",
		} {
			if got := FromStderrLine([]byte(line), harness); got.Code != want {
				t.Errorf("%s: %#v, want %s", harness, got, want)
			}
		}
	}
	for _, harness := range []string{"", "generic-process", "cursor-cloud", "claude-code"} {
		if got := FromStderrLine([]byte("stream disconnected before completion"), harness); got.Code != "unclassified" {
			t.Errorf("%s: unexpected %s", harness, got.Code)
		}
	}
}

func TestPolicyRefusedStderrDiagnostic(t *testing.T) {
	line := []byte("cx: refused: --dangerously-bypass-approvals-and-sandbox turns off Codex's approvals and sandbox. House rule: use -p git-write (cx exec -p git-write ...).")
	got := FromStderrLine(line, "codex")
	if got == nil || got.Code != "policy_refused" || got.Validate() != nil {
		t.Fatalf("got=%#v, want policy_refused", got)
	}
	if strings.Contains(strings.ToLower(got.Message()), "approval") {
		t.Fatalf("policy refusal message should not look like approval_required: %q", got.Message())
	}
}

func TestCodexCloudOnlyStderr(t *testing.T) {
	for line, want := range map[string]string{
		"Error: app-server stream disconnected":                     "stream_disconnected",
		"Cloud stream ended. Reopen the conversation to reconnect.": "stream_disconnected",
		"Error: remote thread already has an active turn":           "cloud_turn_active",
	} {
		if d := FromStderrLine([]byte(line), "codex-cloud"); d.Code != want || d.Validate() != nil {
			t.Errorf("%q: %+v", line, d)
		}
		for _, harness := range []string{"codex", "cursor-cloud", "generic-process"} {
			if d := FromStderrLine([]byte(line), harness); d.Code != "unclassified" {
				t.Errorf("%s: %+v", harness, d)
			}
		}
	}
}
