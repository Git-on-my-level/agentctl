package cloudauth

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Guidance is the launcher-scoped sign-in command for one cloud launcher and
// the guardrail that keeps it from overwriting another account's login.
// Running it is interactive and belongs to the account owner; agentctl never
// runs it.
type Guidance struct {
	Command        string   `json:"refresh_command"`
	Argv           []string `json:"refresh_argv"`
	Guardrail      string   `json:"guardrail"`
	IsolatedTarget string   `json:"isolated_target,omitempty"`
}

var (
	claudeCloudLauncher = regexp.MustCompile(`^claude-([A-Za-z0-9][A-Za-z0-9._-]*)-cloud$`)
	claudeLocalLauncher = regexp.MustCompile(`^claude-([A-Za-z0-9][A-Za-z0-9._-]*)$`)
	codexAccountLaunch  = regexp.MustCompile(`^codex-([A-Za-z0-9][A-Za-z0-9._-]*)$`)
	cursorAccountLaunch = regexp.MustCompile(`^cursor-([A-Za-z0-9][A-Za-z0-9._-]*)$`)
	shellBare           = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)
)

// Account names the account a launcher is scoped to: the <acct> of
// claude-<acct>-cloud, claude-<acct>, codex-<acct> or cursor-<acct>, or ""
// for a bare or generic launcher (claude, claude-cloud, codex, agentctl, ...).
func Account(harness, executable string) string {
	base := filepath.Base(executable)
	switch harness {
	case ClaudeCloud:
		if match := claudeCloudLauncher.FindStringSubmatch(base); match != nil {
			return match[1]
		}
		if account := claudeLocalAccount(base); account != "" {
			return account
		}
	case CodexCloud:
		return codexAccount(base)
	case CursorCloud:
		return cursorAccount(base)
	}
	return ""
}

// cursorAccount is the <acct> of a hostctl cursor-<acct> launcher.
func cursorAccount(base string) string {
	match := cursorAccountLaunch.FindStringSubmatch(base)
	if match == nil || match[1] == "agent" || match[1] == "account" || strings.HasPrefix(match[1], "account-") {
		return ""
	}
	return match[1]
}

// genericSuffixes are launcher names that carry no account.
var genericSuffixes = map[string]bool{"cloud": true, "code": true, "login": true}

func claudeLocalAccount(base string) string {
	match := claudeLocalLauncher.FindStringSubmatch(base)
	if match == nil || genericSuffixes[match[1]] || strings.HasSuffix(match[1], "-login") || strings.HasSuffix(match[1], "-cloud") {
		return ""
	}
	return match[1]
}

func codexAccount(base string) string {
	match := codexAccountLaunch.FindStringSubmatch(base)
	if match == nil || genericSuffixes[match[1]] || strings.HasSuffix(match[1], "-login") {
		return ""
	}
	return match[1]
}

// RefreshGuidance returns the sign-in command scoped to executable's own
// account. It reads no credentials; it may look for a sibling codex-<acct>-login
// launcher next to executable or on PATH.
func RefreshGuidance(harness, executable string) Guidance {
	exe := strings.TrimSpace(executable)
	switch harness {
	case ClaudeCloud:
		if exe == "" {
			exe = "claude"
		}
		return claudeGuidance(exe)
	case CodexCloud:
		if exe == "" {
			exe = "codex"
		}
		return codexGuidance(exe)
	case CursorCloud:
		return cursorGuidance(exe)
	}
	return Guidance{Argv: []string{}}
}

// cursorGuidance names how to replace a Cursor user API key. Cursor has no
// interactive CLI login for the Cloud Agents API: a key is created in the
// dashboard and stored where the account launcher reads it.
func cursorGuidance(exe string) Guidance {
	never := " Create the key at https://cursor.com/dashboard (API Keys) while signed in to that account. Never put the key in agentctl config, request JSON, argv or a prompt, and do NOT run `cursor-agent login` (it changes the default account's login, not the key)."
	if account := cursorAccount(filepath.Base(exe)); account != "" {
		ref := "cursor-" + account + "-api-key"
		g := Guidance{Argv: []string{"hostctl", "secrets", "set", "--ref", ref, "--overwrite", "--attended"}, IsolatedTarget: "hostctl secret " + ref}
		g.Guardrail = "replaces only the cursor-" + account + " launcher's API key (hostctl secret " + ref + "); other accounts and the default cursor-agent login are untouched." + never
		g.Command = shellCommand(g.Argv)
		return g
	}
	g := Guidance{Argv: []string{}, IsolatedTarget: "CURSOR_API_KEY"}
	g.Guardrail = "set CURSOR_API_KEY in the environment agentctl runs in, or configure the account's launcher (cursor-<acct>) as the cursor-cloud executable." + never
	g.Command = "export CURSOR_API_KEY=<new key>"
	return g
}

func claudeGuidance(exe string) Guidance {
	base := filepath.Base(exe)
	if match := claudeCloudLauncher.FindStringSubmatch(base); match != nil {
		account := match[1]
		g := Guidance{Argv: []string{exe, "auth", "login", "--claudeai"}, IsolatedTarget: "~/.claude-" + account}
		g.Guardrail = "updates only ~/.claude-" + account + "'s stored claude.ai login; preserves ~/.claude and the long-lived hostctl OAuth token (claude-" + account + "-oauth-token). " +
			"Do NOT run bare `claude auth login` (overwrites ~/.claude), `claude-" + account + "-login` or `claude setup-token` (they rotate the long-lived local OAuth token instead of the cloud login)."
		g.Command = shellCommand(g.Argv)
		return g
	}
	if account := claudeLocalAccount(base); account != "" {
		cloud := "claude-" + account + "-cloud"
		if dir := filepath.Dir(exe); exe != base {
			cloud = filepath.Join(dir, cloud)
		}
		g := Guidance{IsolatedTarget: "~/.claude-" + account}
		if executableFile(cloud) || (cloud == "claude-"+account+"-cloud" && onPath(cloud)) {
			g.Argv = []string{cloud, "auth", "login", "--claudeai"}
		} else {
			g.Argv = []string{"env", "-u", "CLAUDE_CODE_OAUTH_TOKEN", "-u", "ANTHROPIC_API_KEY", "-u", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CONFIG_DIR=" + homePath(".claude-"+account), "claude", "auth", "login", "--claudeai"}
		}
		g.Guardrail = "claude-" + account + " is a local launcher that injects CLAUDE_CODE_OAUTH_TOKEN, which `claude --cloud` refuses: point claude-cloud at claude-" + account + "-cloud and sign in with `claude-" + account + "-cloud auth login --claudeai` " +
			"(or `env -u CLAUDE_CODE_OAUTH_TOKEN -u ANTHROPIC_API_KEY -u ANTHROPIC_AUTH_TOKEN CLAUDE_CONFIG_DIR=~/.claude-" + account + " claude auth login --claudeai`); this updates only ~/.claude-" + account + ". " +
			"Do NOT run bare `claude auth login` (overwrites ~/.claude), `claude-" + account + "-login` or `claude setup-token` (they rotate the long-lived local OAuth token, claude-" + account + "-oauth-token)."
		g.Command = shellCommand(g.Argv)
		return g
	}
	g := Guidance{Argv: []string{exe, "auth", "login", "--claudeai"}}
	g.Guardrail = "updates the stored claude.ai login of the active CLAUDE_CONFIG_DIR (~/.claude when unset). Do NOT run `claude setup-token` or `claude-<N>-login` for cloud auth (they mint a long-lived local OAuth token that `claude --cloud` refuses); set CLAUDE_CONFIG_DIR explicitly to sign a separate account in."
	g.Command = shellCommand(g.Argv)
	return g
}

func codexGuidance(exe string) Guidance {
	base := filepath.Base(exe)
	if account := codexAccount(base); account != "" {
		g := Guidance{IsolatedTarget: "~/.codex-" + account + "/auth.json"}
		login := "codex-" + account + "-login"
		found := false
		if exe != base {
			login = filepath.Join(filepath.Dir(exe), login)
			found = executableFile(login)
		} else {
			found = onPath(login)
		}
		g.Guardrail = "updates only ~/.codex-" + account + "/auth.json on this host. Do NOT run bare `codex login` (overwrites ~/.codex/auth.json), and NEVER copy auth.json across Codex homes or hosts (copies share one refresh token and revoke each other)."
		if found {
			g.Argv = []string{login}
		} else {
			g.Argv = []string{exe, "login", "--device-auth"}
			g.Guardrail = "runs with CODEX_HOME=~/.codex-" + account + " (the codex-" + account + " launcher must set it); " + g.Guardrail
		}
		g.Command = shellCommand(g.Argv)
		return g
	}
	g := Guidance{Argv: []string{exe, "login", "--device-auth"}, IsolatedTarget: "~/.codex/auth.json"}
	g.Guardrail = "updates ~/.codex/auth.json (or $CODEX_HOME/auth.json) on this host only. NEVER copy auth.json across Codex homes or hosts (copies share one refresh token and revoke each other)."
	g.Command = shellCommand(g.Argv)
	return g
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func onPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func homePath(name string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, name)
	}
	return filepath.Join("$HOME", name)
}

// shellCommand renders argv for a POSIX shell, quoting only when needed.
func shellCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = shellQuote(arg)
	}
	return strings.Join(parts, " ")
}

func shellQuote(value string) string {
	if shellBare.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
