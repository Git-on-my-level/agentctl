package config

import (
	"errors"
	"testing"
)

const (
	envSaas    = "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_6a06da3154088191b5d6149a7bd25240"
	envOSS     = "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_0000000000000000000000000000000a"
	envDefault = "asenvcfg_base"

	claudeEnvSaas = "env_01BkbAZnKzKaF9LfbTfkczuJ"
	claudeEnvZhc  = "env_01SWw2cSa9AJwhe7ZWVy5WYF"
)

func TestResolveCloudEnvironment(t *testing.T) {
	environments := map[string]string{"Git-on-my-level/anx-saas": envSaas, "anx-oss": envOSS, "default": envDefault}
	for _, tc := range []struct {
		repo, fallback, id, key string
	}{
		{"git-on-my-level/ANX-SAAS", "", envSaas, "Git-on-my-level/anx-saas"},
		{"anx-saas", "", envSaas, "Git-on-my-level/anx-saas"},
		{"someone/anx-oss", "", envOSS, "anx-oss"},
		{"ANX-OSS", "", envOSS, "anx-oss"},
		{"other/zhc", "", envDefault, "default"},
		{"", "", envDefault, "default"},
		{"other/anx-saas", "", envDefault, "default"},
	} {
		got, err := ResolveCloudEnvironment(environments, tc.fallback, tc.repo)
		if err != nil || got.EnvironmentID != tc.id || got.Key != tc.key {
			t.Errorf("repo %q: %+v %v", tc.repo, got, err)
		}
	}
	// The legacy single environment is the last fallback.
	if got, _ := ResolveCloudEnvironment(map[string]string{"anx-oss": envOSS}, "legacy-env", "o/zhc"); got.EnvironmentID != "legacy-env" || got.Key != CloudEnvironmentFallbackKey {
		t.Fatalf("fallback: %+v", got)
	}
	if got, err := ResolveCloudEnvironment(map[string]string{"anx-oss": envOSS}, "", "o/zhc"); err != nil || got.EnvironmentID != "" {
		t.Fatalf("unmatched: %+v %v", got, err)
	}
	// A bare name matching two owners is ambiguous, never a guess.
	_, err := ResolveCloudEnvironment(map[string]string{"a/tool": envSaas, "b/tool": envOSS, "default": envDefault}, "", "tool")
	if !errors.Is(err, ErrAmbiguousCloudEnvironment) {
		t.Fatalf("ambiguous bare name: %v", err)
	}
}

func TestResolveCloudEnvironmentCaseVariantDeterminism(t *testing.T) {
	for i := 0; i < 100; i++ {
		envs := map[string]string{"Acme/Repo": envSaas, "acme/repo": envOSS}
		got, err := ResolveCloudEnvironment(envs, "", "Acme/Repo")
		if err != nil || got.EnvironmentID != envSaas || got.Key != "Acme/Repo" {
			t.Fatalf("iter %d exact qualified: %+v %v", i, got, err)
		}
		if _, err := ResolveCloudEnvironment(envs, "", "ACME/REPO"); !errors.Is(err, ErrAmbiguousCloudEnvironment) {
			t.Fatalf("iter %d ambiguous qualified: %v", i, err)
		}

		bare := map[string]string{"Tool": envSaas, "tool": envOSS, "default": envDefault}
		got, err = ResolveCloudEnvironment(bare, "", "tool")
		if err != nil || got.EnvironmentID != envOSS || got.Key != "tool" {
			t.Fatalf("iter %d exact bare: %+v %v", i, got, err)
		}
		if _, err := ResolveCloudEnvironment(bare, "", "someone/tool"); !errors.Is(err, ErrAmbiguousCloudEnvironment) {
			t.Fatalf("iter %d ambiguous bare via qualified repo: %v", i, err)
		}

		defs := map[string]string{"Default": envSaas, "DEFAULT": envOSS}
		if _, err := ResolveCloudEnvironment(defs, "", "other/repo"); !errors.Is(err, ErrAmbiguousCloudEnvironment) {
			t.Fatalf("iter %d ambiguous default: %v", i, err)
		}
		defsExact := map[string]string{"default": envDefault, "DEFAULT": envOSS}
		got, err = ResolveCloudEnvironment(defsExact, "", "other/repo")
		if err != nil || got.EnvironmentID != envDefault || got.Key != "default" {
			t.Fatalf("iter %d exact default: %+v %v", i, got, err)
		}
	}
}

func TestCloudEnvironmentsValidation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		adapter      Adapter
		harness      string
		candidateEnv map[string]string
		valid        bool
	}{
		{"map only", Adapter{Environments: map[string]string{"default": envDefault}}, "codex-cloud", nil, true},
		{"map and legacy", Adapter{Environment: envOSS, Environments: map[string]string{"o/r": envSaas}}, "codex-cloud", nil, true},
		{"runtime id in map", Adapter{Environments: map[string]string{"default": "ccarenv_0324feaeb2ec8191b416637bb88d72fe"}}, "codex-cloud", nil, false},
		{"bad key", Adapter{Environments: map[string]string{"a/b/c": envSaas}}, "codex-cloud", nil, false},
		{"case duplicate", Adapter{Environments: map[string]string{"O/R": envSaas, "o/r": envOSS}}, "codex-cloud", nil, false},
		{"local harness", Adapter{Executable: "/bin/codex", Environments: map[string]string{"default": envDefault}}, "codex", nil, false},
		{"candidate map", Adapter{Environment: envDefault}, "codex-cloud", map[string]string{"anx-saas": envSaas}, true},
		{"candidate bad id", Adapter{Environment: envDefault}, "codex-cloud", map[string]string{"anx-saas": "--flag"}, false},
		{"claude hosted map", Adapter{Environments: map[string]string{"anx-saas": claudeEnvSaas, "default": claudeEnvZhc}}, "claude-cloud", nil, true},
		{"claude legacy single", Adapter{Environment: claudeEnvZhc}, "claude-cloud", nil, true},
		{"claude self-hosted pool", Adapter{Environments: map[string]string{"default": "ccpool_01BkbAZnKzKaF9Lf"}}, "claude-cloud", nil, false},
		{"claude runtime id", Adapter{Environments: map[string]string{"default": "ccarenv_0324feaeb2ec8191b416637bb88d72fe"}}, "claude-cloud", nil, false},
		{"claude codex id", Adapter{Environments: map[string]string{"default": envSaas}}, "claude-cloud", nil, false},
		{"claude bad single", Adapter{Environment: "ccpool_01BkbAZnKzKaF9Lf"}, "claude-cloud", nil, false},
		{"claude candidate map", Adapter{Environment: claudeEnvZhc}, "claude-cloud", map[string]string{"anx-saas": claudeEnvSaas}, true},
		{"claude candidate codex id", Adapter{Environment: claudeEnvZhc}, "claude-cloud", map[string]string{"anx-saas": envSaas}, false},
	} {
		profile := Profile{Adapters: map[string]Adapter{tc.harness: tc.adapter}}
		if tc.candidateEnv != nil {
			profile.Capacity = &Capacity{Pools: map[string]CapacityPool{"cloud-codex": {Candidates: []CapacityCandidate{{Harness: tc.harness, Model: "gpt-x", Account: "codex", Environments: tc.candidateEnv}}}}}
		}
		cfg := Config{SchemaVersion: 1, Profiles: map[string]Profile{"cloud": profile}}
		if err := cfg.Validate(); (err == nil) != tc.valid {
			t.Errorf("%s: validation = %v", tc.name, err)
		}
	}
	// A local candidate cannot carry a cloud environment map.
	capacity := Capacity{Pools: map[string]CapacityPool{"p": {Candidates: []CapacityCandidate{{Harness: "codex", Model: "gpt-x", Account: "codex", Environments: map[string]string{"default": envDefault}}}}}}
	if err := capacity.Validate(); err == nil {
		t.Fatal("local candidate accepted environments")
	}
}

func TestCloudAdapterEnvironmentsMergesAliases(t *testing.T) {
	profile := Profile{Adapters: map[string]Adapter{
		"codex-cloud": {Environments: map[string]string{"o/r": envSaas}},
		"Codex-Cloud": {Environment: envDefault, Environments: map[string]string{"O/R": envSaas, "x": envOSS}},
	}}
	merged, fallback, err := CloudAdapterEnvironments(profile, "codex-cloud")
	if err != nil || fallback != envDefault || len(merged) != 2 {
		t.Fatalf("merge: %v %q %v", merged, fallback, err)
	}
	profile.Adapters["Codex-Cloud"] = Adapter{Environments: map[string]string{"o/r": envOSS}}
	if _, _, err := CloudAdapterEnvironments(profile, "codex-cloud"); err == nil {
		t.Fatal("conflicting aliases accepted")
	}
}

func TestCandidateCloudEnvironmentsAreAccountScoped(t *testing.T) {
	profile := Profile{Adapters: map[string]Adapter{"codex-cloud": {Environment: envDefault}}}
	single := CapacityPool{Candidates: []CapacityCandidate{{Harness: "codex-cloud", Model: "m", Account: "codex"}}}
	if _, fallback, err := CandidateCloudEnvironments(profile, single, single.Candidates[0]); err != nil || fallback != envDefault {
		t.Fatalf("single account fallback: %q %v", fallback, err)
	}
	multi := CapacityPool{Candidates: []CapacityCandidate{
		{Harness: "codex-cloud", Model: "m", Account: "codex", Environments: map[string]string{"default": envSaas}},
		{Harness: "codex-cloud", Model: "m", Account: "codex-2"},
	}}
	if environments, fallback, _ := CandidateCloudEnvironments(profile, multi, multi.Candidates[1]); len(environments) != 0 || fallback != "" {
		t.Fatalf("multi-account pool borrowed the adapter environment: %v %q", environments, fallback)
	}
	if environments, _, _ := CandidateCloudEnvironments(profile, multi, multi.Candidates[0]); environments["default"] != envSaas {
		t.Fatalf("candidate map: %v", environments)
	}
}
