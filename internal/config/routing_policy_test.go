package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
)

func TestRoutingPolicyDecodeValidateAndBundleMaterialize(t *testing.T) {
	raw := `{
		"schema_version": 1,
		"default_profile": "fleet",
		"profiles": {
			"fleet": {
				"routing_policy": {
					"schema_version": 1,
					"scoring": {
						"base_ceiling_long": 0.95,
						"base_ceiling_short": 0.98,
						"short_window_ceiling": 0.90,
						"final_drain_hours": 6.0,
						"final_drain_ceiling": 0.99,
						"co_reset_hours": 0,
						"launch_debit_long": 0.05,
						"launch_debit_short": 0,
						"banked_reset_unlock_days": 10.0
					},
					"accounts": {
						"codex": {"reserve_per_day": 0.12},
						"devin": { "routing_mode": "explicit_only", "reserved_for": ["ios", "grok-bot"] }
					},
					"work_types": {
						"coding": { "pools": ["implement", "ui"], "cloud_pools": ["cloud-codex", "cloud-claude"], "quality_strict": false, "task_length": "long" },
						"review": { "pools": ["review"], "cloud_pools": ["cloud-codex"], "quality_strict": true, "task_length": "short" }
					},
					"state_pools": {
						"code_only": { "priority": ["cloud", "worker_vm", "idle_mac", "local"], "requires": [] },
						"macos_xcode": { "priority": ["macos_xcode"], "requires": ["macos", "xcode"] }
					},
					"host_capabilities": {
						"multica-worker-1": ["linux", "worker_vm", "code_only"],
						"m1-mac-studio": ["macos", "xcode", "macos_xcode", "desktop-e2e"]
					}
				}
			}
		}
	}`
	bundle, err := decodeBundle([]byte(raw))
	if err != nil {
		t.Fatalf("decodeBundle failed: %v", err)
	}
	cfg := MaterializeBundle(bundle)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	rp := cfg.Profiles["fleet"].RoutingPolicy
	if rp == nil {
		t.Fatal("expected routing_policy on materialized profile")
	}
	if rp.AccountRoutingMode("devin") != capacity.RoutingModeExplicitOnly {
		t.Fatalf("devin routing mode = %q", rp.AccountRoutingMode("devin"))
	}
	if rp.AccountRoutingMode("codex") != capacity.RoutingModeAuto {
		t.Fatalf("codex routing mode = %q", rp.AccountRoutingMode("codex"))
	}
	scoring := rp.EffectiveScoring("short", true)
	if scoring.BaseCeilingShort != 0.98 || scoring.TaskLength != capacity.TaskLengthShort || !scoring.QualityStrict || scoring.BankedResetUnlockDays != 10.0 {
		t.Fatalf("unexpected effective scoring: %+v", scoring)
	}

	if scoring.CoResetHours != 0 || scoring.LaunchDebitLong != .05 || scoring.LaunchDebitShort != 0 || rp.AccountReservePerDay("CODEX") != .12 || rp.AccountReservePerDay("other") != 0 {
		t.Fatalf("reserve or scoring lost in bundle: %+v %+v", rp.Accounts, scoring)
	}
	// Verify clone isolation.
	cloned := cloneProfile(cfg.Profiles["fleet"])
	*cloned.RoutingPolicy.Accounts["codex"].ReservePerDay = 0
	if rp.AccountReservePerDay("codex") != .12 {
		t.Fatal("clone mutated source reserve")
	}
	*cloned.RoutingPolicy.Scoring.BaseCeilingLong = 0.80
	if *rp.Scoring.BaseCeilingLong != 0.95 {
		t.Fatalf("clone mutated source scoring: %v", *rp.Scoring.BaseCeilingLong)
	}
}

func TestRoutingPolicyValidationRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"bad schema_version", `{"schema_version":2}`, "schema_version"},
		{"reserve", `{"accounts":{"codex":{"reserve_per_day":1.1}}}`, "reserve_per_day"},
		{"co reset", `{"scoring":{"co_reset_hours":169}}`, "co_reset_hours"},
		{"long debit", `{"scoring":{"launch_debit_long":-0.1}}`, "launch_debit_long"},
		{"short debit", `{"scoring":{"launch_debit_short":0.51}}`, "launch_debit_short"},
		{"bad ceiling", `{"scoring":{"base_ceiling_long":1.5}}`, "base_ceiling_long"},
		{"negative drain hours", `{"scoring":{"final_drain_hours":-1}}`, "final_drain_hours"},
		{"negative unlock days", `{"scoring":{"banked_reset_unlock_days":-2}}`, "banked_reset_unlock_days"},
		{"bad routing_mode", `{"accounts":{"devin":{"routing_mode":"manual"}}}`, "routing_mode"},
		{"empty work_type pools", `{"work_types":{"coding":{"task_length":"long"}}}`, "at least one pool"},
		{"bad task_length", `{"work_types":{"coding":{"pools":["implement"],"task_length":"medium"}}}`, "task_length"},
		{"empty state priority", `{"state_pools":{"code_only":{"priority":[]}}}`, "priority"},
		{"bad host capability", `{"host_capabilities":{"m1":[""]}}`, "invalid capability"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rp RoutingPolicy
			if err := json.Unmarshal([]byte(tc.body), &rp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			err := rp.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestBankedResetUnlockDefaultsOff(t *testing.T) {
	for _, raw := range []string{`{}`, `{"scoring":{"banked_reset_unlock_days":0}}`} {
		var policy RoutingPolicy
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			t.Fatal(err)
		}
		if err := policy.Validate(); err != nil {
			t.Fatal(err)
		}
		if got := policy.EffectiveScoring("long", false).BankedResetUnlockDays; got != 0 {
			t.Fatalf("%s: unlock days=%v", raw, got)
		}
	}
}

func TestConfigAndRoutingPolicyValidateDeterministicErrors(t *testing.T) {
	rp := RoutingPolicy{
		SchemaVersion: 1,
		Accounts: map[string]AccountPolicy{
			"z_acct": {RoutingMode: "bogus"},
			"a_acct": {RoutingMode: "bogus"},
		},
	}
	for i := range 100 {
		err := rp.Validate()
		if err == nil || !strings.Contains(err.Error(), `accounts["a_acct"]`) {
			t.Fatalf("iter %d RoutingPolicy.Validate() = %v, want deterministic a_acct error", i, err)
		}
	}

	cfg := Config{
		SchemaVersion:  SchemaVersion,
		DefaultProfile: "a",
		Profiles: map[string]Profile{
			"z": {Route: &Route{Hosts: map[string]string{"z": "", "a": ""}}},
			"a": {Route: &Route{Hosts: map[string]string{"z": "", "a": ""}}},
		},
	}
	for i := range 100 {
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), `profile "a"`) || !strings.Contains(err.Error(), `hosts["a"]`) {
			t.Fatalf("iter %d Config.Validate() = %v, want deterministic profile a / hosts[a] error", i, err)
		}
	}

	m := Multica{}
	for i := range 100 {
		err := m.Validate()
		if err == nil || err.Error() != "executable is required" {
			t.Fatalf("iter %d Multica.Validate() = %v, want deterministic executable error", i, err)
		}
	}
}
