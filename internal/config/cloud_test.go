package config

import "testing"

func TestCloudAdapterConfiguration(t *testing.T) {
	for _, tc := range []struct {
		harness, executable, environment string
		valid                            bool
	}{
		{"codex-cloud", "", "env-1", true},
		{"codex-cloud", "", "99318b05-b98c-4630-a63b-6e867378034e~asenvcfg_46b98b2b79ac8191b4a13417feca7801", true},
		{"codex-cloud", "/bin/codex-private", "", false},
		{"codex-cloud", "/bin/codex-private", "env", true},
		{"codex-cloud", "", "-option", false},
		// A stored runtime ID stays loadable so set-profile --replace can migrate it; launch refuses it.
		{"codex-cloud", "", "ccarenv_0324feaeb2ec8191b416637bb88d72fe", true},
		{"codex", "/bin/codex", "env", false},
		{"cursor-cloud", "/bin/cursor-1", "", true},
		{"cursor-cloud", "/bin/cursor-1", "env", false},
	} {
		cfg := Config{SchemaVersion: 1, Profiles: map[string]Profile{"cloud": {
			Adapters: map[string]Adapter{tc.harness: {Executable: tc.executable, Environment: tc.environment}},
		}}}
		if err := cfg.Validate(); (err == nil) != tc.valid {
			t.Errorf("%+v: validation = %v", tc, err)
		}
	}
}
