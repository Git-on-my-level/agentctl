package config

import "testing"

func TestAntigravityCloudEnvironmentResolution(t *testing.T) {
	profile := Profile{Adapters: map[string]Adapter{"antigravity-cloud": {Environments: map[string]string{"acme/widgets": "widgets-project", "default": "fallback-project"}}}}
	environments, fallback, err := CloudAdapterEnvironments(profile, "antigravity-cloud")
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]string{"Acme/Widgets": "widgets-project", "acme/other": "fallback-project", "": "fallback-project"} {
		match, err := ResolveCloudEnvironment(environments, fallback, repo)
		if err != nil || match.EnvironmentID != want {
			t.Errorf("%q: %+v %v", repo, match, err)
		}
	}
	// The project is optional, so a bare adapter entry is valid; a malformed
	// project is not.
	valid := Config{SchemaVersion: 1, Profiles: map[string]Profile{"p": {Adapters: map[string]Adapter{"antigravity-cloud": {}}}}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("bare entry: %v", err)
	}
	valid.Profiles["p"] = Profile{Adapters: map[string]Adapter{"antigravity-cloud": {Environments: map[string]string{"default": "has space"}}}}
	if err := valid.Validate(); err == nil {
		t.Fatal("accepted a project with a space")
	}
}
