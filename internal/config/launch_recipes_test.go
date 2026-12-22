package config

import (
	"errors"
	"reflect"
	"testing"
)

func TestLaunchRecipesSeparateSyntaxAndRuntimeProvenance(t *testing.T) {
	profile := Profile{Multica: &Multica{Executable: "not-installed", Profile: "p", WorkspaceID: "w", ServerURL: "https://server", AppURL: "https://app"}, AgentPreferences: &AgentPreferences{Mode: "advisory", Preferred: []AgentPreference{
		{Agent: "devin", Model: "fusion-next-model", Speed: "regular"},
		{Agent: "claude", Model: "opus[1m]"},
		{Agent: "claude", Model: "opus[1m]", Speed: "regular"},
		{Agent: "future-harness", Model: "future-model"},
	}}}
	if err := validateProfile(profile); err != nil {
		t.Fatalf("syntax invalid: %v", err)
	}
	static := CheckLaunchRecipes(profile)
	if static.Compatible || static.Status != "incompatible" || len(static.Checks) != 4 || !static.Checks[0].Compatible || !static.Checks[1].Compatible || static.Checks[2].DiagnosticCode != "speed_unavailable" || static.Checks[3].DiagnosticCode != "unsupported_harness" {
		t.Fatalf("unexpected static report: %#v", static)
	}
	if again := CheckLaunchRecipes(profile); !reflect.DeepEqual(again, static) {
		t.Fatal("static report is nondeterministic")
	}
	provenance := CheckProfileProvenance(profile, ProvenanceOptions{ResolveExecutable: func(string) (string, error) { return "", errors.New("missing") }})
	if !provenance.SyntaxValid || provenance.Valid || !reflect.DeepEqual(provenance.LaunchRecipes, static) {
		t.Fatalf("syntax, provenance, and recipes were conflated: %#v", provenance)
	}
}

func TestLaunchRecipesDetectExecutableAliasConflict(t *testing.T) {
	profile := Profile{Adapters: map[string]Adapter{"claude": {Executable: "/one"}, "claude-code": {Executable: "/two"}}, AgentPreferences: &AgentPreferences{Mode: "advisory", Preferred: []AgentPreference{{Agent: "claude", Model: "opus"}}}}
	report := CheckLaunchRecipes(profile)
	if report.Compatible || report.Checks[0].DiagnosticCode != "ambiguous_executable" {
		t.Fatalf("conflicting executable aliases accepted: %#v", report)
	}
	profile.Adapters["claude-code"] = profile.Adapters["claude"]
	if report := CheckLaunchRecipes(profile); !report.Compatible {
		t.Fatalf("identical alias overrides rejected: %#v", report)
	}
}

func TestClaudeCodePreferredEffortPassesDoctorRecipeCheck(t *testing.T) {
	profile := Profile{AgentPreferences: &AgentPreferences{Mode: "advisory", Preferred: []AgentPreference{{
		Agent: "claude-code", Model: "claude-sonnet-4", Effort: "max", Default: true,
	}}}}
	report := CheckLaunchRecipes(profile)
	if !report.Compatible || len(report.Checks) != 1 || !report.Checks[0].Compatible {
		t.Fatalf("Claude Code effort rejected by static recipe check: %#v", report)
	}
}

func TestLaunchRecipesDoNotInventPermissionSupport(t *testing.T) {
	profile := Profile{Delegation: &DelegationPolicy{UnattendedCodingPermissions: true}, AgentPreferences: &AgentPreferences{Mode: "advisory", Preferred: []AgentPreference{{Agent: "omp", Model: "zai/glm-5.3"}, {Agent: "codex", Model: "exact-model"}, {Agent: "devin", Model: "exact-model"}, {Agent: "claude-code", Model: "opus[1m]"}}}}
	report := CheckLaunchRecipes(profile)
	if !report.Compatible || report.Checks[0].Permissions != "unsupported" || report.Checks[1].Permissions != "constrained" || report.Checks[2].Permissions != "full" || report.Checks[3].Permissions != "full" {
		t.Fatalf("permission support misreported: %#v", report)
	}
	if got := CheckLaunchRecipes(Profile{}); !got.Compatible || got.Status != "not_configured" || len(got.Checks) != 0 {
		t.Fatalf("empty catalog misreported: %#v", got)
	}
}

func TestCheckLaunchRecipesCodexCloudEnvironment(t *testing.T) {
	p := Profile{
		AgentPreferences: &AgentPreferences{Preferred: []AgentPreference{{Agent: "codex-cloud", Model: "fixture"}}},
		Adapters:         map[string]Adapter{"CODEX-CLOUD": {Environment: "env-1"}},
	}
	if report := CheckLaunchRecipes(p); !report.Compatible {
		t.Fatalf("configured cloud environment rejected: %+v", report)
	}
	p.Adapters["codex-cloud"] = Adapter{Environment: "env-2"}
	if report := CheckLaunchRecipes(p); report.Compatible || report.Checks[0].DiagnosticCode != "ambiguous_environment" {
		t.Fatalf("conflicting cloud environments accepted: %+v", report)
	}
}
