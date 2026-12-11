package config

import (
	"reflect"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
)

func TestCloudAuthTargets(t *testing.T) {
	profile := Profile{
		Adapters:         map[string]Adapter{"claude-cloud": {Executable: "/bin/claude-1-cloud"}, "codex": {Executable: "/bin/codex"}},
		AgentPreferences: &AgentPreferences{Preferred: []AgentPreference{{Agent: "codex-cloud", Model: "m"}, {Agent: "codex", Model: "m"}}},
		Capacity: &Capacity{Pools: map[string]CapacityPool{
			"cloud-codex":  {Candidates: []CapacityCandidate{{Harness: "codex-cloud", Account: "codex", Executable: "/bin/codex"}, {Harness: "codex-cloud", Account: "codex-2", Executable: "/bin/codex-2"}}},
			"cloud-claude": {Candidates: []CapacityCandidate{{Harness: "claude-cloud", Account: "claude-1"}, {Harness: "claude-cloud", Account: "claude-2", Executable: "/bin/claude-2-cloud"}}},
			"mixed":        {Candidates: []CapacityCandidate{{Harness: "codex-cloud", Account: "codex", Executable: "/bin/codex"}, {Harness: "codex", Account: "codex", Executable: "/bin/codex"}}},
			"local":        {Candidates: []CapacityCandidate{{Harness: "codex", Account: "codex", Executable: "/bin/codex"}}},
		}},
	}
	want := []cloudauth.Target{
		{Harness: "claude-cloud", Scope: "adapter", Executable: "/bin/claude-1-cloud"},
		{Harness: "codex-cloud", Scope: "adapter", Executable: "codex"},
		{Harness: "claude-cloud", Scope: "pool", Pool: "cloud-claude", Account: "claude-1", Executable: "/bin/claude-1-cloud"},
		{Harness: "claude-cloud", Scope: "pool", Pool: "cloud-claude", Account: "claude-2", Executable: "/bin/claude-2-cloud"},
		{Harness: "codex-cloud", Scope: "pool", Pool: "cloud-codex", Account: "codex", Executable: "/bin/codex"},
		{Harness: "codex-cloud", Scope: "pool", Pool: "cloud-codex", Account: "codex-2", Executable: "/bin/codex-2"},
		{Harness: "codex-cloud", Scope: "pool", Pool: "mixed", Account: "codex", Executable: "/bin/codex", PoolHasNonCloud: true},
	}
	if got := CloudAuthTargets(profile); !reflect.DeepEqual(got, want) {
		t.Fatalf("targets =\n%+v\nwant\n%+v", got, want)
	}
	if got := CloudAuthTargets(Profile{Adapters: map[string]Adapter{"codex": {Executable: "/bin/codex"}}}); len(got) != 0 {
		t.Fatalf("a profile without cloud harnesses has targets: %+v", got)
	}
}
