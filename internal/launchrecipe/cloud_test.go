package launchrecipe

import (
	"reflect"
	"testing"
)

func TestCloudLaunchRecipes(t *testing.T) {
	for _, tc := range []struct {
		input Input
		argv  []string
	}{
		{Input{Harness: "Codex-Cloud", Model: "gpt-x", Environment: "env-1"}, []string{"codex", "exec", "--cloud", "--env", "env-1", "--skip-git-repo-check", "--json", "-m", "gpt-x", "-"}},
		{Input{Harness: "codex-cloud", Model: "gpt-x", Environment: "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_46b98b2b79ac8191b4a13417feca7801"}, []string{"codex", "exec", "--cloud", "--env", "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_46b98b2b79ac8191b4a13417feca7801", "--skip-git-repo-check", "--json", "-m", "gpt-x", "-"}},
		{Input{Harness: "cursor-cloud", Model: "composer", Branch: "review/one"}, nil},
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
		{Harness: "cursor-cloud", Model: "x", Executable: "/bin/echo"},
		{Harness: "cursor-cloud", Model: "x", Environment: "env"},
		{Harness: "cursor-cloud", Model: "--option"},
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
