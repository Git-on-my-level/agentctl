package adapter

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

const CallerHarnessEnv = "AGENTCTL_CALLER_HARNESS"
const CallerProviderEnv = "AGENTCTL_CALLER_PROVIDER"
const CallerSessionEnv = "AGENTCTL_CALLER_NATIVE_SESSION_ID"

// mergeEnvironment replaces inherited entries with explicit launch values,
// including empty values. Repeated overrides use the last value.
func mergeEnvironment(env, overrides []string) []string {
	values := make(map[string]string, len(overrides))
	for _, entry := range overrides {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		} else {
			// Preserve exec.Cmd's handling of entries without an equals sign.
			env = append(env, entry)
		}
	}
	return setEnvironment(env, values)
}

// WithoutCallerDeclaration removes an invocation's caller declaration from
// inherited child environments. A native child is a new caller; it must declare
// itself before coordinating further work. Explicit LaunchRequest.Env entries
// are applied after this filter, so a caller can set a child-specific value.
func WithoutCallerDeclaration(env []string) []string {
	return withoutEnvironmentKeys(env, CallerHarnessEnv, CallerProviderEnv, CallerSessionEnv, admission.PriorityEnv)
}

func withoutEnvironmentKeys(env []string, keys ...string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		declared := false
		for _, name := range keys {
			if key == name || (runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
				declared = true
			}
		}
		if !declared {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// launchEnvironment matches the child environment, including the isolation of
// a routed Codex account from the parent's CODEX_HOME.
func launchEnvironment(harness string, overrides []string) []string {
	inherited := WithoutCallerDeclaration(os.Environ())
	if harness == "codex" || harness == "codex-cloud" {
		inherited = withoutEnvironmentKeys(inherited, "CODEX_HOME")
	}
	return mergeEnvironment(inherited, overrides)
}

// Check names only, including explicitly empty entries.
func hasBillingKey(harness string, env []string) bool {
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		if strings.HasPrefix(harness, "claude") {
			if name == "ANTHROPIC_API_KEY" {
				return true
			}
		} else if name == "OPENAI_API_KEY" || name == "CODEX_API_KEY" {
			return true
		}
	}
	return false
}

// RecordUsageIdentity records routing labels only. Remote receipts have no
// local launch environment and must never inherit the caller's home.
func RecordUsageIdentity(e *model.Execution, argv, overrides []string, cwd string) {
	d := e.Delegation
	if d == nil {
		return
	}
	harness := d.Resolved.Harness
	account := harness
	switch harness {
	case "codex", "codex-cloud", "claude-code", "claude-cloud":
		e.Billing = "subscription"
		account = "codex"
		if strings.HasPrefix(harness, "claude") {
			account = "claude"
		}
		if len(argv) > 0 {
			env := launchEnvironment(harness, overrides)
			if hasBillingKey(harness, env) {
				e.Billing = ""
			}
			var home string
			if account == "codex" {
				home, _ = effectiveCodexHome(argv[0], env, cwd)
			} else if path := claudeSettingsPath(argv, env); path != "" {
				home = filepath.Dir(path)
			}
			label := strings.TrimPrefix(filepath.Base(home), ".")
			if label != account+"-home" && model.ValidUsageLabel(label) {
				account = label
			}
		}
	case "opencode":
		if provider, _, ok := strings.Cut(d.Resolved.Model, "/"); ok && model.ValidUsageLabel(provider) {
			account = provider
			if provider == "morph" {
				e.Billing = "subscription"
			}
		}
	}
	if d.Capacity != nil && model.ValidUsageIdentifier(d.Capacity.Account) {
		account = d.Capacity.Account
	}
	if model.ValidUsageIdentifier(account) {
		e.UsageAccount = account
	}
}
