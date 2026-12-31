// Package diagnostic maps native stderr to content-free correlation metadata.
package diagnostic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

// Stderr contains no source text. Hash is the first 96 bits of SHA-256 over the
// selected scanner line (without its newline); Bytes is its full length.
type Stderr struct {
	Code  string `json:"code"`
	Hash  string `json:"hash"`
	Bytes int    `json:"bytes"`
}

const CodexCloudDisconnectMessage = "Codex Cloud stream disconnected. Remote work may still be running. Use continue only if this execution has a verified thread receipt and the remote turn has finished."

const CodexCapacityMessage = "Selected model is at capacity. Please try a different model."

func IsCodexCapacity(message string) bool { return strings.TrimSpace(message) == CodexCapacityMessage }

// AuthenticationRequired reports a fixed sign-in phrase, including the
// expired or revoked cloud login phrases Codex and Claude Code print.
func AuthenticationRequired(message string) bool {
	return containsAny(strings.ToLower(message), "authentication required", "authentication failed", "auth required", "auth failed", "not authenticated", "unauthorized", "login required", "please login", "please log in", "sign in", "invalid refresh token", "oauthrefreshfailureerror",
		"not logged in", "no login in", "token expired", "session expired", "re-authenticate", "refresh_token_reused", "401 unauthorized", "oauth token")
}

var grokHTTP429 = regexp.MustCompile(`(^|[[:space:]:"])429([[:space:]}",:]|$)`)

var hashPattern = regexp.MustCompile(`^sha256:[a-f0-9]{24}$`)

// PolicyRefused reports an explicit wrapper or host policy refusal (for
// example, a cx wrapper exiting 3 when a forbidden flag is passed).
func PolicyRefused(message string) bool {
	lower := strings.ToLower(message)
	return containsAny(lower, "cx: refused:", "refused: --dangerously-bypass", "refused: --yolo", "refused by host policy", "refused by wrapper policy", "wrapper policy refused", "host policy refused")
}

// NetworkFailure requires an explicit transport failure, not a generic provider
// error or bare HTTP status. Authentication classification must run first.
func NetworkFailure(message string) bool {
	return containsAny(strings.ToLower(message), "network connection failed", "connection refused", "connection reset", "network is unreachable", "no such host", "temporary failure in name resolution", "tls handshake timeout", "i/o timeout", "econnreset", "econnrefused", "enotfound", "eai_again", "connect etimedout", "connection timed out", "error sending request for url")
}

var messages = map[string]string{
	"codex_git_repo_check_required": "Codex requires a trusted Git directory; add --skip-git-repo-check or use the current delegate recipe",
	"unclassified":                  "native execution failed",
	"provider_capacity":             "Selected model is at capacity. Please try a different model.",
	"workspace_trust_required":      "workspace trust required",
	"authentication_required":       "authentication required",
	"approval_required":             "approval required",
	"quota_exceeded":                "quota or rate limit exceeded",
	"model_not_found":               "model not found",
	"executable_not_found":          "executable not found",
	"permission_denied":             "permission denied",
	"stream_disconnected":           "Codex stream disconnected before completion. Check the session before retrying.",
	"cloud_turn_active":             "The remote Codex Cloud thread already has an active turn. Wait for it to finish before retrying continue from the prior execution with a new key.",
	"network":                       "network connection failed",
	"invalid_arguments":             "invalid native command arguments",
	"policy_refused":                "command refused by wrapper or host policy",
}

// FromStderrLine examines at most 4096 bytes for a fixed allow-listed pattern
// set. It hashes the full bounded scanner line, never retaining its text.
func FromStderrLine(line []byte, harnesses ...string) *Stderr {
	harness := ""
	if len(harnesses) > 0 {
		harness = harnesses[0]
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	sum := sha256.Sum256(line)
	prefix := line
	if len(prefix) > 4096 {
		prefix = prefix[:4096]
	}
	text := strings.ToLower(string(prefix))
	code := "unclassified"
	switch {
	case AuthenticationRequired(text):
		code = "authentication_required"
	case harness == "codex" && len(line) <= 4096 && IsCodexCapacity(string(line)):
		code = "provider_capacity"
	case harness == "codex" && strings.TrimSpace(string(line)) == "Not inside a trusted directory and --skip-git-repo-check was not specified.":
		code = "codex_git_repo_check_required"
	case strings.Contains(text, "workspace") && strings.Contains(text, "trust"):
		code = "workspace_trust_required"
	case PolicyRefused(text):
		code = "policy_refused"
	case containsAny(text, "permission denied", "operation not permitted", "access is denied"):
		code = "permission_denied"
	case containsAny(text, "model not found", "unknown model", "model does not exist"):
		code = "model_not_found"
	case containsAny(text, "command not found", "executable file not found", "no such file or directory"):
		code = "executable_not_found"
	case harness == "grok" && (grokHTTP429.MatchString(text) || containsAny(text, "too many requests", "rate_limit", "rate-limit", "usage limit", "weekly limit", "resource_exhausted", "resource exhausted")):
		code = "quota_exceeded"
	case harness == "codex-cloud" && containsAny(text, "app-server stream disconnected", "cloud stream ended"):
		code = "stream_disconnected"
	case harness == "codex-cloud" && strings.Contains(text, "remote thread already has an active turn"):
		code = "cloud_turn_active"
	case (harness == "codex" || harness == "codex-cloud") && containsAny(text,
		"stream disconnected before completion", "idle timeout waiting for sse",
		"idle timeout waiting for websocket", "stream closed before response.completed"):
		code = "stream_disconnected"
	case NetworkFailure(text):
		code = "network"
	case containsAny(text, "unknown flag", "unknown option", "unexpected argument", "unrecognized option"):
		code = "invalid_arguments"
	case containsAny(text, "approval required", "approval denied", "permission required"):
		code = "approval_required"
	case containsAny(text, "quota", "rate limit"):
		code = "quota_exceeded"
	}
	return &Stderr{Code: code, Hash: "sha256:" + hex.EncodeToString(sum[:12]), Bytes: len(line)}
}

func containsAny(text string, patterns ...string) bool {
	for _, pattern := range patterns {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

// Message returns only a constant allow-listed template, never caller text.
func (s *Stderr) Message() string {
	if s == nil {
		return ""
	}
	if message, ok := messages[s.Code]; ok {
		return message
	}
	return messages["unclassified"]
}

func (s *Stderr) Validate() error {
	if s == nil {
		return nil
	}
	if _, ok := messages[s.Code]; !ok {
		return errors.New("invalid stderr diagnostic code")
	}
	if !hashPattern.MatchString(s.Hash) || s.Bytes < 1 || s.Bytes > 8<<20 {
		return errors.New("invalid stderr correlation metadata")
	}
	return nil
}
