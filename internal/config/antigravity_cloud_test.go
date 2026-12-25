package config

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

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

// The bundle schema must accept what config validation accepts: a project map
// only, or nothing at all. No JSON Schema library is vendored, so this checks
// which definition the adapter name selects and what that definition demands.
func TestAntigravityCloudBundleSchema(t *testing.T) {
	body, err := os.ReadFile("../../schemas/config-bundle.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	var profile struct {
		Properties struct {
			Adapters struct {
				PatternProperties map[string]struct {
					Ref string `json:"$ref"`
				} `json:"patternProperties"`
			} `json:"adapters"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(body, &schema); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(schema.Defs["profile"], &profile); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"antigravity-cloud", "Antigravity-Cloud"} {
		var refs []string
		for pattern, target := range profile.Properties.Adapters.PatternProperties {
			if regexp.MustCompile(pattern).MatchString(name) {
				refs = append(refs, strings.TrimPrefix(target.Ref, "#/$defs/"))
			}
		}
		if len(refs) != 1 {
			t.Fatalf("%s selects %v", name, refs)
		}
		var definition struct {
			Required   []string                   `json:"required"`
			AnyOf      []json.RawMessage          `json:"anyOf"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(schema.Defs[refs[0]], &definition); err != nil {
			t.Fatal(err)
		}
		if len(definition.Required) != 0 || len(definition.AnyOf) != 0 {
			t.Fatalf("%s rejects an empty adapter", name)
		}
		for _, key := range []string{"executable", "environment", "environments"} {
			if definition.Properties[key] == nil {
				t.Fatalf("%s rejects %s", name, key)
			}
		}
	}
}
