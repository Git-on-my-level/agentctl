package launchrecipe

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestCloudLaunchRecipes(t *testing.T) {
	for _, tc := range []struct {
		input Input
		argv  []string
	}{
		{Input{Harness: "Codex-Cloud", Model: "gpt-x", Environment: "env-1"}, []string{"codex", "exec", "--cloud", "--env", "env-1", "--skip-git-repo-check", "--json", "-m", "gpt-x", "-"}},
		{Input{Harness: "codex-cloud", Model: "gpt-x", Environment: "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_46b98b2b79ac8191b4a13417feca7801"}, []string{"codex", "exec", "--cloud", "--env", "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_46b98b2b79ac8191b4a13417feca7801", "--skip-git-repo-check", "--json", "-m", "gpt-x", "-"}},
		{Input{Harness: "cursor-cloud", Model: "composer", Branch: "review/one", Repo: "o/r"}, []string{"agentctl", "--agentctl-cursor-cloud", "launch", "--repo", "https://github.com/o/r", "--ref", "review/one", "--model", "composer", "-"}},
		{Input{Harness: "cursor-cloud", Model: "grok-4.7[effort=high]", Branch: "main", Repo: "BasedHardware/omi", Executable: "/home/u/.local/bin/cursor-2"}, []string{"/home/u/.local/bin/cursor-2", "--agentctl-cursor-cloud", "launch", "--repo", "https://github.com/BasedHardware/omi", "--ref", "main", "--model", "grok-4.7[effort=high]", "-"}},
	} {
		got, err := Build(tc.input)
		if err != nil || !reflect.DeepEqual(got.Argv, tc.argv) || got.Permissions != PermissionsUnsupported || len(got.Env) != 0 || (tc.argv != nil && got.PromptDelivery != PromptDeliveryStdin) {
			t.Errorf("recipe for %+v = %+v, %v", tc.input, got, err)
		}
	}
	for _, in := range []Input{
		{Harness: "codex-cloud", Model: "x"},
		{Harness: "codex-cloud", Model: "x", Environment: "--flag"},
		{Harness: "codex-cloud", Model: "x", Environment: "env", Branch: "../main"},
		{Harness: "codex-cloud", Model: "x", Environment: "env", Branch: "review/one"},
		{Harness: "codex-cloud", Model: "x", Environment: "~env"},
		{Harness: "codex-cloud", Model: "x", Environment: "ccarenv_0324feaeb2ec8191b416637bb88d72fe"},
		{Harness: "codex-cloud", Model: "x", Environment: "env", Effort: "high"},
		{Harness: "cursor-cloud", Model: "x", Branch: "main"},
		{Harness: "cursor-cloud", Model: "x", Branch: "main", Repo: "bare-name"},
		{Harness: "cursor-cloud", Model: "x", Repo: "o/r"},
		{Harness: "cursor-cloud", Model: "x", Branch: "main", Repo: "o/r", Environment: "env"},
		{Harness: "cursor-cloud", Model: "--option", Branch: "main", Repo: "o/r"},
		{Harness: "cursor-cloud", Model: "x[effort=hi gh]", Branch: "main", Repo: "o/r"},
		{Harness: "cursor-cloud", Model: "x", Branch: "main", Repo: "o/r", Effort: "high"},
		{Harness: "codex", Model: "x", Environment: "env"},
	} {
		if _, err := Build(in); err == nil {
			t.Errorf("accepted invalid cloud input %+v", in)
		}
	}
}

func TestValidCloudRepo(t *testing.T) {
	for _, repo := range []string{"anx-saas", "Git-on-my-level/agentctl", "o/r.js", "under_score"} {
		if !ValidCloudRepo(repo) {
			t.Errorf("refused %q", repo)
		}
	}
	for _, repo := range []string{"", "a/b/c", "../x", "o/..", ".", "-x y", "o/", "/r", "https://github.com/o/r"} {
		if ValidCloudRepo(repo) {
			t.Errorf("accepted %q", repo)
		}
	}
}

func TestClaudeCloudLaunchRecipe(t *testing.T) {
	got, err := Build(Input{Harness: "Claude-Cloud", Model: "claude-opus-5-5", Environment: "env_01SWw2cSa9AJwhe7ZWVy5WYF", Executable: "/home/u/.local/bin/claude-2-cloud"})
	want := []string{"/home/u/.local/bin/claude-2-cloud", "--settings", `{"remote":{"defaultEnvironmentId":"env_01SWw2cSa9AJwhe7ZWVy5WYF"}}`, "--model", "claude-opus-5-5", "--cloud"}
	if err != nil || !reflect.DeepEqual(got.Argv, want) || got.PromptDelivery != PromptDeliveryArgv || got.Permissions != PermissionsUnsupported || len(got.Env) != 0 {
		t.Fatalf("recipe = %+v, %v", got, err)
	}
	if got, err := Build(Input{Harness: "claude-cloud", Model: "claude-opus-5-5[1m]", Environment: "env_01SWw2cSa9AJwhe7ZWVy5WYF"}); err != nil || got.Argv[0] != "claude" || got.Argv[4] != "claude-opus-5-5[1m]" {
		t.Fatalf("default executable recipe = %+v, %v", got, err)
	}
	if !SupportsCloudEnvironment("claude-cloud") || !SupportsCloudEnvironment("codex-cloud") || SupportsCloudEnvironment("claude-code") {
		t.Fatal("SupportsCloudEnvironment")
	}
	for _, tc := range []struct {
		in   Input
		code string
	}{
		{Input{Harness: "claude-cloud", Model: "m"}, "missing_cloud_environment"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "ccpool_01abcdefgh"}, "cloud_self_hosted_environment"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "ccarenv_0324feaeb2ec8191b416637bb88d72fe"}, "cloud_runtime_environment"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "env_short"}, "invalid_cloud_environment"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_46b98b2b79ac8191b4a13417feca7801"}, "invalid_cloud_environment"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "env_01SWw2cSa9AJwhe7ZWVy5WYF", Branch: "main"}, "cloud_branch_unavailable"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "env_01SWw2cSa9AJwhe7ZWVy5WYF", Effort: "high"}, "cloud_settings_unavailable"},
		{Input{Harness: "claude-cloud", Model: "m", Environment: "env_01SWw2cSa9AJwhe7ZWVy5WYF", Access: AccessReadOnly}, "access_unavailable"},
	} {
		_, err := Build(tc.in)
		var buildErr *Error
		if !errors.As(err, &buildErr) || buildErr.Code != tc.code {
			t.Errorf("Build(%+v) = %v, want %s", tc.in, err, tc.code)
		}
	}
	// codex-cloud keeps its own rule: saved environment IDs, not env_ only.
	if _, err := Build(Input{Harness: "codex-cloud", Model: "m", Environment: "env_01SWw2cSa9AJwhe7ZWVy5WYF"}); err != nil {
		t.Fatalf("codex-cloud env: %v", err)
	}
	if code, _ := HarnessCloudEnvironmentProblem("codex-cloud", "~env"); code == "" {
		t.Fatal("codex-cloud accepted ~env")
	}
}

func TestCloudOverrideGuidance(t *testing.T) {
	for _, tc := range []struct{ harness, env, reason string }{
		{"codex-cloud", "env", "codex exec --cloud"},
		{"claude-cloud", "env_0123456789", "claude-cloud"},
		{"cursor-cloud", "", "cursor-cloud"},
	} {
		_, err := Build(Input{Harness: tc.harness, Model: "m", Environment: tc.env, Speed: "fast", Effort: "high"})
		var issue *Error
		if !errors.As(err, &issue) || issue.Code != "cloud_settings_unavailable" || !strings.Contains(issue.Diagnostic, tc.reason) || !strings.Contains(issue.Diagnostic, "selector.settings.speed") || !strings.Contains(issue.Diagnostic, "selector.settings.effort") {
			t.Errorf("%s: %v", tc.harness, err)
		}
	}
}
