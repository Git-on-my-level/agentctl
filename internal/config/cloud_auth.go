package config

import (
	"sort"

	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
)

// CloudAuthTargets lists every configured cloud launcher whose login config
// doctor --live checks: a standalone claude-cloud, codex-cloud or cursor-cloud adapter (set
// in adapters or named by agent_preferences) and every cloud pool candidate.
// A candidate without its own executable runs the adapter's, as delegate does.
// It reads configuration only.
func CloudAuthTargets(profile Profile) []cloudauth.Target {
	var targets []cloudauth.Target
	for _, harness := range []string{cloudauth.ClaudeCloud, cloudauth.CodexCloud, cloudauth.CursorCloud} {
		executables := adapterExecutables(profile, harness)
		configured := len(executables) > 0
		for name := range profile.Adapters {
			if canonical, err := launchrecipe.CanonicalHarness(name); err == nil && canonical == harness {
				configured = true
			}
		}
		if profile.AgentPreferences != nil {
			for _, preference := range profile.AgentPreferences.Preferred {
				if canonical, err := launchrecipe.CanonicalHarness(preference.Agent); err == nil && canonical == harness {
					configured = true
				}
			}
		}
		if !configured {
			continue
		}
		if len(executables) == 0 {
			executables = []string{launchrecipe.DefaultExecutable(harness)}
		}
		for _, executable := range executables {
			targets = append(targets, cloudauth.Target{Harness: harness, Scope: cloudauth.ScopeAdapter, Executable: executable})
		}
	}
	if profile.Capacity == nil {
		return targets
	}
	pools := make([]string, 0, len(profile.Capacity.Pools))
	for name := range profile.Capacity.Pools {
		pools = append(pools, name)
	}
	sort.Strings(pools)
	for _, name := range pools {
		candidates := profile.Capacity.Pools[name].Candidates
		hasNonCloud := false
		for _, candidate := range candidates {
			if harness, err := launchrecipe.CanonicalHarness(candidate.Harness); err == nil && !cloudauth.Supported(harness) {
				hasNonCloud = true
				break
			}
		}
		for _, candidate := range candidates {
			harness, err := launchrecipe.CanonicalHarness(candidate.Harness)
			if err != nil || !cloudauth.Supported(harness) {
				continue
			}
			executable := candidate.Executable
			if executable == "" {
				if adapters := adapterExecutables(profile, harness); len(adapters) > 0 {
					executable = adapters[0]
				} else {
					executable = launchrecipe.DefaultExecutable(harness)
				}
			}
			targets = append(targets, cloudauth.Target{Harness: harness, Scope: cloudauth.ScopePool, Pool: name, Account: candidate.Account, Executable: executable, PoolHasNonCloud: hasNonCloud})
		}
	}
	return targets
}

// adapterExecutables returns the sorted distinct executables configured for
// harness under any of its alias names.
func adapterExecutables(profile Profile, harness string) []string {
	seen := map[string]bool{}
	var executables []string
	for name, adapter := range profile.Adapters {
		canonical, err := launchrecipe.CanonicalHarness(name)
		if err != nil || canonical != harness || adapter.Executable == "" || seen[adapter.Executable] {
			continue
		}
		seen[adapter.Executable] = true
		executables = append(executables, adapter.Executable)
	}
	sort.Strings(executables)
	return executables
}
