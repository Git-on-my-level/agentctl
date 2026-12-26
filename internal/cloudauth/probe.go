// Package cloudauth checks whether a cloud launcher (claude-cloud,
// codex-cloud or cursor-cloud) holds a usable login, and names the launcher-scoped command
// that refreshes one without touching another account's credentials.
//
// The probe runs the native CLI's own status command with no stdin, a 5s
// bound and a 64 KiB output bound. It never reads a credentials file, and a
// Check carries only fixed status words and an expiry time: no tokens,
// e-mail addresses, organization IDs or CLI text.
package cloudauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
)

// Harnesses with a cloud login this package can check.
const (
	ClaudeCloud = "claude-cloud"
	CodexCloud  = "codex-cloud"
	CursorCloud = "cursor-cloud"
)

// Check statuses.
const (
	StatusOK           = "ok"
	StatusExpiringSoon = "expiring_soon"
	StatusAuthRequired = "auth_required"
	StatusUnverified   = "unverified"
)

// Check reasons.
const (
	ReasonLoggedOut              = "logged_out"
	ReasonWrongAuthMethod        = "wrong_auth_method"
	ReasonUnsupportedOAuthMethod = "wrong_auth_method_oauth_token"
	ReasonUnsupportedAPIMethod   = "wrong_auth_method_api_key"
	ReasonMissingAPIKey          = "missing_api_key"
	ReasonInvalidAPIKey          = "invalid_api_key"
	ReasonExpired                = "expired"
	ReasonExpiringSoon           = "expiring_soon"
	ReasonExecutableNotFound     = "executable_not_found"
	ReasonProbeFailed            = "probe_failed"
)

const (
	// ProbeTimeout bounds one status subprocess; a sooner parent deadline wins.
	ProbeTimeout = 5 * time.Second
	// ExpiringSoonWindow is how far ahead an expiry counts as expiring soon.
	ExpiringSoonWindow = 7 * 24 * time.Hour
	// probeOutputLimit bounds each retained output stream.
	probeOutputLimit = 64 << 10
	// exitConfigError is EX_CONFIG, which both CLIs use for "not signed in".
	exitConfigError = 78
)

// Check is one probe's content-free outcome.
type Check struct {
	Harness    string     `json:"harness"`
	Executable string     `json:"executable"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason,omitempty"`
	AuthMethod string     `json:"auth_method,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// Supported reports whether harness has a cloud login this package checks.
func Supported(harness string) bool {
	return harness == ClaudeCloud || harness == CodexCloud || harness == CursorCloud
}

// Probe asks executable for its login state. An unsupported harness or a
// probe that cannot decide returns StatusUnverified, never StatusOK.
func Probe(ctx context.Context, harness, executable string, now time.Time) Check {
	return ProbeInDir(ctx, harness, executable, "", now)
}

// ProbeInDir runs Probe in dir when non-empty, matching the working directory
// of a real launch so directory-aware launchers observe the same login.
func ProbeInDir(ctx context.Context, harness, executable, dir string, now time.Time) Check {
	check := Check{Harness: harness, Executable: executable, Status: StatusUnverified, Reason: ReasonProbeFailed}
	var args []string
	switch harness {
	case ClaudeCloud:
		args = []string{"auth", "status", "--json"}
	case CodexCloud:
		args = []string{"login", "status"}
	case CursorCloud:
		// agentctl's own API helper, through the account launcher when one
		// is configured: GET /v1/me with the key the launcher exports.
		args = []string{cursorcloud.HelperFlag, cursorcloud.OpAuthStatus}
	default:
		return check
	}
	if strings.TrimSpace(executable) == "" {
		check.Reason = ReasonExecutableNotFound
		return check
	}
	var env []string
	switch harness {
	case CursorCloud:
		var extra []string
		executable, extra = CursorCloudInvocation(executable)
		env = append(withoutEnvKey(os.Environ(), cursorcloud.RealEnv), extra...)
	case CodexCloud:
		// Match adapter.NativeAdapter.Launch: drop inherited CODEX_HOME so
		// preflight checks the same account home that Launch will execute.
		env = withoutEnvKey(os.Environ(), "CODEX_HOME")
	}
	stdout, stderr, exitCode, notFound := run(ctx, executable, dir, env, args)
	if notFound {
		check.Reason = ReasonExecutableNotFound
		return check
	}
	switch harness {
	case ClaudeCloud:
		return classifyClaude(check, stdout, exitCode, now)
	case CursorCloud:
		return classifyCursor(check, stdout, exitCode)
	}
	return classifyCodex(check, append(stdout, stderr...), exitCode)
}

// CursorCloudInvocation resolves a cursor-cloud executable: agentctl itself
// for the self sentinel, else the account launcher, which execs
// $CURSOR_ACCOUNT_REAL (this agentctl) after exporting CURSOR_API_KEY.
func CursorCloudInvocation(executable string) (string, []string) {
	self, err := os.Executable()
	if err != nil || self == "" {
		self = cursorcloud.SelfExecutable
	}
	if executable == "" || executable == cursorcloud.SelfExecutable {
		executable = self
	}
	return executable, []string{cursorcloud.RealEnv + "=" + self}
}

// classifyCursor reads the helper's one auth.status line. Only fixed words
// are read; the key and its owner are never printed by the helper.
func classifyCursor(check Check, stdout []byte, exitCode int) Check {
	type cursorAuthStatus struct {
		Type    string `json:"type"`
		Status  string `json:"status"`
		Reason  string `json:"reason"`
		KeyKind string `json:"key_kind"`
	}
	var status cursorAuthStatus
	decoded := false
	for line := range bytes.SplitSeq(bytes.TrimSpace(stdout), []byte("\n")) {
		var candidate cursorAuthStatus
		if json.Unmarshal(bytes.TrimSpace(line), &candidate) == nil && candidate.Type == "auth.status" {
			status = candidate
			decoded = true
		}
	}
	switch {
	case decoded && status.Status == StatusOK && exitCode == 0:
		check.Status, check.Reason, check.AuthMethod = StatusOK, "", "api_key"
		if kind := safeWord(status.KeyKind); kind != "" {
			check.AuthMethod = "api_key_" + kind
		}
	case decoded && status.Status == StatusAuthRequired && status.Reason == ReasonInvalidAPIKey:
		check.Status, check.Reason = StatusAuthRequired, ReasonInvalidAPIKey
	case decoded && status.Status == StatusAuthRequired:
		check.Status, check.Reason = StatusAuthRequired, ReasonMissingAPIKey
	case !decoded && exitCode == exitConfigError:
		// The hostctl cursor-account launcher exits 78 without its key file.
		check.Status, check.Reason = StatusAuthRequired, ReasonMissingAPIKey
	default:
		check.Status, check.Reason = StatusUnverified, ReasonProbeFailed
	}
	return check
}

// run starts executable with no stdin and bounded output. exitCode is -1
// when the process did not exit normally (start failure, timeout, signal).
func run(ctx context.Context, executable, dir string, env, args []string) (stdout, stderr []byte, exitCode int, notFound bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdin = nil
	if env != nil {
		cmd.Env = env
	}
	// A launcher whose child keeps the pipes open must not hold the probe.
	cmd.WaitDelay = time.Second
	out := &boundedBuffer{limit: probeOutputLimit}
	errOut := &boundedBuffer{limit: probeOutputLimit}
	cmd.Stdout, cmd.Stderr = out, errOut
	err := cmd.Run()
	if err != nil && (errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)) && cmd.ProcessState == nil {
		return nil, nil, -1, true
	}
	exitCode = -1
	if cmd.ProcessState != nil && ctx.Err() == nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	return out.Bytes(), errOut.Bytes(), exitCode, false
}

// claudeStatus is the only part of `claude auth status --json` agentctl
// reads; other fields (account e-mail, organization) are never decoded.
type claudeStatus struct {
	LoggedIn            *bool `json:"loggedIn"`
	AuthMethod          any   `json:"authMethod"`
	StoredClaudeAiLogin any   `json:"storedClaudeAiLogin"`
	LoginExpiresAt      any   `json:"loginExpiresAt"`
}

func classifyClaude(check Check, stdout []byte, exitCode int, now time.Time) Check {
	status, ok := decodeClaudeStatus(stdout)
	if !ok {
		switch exitCode {
		case exitConfigError:
			check.Status, check.Reason = StatusAuthRequired, ReasonLoggedOut
		default:
			check.Status, check.Reason = StatusUnverified, ReasonProbeFailed
		}
		return check
	}
	method, _ := status.AuthMethod.(string)
	check.AuthMethod = safeWord(method)
	if status.LoggedIn == nil {
		check.Status, check.Reason = StatusUnverified, ReasonProbeFailed
		return check
	}
	if !*status.LoggedIn {
		check.Status, check.Reason = StatusAuthRequired, ReasonLoggedOut
		return check
	}
	stored, _ := status.StoredClaudeAiLogin.(bool)
	if method != "claude.ai" && !stored {
		check.Status, check.Reason = StatusAuthRequired, ReasonWrongAuthMethod
		if method == "oauth_token" {
			check.Reason = ReasonUnsupportedOAuthMethod
		}
		return check
	}
	check.Status, check.Reason = StatusOK, ""
	raw, _ := status.LoginExpiresAt.(string)
	if raw = strings.TrimSpace(raw); raw == "" {
		return check
	}
	expires, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return check
	}
	expires = expires.UTC()
	check.ExpiresAt = &expires
	switch {
	case !expires.After(now):
		check.Status, check.Reason = StatusAuthRequired, ReasonExpired
	case expires.Before(now.Add(ExpiringSoonWindow)):
		check.Status, check.Reason = StatusExpiringSoon, ReasonExpiringSoon
	}
	return check
}

// decodeClaudeStatus reads one JSON object from stdout, tolerating a banner
// line before it (including notices that contain braces).
func decodeClaudeStatus(stdout []byte) (claudeStatus, bool) {
	var status claudeStatus
	text := bytes.TrimSpace(stdout)
	if json.Unmarshal(text, &status) == nil && bytes.HasPrefix(text, []byte("{")) {
		return status, true
	}
	start, end := bytes.IndexByte(text, '{'), bytes.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return claudeStatus{}, false
	}
	status = claudeStatus{}
	if json.Unmarshal(text[start:end+1], &status) == nil {
		return status, true
	}
	for line := range bytes.SplitSeq(text, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("{")) {
			continue
		}
		var candidate claudeStatus
		if json.Unmarshal(trimmed, &candidate) == nil {
			return candidate, true
		}
	}
	return claudeStatus{}, false
}

func classifyCodex(check Check, combined []byte, exitCode int) Check {
	lower := strings.ToLower(string(combined))
	switch {
	case exitCode == 0 && strings.Contains(lower, "chatgpt"):
		check.Status, check.Reason, check.AuthMethod = StatusOK, "", "chatgpt"
	case exitCode == 0 && strings.Contains(lower, "api key"):
		check.Status, check.Reason, check.AuthMethod = StatusAuthRequired, ReasonUnsupportedAPIMethod, "api_key"
	case exitCode == exitConfigError || strings.Contains(lower, "not logged in") || strings.Contains(lower, "no login") || diagnostic.AuthenticationRequired(lower):
		check.Status, check.Reason = StatusAuthRequired, ReasonLoggedOut
	case exitCode == 0 && strings.Contains(lower, "logged in"):
		check.Status, check.Reason = StatusOK, ""
	default:
		check.Status, check.Reason = StatusUnverified, ReasonProbeFailed
	}
	return check
}

// safeWord keeps an auth method name only when it is a short identifier, so
// no free-form CLI text reaches output or the journal.
func safeWord(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 32 {
		return ""
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return ""
		}
	}
	return value
}

// withoutEnvKey strips every entry whose key matches name.
func withoutEnvKey(env []string, name string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key == name || (runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// boundedBuffer keeps the first limit bytes and discards the rest, so a
// chatty CLI never blocks on a full pipe or grows memory.
type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buffer.Len(); room > 0 {
		if len(p) > room {
			b.buffer.Write(p[:room])
		} else {
			b.buffer.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte { return b.buffer.Bytes() }
