package launchrecipe

import (
	"reflect"
	"testing"
)

func TestAntigravityCloudRecipe(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, project string
		want                         []string
	}{
		{"no project", "gemini-4-neon-high", "", "", []string{"agy", "--remote-agent", "--model", "gemini-4-neon-high", "-i"}},
		{"compose effort", "gemini-4-neon", "xhigh", "my-project", []string{"agy", "--remote-agent", "--model", "gemini-4-neon-xhigh", "--project", "my-project", "-i"}},
		{"slug has effort", "gemini-4-neon-low", "high", "", []string{"agy", "--remote-agent", "--model", "gemini-4-neon-low", "-i"}},
		{"orchestrator", "gemini-pro-orchestrator-neon", "high", "", []string{"agy", "--remote-agent", "--model", "gemini-pro-orchestrator-neon", "-i"}},
	} {
		recipe, err := Build(Input{Harness: "antigravity-cloud", Model: tc.model, Effort: tc.effort, Environment: tc.project})
		if err != nil || !reflect.DeepEqual(recipe.Argv, tc.want) || recipe.PromptDelivery != PromptDeliveryArgv || recipe.Permissions != PermissionsUnsupported {
			t.Errorf("%s: %+v %v", tc.name, recipe, err)
		}
	}
	for name, in := range map[string]Input{
		"speed":     {Speed: "fast"},
		"ultra":     {Effort: "ultra"},
		"branch":    {Branch: "main"},
		"read only": {Access: AccessReadOnly},
		"project":   {Environment: "has space"},
	} {
		in.Harness, in.Model = "antigravity-cloud", "gemini-4-neon-high"
		if _, err := Build(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
