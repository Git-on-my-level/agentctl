package launchrecipe

import (
	"reflect"
	"strings"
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

func TestAntigravityCloudPromptBound(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		size   int
		ok     bool
	}{
		{"a", MaxCloudArgvPromptBytes, true},
		{"a", MaxCloudArgvPromptBytes + 1, false},
		{"-", MaxCloudArgvPromptBytes - 3, true},
		{"-", MaxCloudArgvPromptBytes - 2, false},
	} {
		prompt := []byte(tc.prefix + strings.Repeat("a", tc.size-1))
		if got := CloudArgvPromptProblem("antigravity-cloud", prompt) == nil; got != tc.ok {
			t.Errorf("%q %d: accepted=%v", tc.prefix, tc.size, got)
		}
	}
}
