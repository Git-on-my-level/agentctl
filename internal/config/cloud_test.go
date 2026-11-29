package config

import "testing"

func TestCloudAdapterConfiguration(t *testing.T) {
	for _, tc := range []struct {
		harness, executable, environment string
		valid                            bool
	}{
		{"codex-cloud", "", "env-1", true},
		{"claude-cloud", "", "ccpool_example", true},
		{"codex-cloud", "/bin/codex-private", "", true},
		{"claude-cloud", "", "", true},
		{"codex-cloud", "", "-option", false},
		{"claude-cloud", "/bin/claude", "env\nother", false},
		{"claude-cloud", " ", "env", false},
		{"codex", "/bin/codex", "env", false},
		{"cursor-cloud", "/bin/cursor", "", false},
	} {
		cfg := Config{SchemaVersion: 1, Profiles: map[string]Profile{"cloud": {
			Adapters: map[string]Adapter{tc.harness: {Executable: tc.executable, Environment: tc.environment}},
		}}}
		if err := cfg.Validate(); (err == nil) != tc.valid {
			t.Errorf("%+v: validation = %v", tc, err)
		}
	}
}
