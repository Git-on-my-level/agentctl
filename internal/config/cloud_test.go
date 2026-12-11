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
		{"codex-cloud", "", "ccarenv_b64_Y2NhcmVudl8wMzI0ZmVhZWIyZWM4MTkxYjQxNjYzN2JiODhkNzJmZQ", false},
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
