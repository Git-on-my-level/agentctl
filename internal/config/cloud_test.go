package config

import "testing"

func TestCloudAdapterConfiguration(t *testing.T) {
	for _, tc := range []struct {
		harness, executable, environment string
		valid                            bool
	}{
		{"codex-cloud", "", "env-1", true},
		{"codex-cloud", "/bin/codex-private", "", false},
		{"codex-cloud", "/bin/codex-private", "env", true},
		{"codex-cloud", "", "-option", false},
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
