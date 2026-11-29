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
		{Input{Harness: "Codex-Cloud", Model: "gpt-x", Environment: "env-1", Branch: "review/one"}, []string{"codex", "cloud", "exec", "--env", "env-1", "--branch", "review/one", "-c", `model="gpt-x"`, "--"}},
		{Input{Harness: "codex-cloud", Model: "gpt-x"}, []string{"codex", "cloud", "exec", "-c", `model="gpt-x"`, "--"}},
		{Input{Harness: "claude-cloud", Model: "opus", Executable: "/bin/custom-claude", Environment: "ccpool_demo"}, []string{"/bin/custom-claude", "--cloud", "--environment", "ccpool_demo", "--model", "opus"}},
		{Input{Harness: "claude-cloud", Model: "opus"}, []string{"claude", "--cloud", "--model", "opus"}},
		{Input{Harness: "cursor-cloud", Model: "composer", Branch: "review/one"}, nil},
	} {
		got, err := Build(tc.input)
		if err != nil || !reflect.DeepEqual(got.Argv, tc.argv) || got.Permissions != PermissionsUnsupported || len(got.Env) != 0 {
			t.Errorf("recipe for %+v = %+v, %v", tc.input, got, err)
		}
	}
	for _, in := range []Input{
		{Harness: "codex-cloud", Model: "x", Environment: "--flag"},
		{Harness: "codex-cloud", Model: "x", Branch: "../main"},
		{Harness: "codex-cloud", Model: "x", Effort: "high"},
		{Harness: "claude-cloud", Model: "x", Access: AccessReadOnly},
		{Harness: "claude-cloud", Model: "x", Branch: "main"},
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
