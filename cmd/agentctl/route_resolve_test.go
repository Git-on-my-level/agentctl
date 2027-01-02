package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/route"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func setupRouteTestEnv(t *testing.T, now time.Time, factsJSON string) (configPath, overridesPath string, a *app) {
	t.Helper()
	dir := testutil.TempDir(t)
	factsPath := filepath.Join(dir, "facts.json")
	if err := os.WriteFile(factsPath, []byte(factsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	overridesPath = filepath.Join(dir, "route-overrides.json")
	t.Setenv("AGENTCTL_ROUTE_OVERRIDES", overridesPath)

	fakeCodex := filepath.Join(dir, "codex")
	fakeClaude := filepath.Join(dir, "claude")
	fakeDevin := filepath.Join(dir, "devin")
	for _, p := range []string{fakeCodex, fakeClaude, fakeDevin} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho ok\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Config{
		SchemaVersion:  config.SchemaVersion,
		DefaultProfile: "fleet",
		Profiles: map[string]config.Profile{
			"fleet": {
				Adapters: map[string]config.Adapter{
					"codex":  {Executable: fakeCodex},
					"claude": {Executable: fakeClaude},
					"devin":  {Executable: fakeDevin},
				},
				AgentPreferences: &config.AgentPreferences{
					Mode: "advisory",
					Preferred: []config.AgentPreference{
						{Agent: "codex", Model: "gpt-5.4", Effort: "high", Family: "gpt"},
						{Agent: "claude", Model: "claude-opus-4-6", Effort: "high", Family: "claude"},
						{Agent: "devin", Model: "swe-2-high", Family: "devin"},
					},
				},
				Route: &config.Route{
					ThisHost: "m1-mac-studio",
					Hosts:    map[string]string{"studio": "m1-mac-studio"},
				},
				Capacity: &config.Capacity{
					File:          factsPath,
					MaxAgeSeconds: 3600,
					Pools: map[string]config.CapacityPool{
						"implement": {
							Candidates: []config.CapacityCandidate{
								{Harness: "codex", Model: "gpt-5.4", Effort: "high", Account: "codex", Executable: fakeCodex},
								{Harness: "codex", Model: "gpt-5.4", Effort: "high", Account: "codex-2", Executable: fakeCodex},
								{Harness: "devin", Model: "swe-2-high", Account: "devin", Executable: fakeDevin},
							},
						},
						"ui": {
							Candidates: []config.CapacityCandidate{
								{Harness: "claude", Model: "claude-opus-4-6", Effort: "high", Account: "claude-1", Executable: fakeClaude},
								{Harness: "claude", Model: "claude-opus-4-6", Effort: "high", Account: "claude-2", Executable: fakeClaude},
							},
						},
						"review": {
							Candidates: []config.CapacityCandidate{
								{Harness: "codex", Model: "gpt-5.4", Effort: "high", Account: "codex", Executable: fakeCodex},
								{Harness: "codex", Model: "gpt-5.4", Effort: "high", Account: "codex-2", Executable: fakeCodex},
							},
						},
					},
				},
				RoutingPolicy: &config.RoutingPolicy{
					SchemaVersion: 1,
					Accounts: map[string]config.AccountPolicy{
						"devin": {RoutingMode: capacity.RoutingModeExplicitOnly, ReservedFor: []string{"ios", "grok-bot"}},
					},
					WorkTypes: map[string]config.WorkTypePolicy{
						"coding": {Pools: []string{"implement", "ui"}, QualityStrict: false, TaskLength: "long"},
						"review": {Pools: []string{"review"}, QualityStrict: true, TaskLength: "short"},
					},
					StatePools: map[string]config.StatePoolPolicy{
						"code_only":   {Priority: []string{"cloud", "worker_vm", "idle_mac", "local"}},
						"macos_xcode": {Priority: []string{"macos_xcode"}, Requires: []string{"macos", "xcode"}},
						"local_dirty": {Priority: []string{"local"}, Requires: []string{"local"}},
					},
					HostCapabilities: map[string][]string{
						"multica-worker-1": {"linux", "worker_vm", "code_only"},
						"m1-mac-studio":    {"macos", "xcode", "macos_xcode", "desktop-e2e"},
					},
				},
			},
		},
	}

	configPath = filepath.Join(dir, "config.json")
	if err := config.Save(configPath, cfg, true); err != nil {
		t.Fatal(err)
	}
	a = &app{now: func() time.Time { return now }}
	return configPath, overridesPath, a
}

func runRouteCLI(t *testing.T, a *app, configPath string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	a.stdout, a.stderr = &stdout, &stderr
	full := append([]string{"--config", configPath}, args...)
	code := a.run(context.Background(), full)
	return code, stdout.String(), stderr.String()
}

func TestRouteResolveCLIT3AndMulticaModes(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	factsJSON := `{
		"schema_version": 1,
		"generated_at": "2026-12-18T18:00:00Z",
		"accounts": [
			{"id": "devin", "windows": [{"name": "weekly", "used_ratio": 0.10, "resets_at": "2026-12-19T00:00:00Z"}]},
			{"id": "codex", "windows": [{"name": "weekly", "used_ratio": 0.39, "resets_at": "2026-12-22T23:00:00Z"}]},
			{"id": "codex-2", "windows": [{"name": "weekly", "used_ratio": 0.95, "resets_at": "2026-12-21T19:00:00Z"}], "reset_credits_available": 1.0, "reset_credits_next_expires_at": "2026-12-26T06:00:00Z"},
			{"id": "claude-1", "windows": [{"name": "weekly", "used_ratio": 0.24, "resets_at": "2026-12-23T21:00:00Z"}]},
			{"id": "claude-2", "windows": [{"name": "weekly", "used_ratio": 0.88, "resets_at": "2026-12-19T05:00:00Z"}]}
		]
	}`
	configPath, _, a := setupRouteTestEnv(t, now, factsJSON)

	// 1. CLI mode: code_only -> worker_vm (multica-worker-1), devin skipped.
	code, out, errOut := runRouteCLI(t, a, configPath, "route", "resolve", "--work", "coding", "--state", "code_only", "--mode", "cli", "--output", "json")
	if code != 0 {
		t.Fatalf("cli resolve failed (%d): stdout=%s stderr=%s", code, out, errOut)
	}
	var env struct {
		OK     bool                `json:"ok"`
		Result route.ResolveResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK {
		t.Fatalf("decode cli resolve: %v %s", err, out)
	}
	if env.Result.Placement != "worker_vm" || env.Result.Host != "multica-worker-1" || env.Result.Account == "devin" {
		t.Fatalf("unexpected cli resolve result: %+v", env.Result)
	}

	// 2. T3 mode: emits t3_provider_instance_id and keeps the short-task ceiling despite the credit.
	code, out, errOut = runRouteCLI(t, a, configPath, "route", "resolve", "--work", "review", "--mode", "t3", "--instances", "codex,codex_2", "--output", "json")
	if code != 0 {
		t.Fatalf("t3 resolve failed (%d): stdout=%s stderr=%s", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK {
		t.Fatalf("decode t3 resolve: %v %s", err, out)
	}
	if env.Result.Account != "codex-2" || env.Result.T3ProviderInstanceID != "codex_2" || env.Result.EffectiveCeiling != 0.98 || env.Result.BankedResetUnlocked {
		t.Fatalf("unexpected t3 resolve result: %+v", env.Result)
	}

	// 3. Multica mode: macos_xcode emits multica_requires=["macos","xcode"].
	code, out, errOut = runRouteCLI(t, a, configPath, "route", "resolve", "--work", "review", "--state", "macos_xcode", "--mode", "multica", "--output", "json")
	if code != 0 {
		t.Fatalf("multica resolve failed (%d): stdout=%s stderr=%s", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK {
		t.Fatalf("decode multica resolve: %v %s", err, out)
	}
	if env.Result.Placement != "macos_xcode" || strings.Join(env.Result.MulticaRequires, ",") != "macos,xcode" {
		t.Fatalf("unexpected multica resolve result: %+v", env.Result)
	}

	// 4. Text output smoke test + route status.
	code, textOut, errOut := runRouteCLI(t, a, configPath, "route", "resolve", "--work", "review", "--mode", "t3", "--output", "text")
	if code != 0 || !strings.Contains(textOut, "t3_provider_instance_id=codex_2") {
		t.Fatalf("text resolve failed (%d): stdout=%s stderr=%s", code, textOut, errOut)
	}
	code, statusOut, errOut := runRouteCLI(t, a, configPath, "route", "status", "--output", "json")
	if code != 0 || !strings.Contains(statusOut, `"routing_policy_configured":true`) ||
		!strings.Contains(statusOut, `"reset_credits_available":1`) ||
		!strings.Contains(statusOut, `"reset_credits_next_expires_at":"2026-12-26T06:00:00Z"`) ||
		strings.Contains(statusOut, `"banked_reset_unlocked":true`) {
		t.Fatalf("route status failed (%d): stdout=%s stderr=%s", code, statusOut, errOut)
	}
}

func TestRouteResolveT3Fanout(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	const facts = `{"schema_version":1,"generated_at":"2026-12-22T18:00:00Z","accounts":[
		{"id":"codex","windows":[{"name":"weekly","used_ratio":0.3,"resets_at":"2026-12-24T18:00:00Z"}]},
		{"id":"claude-1","windows":[{"name":"weekly","used_ratio":0.99,"resets_at":"2026-12-25T18:00:00Z"}]}
	]}`
	configPath, _, a := setupRouteTestEnv(t, now, facts)
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["fleet"]
	profile.Route.ThisHost = "m5-mbp"
	profile.Route.Hosts = map[string]string{"studio": "m1-mac-studio", "air": "m4-air"}
	pool := profile.Capacity.Pools["implement"]
	cloud := pool.Candidates[0]
	cloud.Harness = "codex-cloud"
	profile.Capacity.Pools["cloud-codex"] = config.CapacityPool{Candidates: []config.CapacityCandidate{cloud}}
	coding := profile.RoutingPolicy.WorkTypes["coding"]
	coding.CloudPools = []string{"cloud-codex"}
	profile.RoutingPolicy.WorkTypes["coding"] = coding
	cfg.Profiles["fleet"] = profile
	if err := config.Save(configPath, cfg, true); err != nil {
		t.Fatal(err)
	}
	resolve := func(args ...string) (int, string, route.ResolveResult) {
		t.Helper()
		code, out, errOut := runRouteCLI(t, a, configPath, append([]string{"route", "resolve"}, args...)...)
		var env struct{ Result route.ResolveResult }
		if code == 0 {
			if err := json.Unmarshal([]byte(out), &env); err != nil {
				t.Fatalf("decode: %v %s", err, out)
			}
		}
		return code, out + errOut, env.Result
	}
	for _, tc := range []struct {
		name, work, fanout, linked string
		placement, host, spill     string
		cloudUnavailable           bool
	}{
		{"no flags keeps this host", "coding", "", "", "local", "m5-mbp", "", false},
		{"least loaded linked host", "coding", "3", "studio=0.8,air=0.2", "linked_t3", "m4-air", "", false},
		{"declared order without loads", "coding", "", "studio,air", "linked_t3", "m1-mac-studio", "", false},
		{"measured idle before unknown", "coding", "", "studio,air=0.9", "linked_t3", "m4-air", "", false},
		{"unknown before busy", "coding", "", "studio=1,air", "linked_t3", "m4-air", "", false},
		{"busy hosts spill", "coding", "1", "studio=1.0,air=2.5", "cloud", "", "linked_hosts_busy", false},
		{"wide fanout spills", "coding", "4", "studio=0.1", "cloud", "", "fanout_threshold", false},
		{"this host is never a linked host", "coding", "2", "m5-mbp=0.1", "cloud", "", "no_linked_hosts", false},
		{"no cloud pool keeps the least busy linked host", "review", "6", "studio=3,air=2", "linked_t3", "m4-air", "fanout_threshold", true},
		{"this host last", "review", "2", "", "local", "m5-mbp", "no_linked_hosts", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--work", tc.work, "--mode", "t3"}
			if tc.fanout != "" {
				args = append(args, "--fanout", tc.fanout)
			}
			if tc.linked != "" {
				args = append(args, "--linked-hosts", tc.linked)
			}
			code, text, got := resolve(args...)
			if code != 0 || got.Placement != tc.placement || got.Host != tc.host || got.SpillReason != tc.spill || got.CloudUnavailable != tc.cloudUnavailable {
				t.Fatalf("(%d) %s", code, text)
			}
			if wantInstance := tc.placement != "cloud"; (got.T3ProviderInstanceID != "") != wantInstance {
				t.Fatalf("instance = %q", got.T3ProviderInstanceID)
			}
			if tc.fanout == "" && tc.linked == "" && (strings.Contains(text, "fanout") || strings.Contains(text, "linked_hosts") || strings.Contains(text, "spill")) {
				t.Fatalf("default output changed: %s", text)
			}
		})
	}
	for _, args := range [][]string{
		{"--mode", "t3", "--fanout", "0"},
		{"--mode", "t3", "--fanout", "many"},
		{"--mode", "t3", "--linked-hosts", "typo-host"},
		{"--mode", "t3", "--linked-hosts", "studio=-1"},
		{"--mode", "t3", "--linked-hosts", "studio=NaN"},
		{"--mode", "t3", "--linked-hosts", "=0.5"},
		{"--mode", "cli", "--fanout", "2"},
		{"--mode", "t3", "--state", "macos_xcode", "--fanout", "2"},
		{"--mode", "t3", "--host", "studio", "--fanout", "2"},
	} {
		if code, text, _ := resolve(append([]string{"--work", "coding"}, args...)...); code == 0 {
			t.Errorf("accepted %v: %s", args, text)
		}
	}
	if _, text, _ := resolve("--work", "coding", "--mode", "t3", "--linked-hosts", "typo-host"); !strings.Contains(text, "typo-host") {
		t.Errorf("unknown host is not named: %s", text)
	}
	// Host overrides apply: exclude removes a host, pin beats a wide fan-out.
	for _, step := range []struct{ flag, target, fanout, host string }{
		{"--exclude", "m4-air", "2", "m1-mac-studio"},
		{"--pin", "m1-mac-studio", "8", "m1-mac-studio"},
	} {
		if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", step.flag, step.target, "--expires", "1h", "--reason", "test"); code != 0 {
			t.Fatalf("override: %s %s", out, errOut)
		}
		code, text, got := resolve("--work", "coding", "--mode", "t3", "--fanout", step.fanout, "--linked-hosts", "studio=0.9,air=0.1")
		if code != 0 || got.Placement != "linked_t3" || got.Host != step.host {
			t.Fatalf("%s: %s", step.flag, text)
		}
	}
	// Host overrides also apply to thisHost: pinning thisHost beats cloud spill,
	// and excluding thisHost refuses local fallback when no linked/cloud host is usable.
	if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "clear", "--all"); code != 0 {
		t.Fatalf("override clear: %s %s", out, errOut)
	}
	if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", "--pin", "m5-mbp", "--expires", "1h", "--reason", "test pin local"); code != 0 {
		t.Fatalf("override pin local: %s %s", out, errOut)
	}
	if code, text, got := resolve("--work", "coding", "--mode", "t3", "--fanout", "8", "--linked-hosts", "studio=0.1"); code != 0 || got.Placement != "local" || got.Host != "m5-mbp" || got.SpillReason != "" {
		t.Fatalf("pin thisHost failed: (%d) %s", code, text)
	}
	if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "clear", "--all"); code != 0 {
		t.Fatalf("override clear: %s %s", out, errOut)
	}
	if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", "--exclude", "m5-mbp", "--expires", "1h", "--reason", "test exclude local"); code != 0 {
		t.Fatalf("override exclude local: %s %s", out, errOut)
	}
	if code, text, _ := resolve("--work", "review", "--mode", "t3", "--fanout", "2"); code == 0 || !strings.Contains(text, "m5-mbp") {
		t.Fatalf("exclude thisHost should fail closed when no linked/cloud host is available: (%d) %s", code, text)
	}

	override := func(args ...string) {
		t.Helper()
		if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "clear", "--all"); code != 0 {
			t.Fatalf("override clear: %s %s", out, errOut)
		}
		for i := 0; i+1 < len(args); i += 2 {
			if code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", args[i], args[i+1], "--expires", "1h", "--reason", "test"); code != 0 {
				t.Fatalf("override %v: %s %s", args, out, errOut)
			}
		}
	}
	save := func() {
		t.Helper()
		cfg.Profiles["fleet"] = profile
		if err := config.Save(configPath, cfg, true); err != nil {
			t.Fatal(err)
		}
	}
	// A linked pin comes before a local pin.
	override("--pin", "m5-mbp", "--pin", "m1-mac-studio")
	if code, text, got := resolve("--work", "coding", "--mode", "t3", "--fanout", "8", "--linked-hosts", "studio=0.1"); code != 0 || got.Placement != "linked_t3" || got.Host != "m1-mac-studio" {
		t.Fatalf("both hosts pinned: (%d) %s", code, text)
	}
	// An account pin does not borrow another work type's cloud pool.
	override("--pin", "codex")
	if code, text, got := resolve("--work", "review", "--mode", "t3", "--fanout", "4", "--linked-hosts", "studio=0.1"); code != 0 || got.Placement != "linked_t3" || !got.CloudUnavailable {
		t.Fatalf("spill without cloud pools: (%d) %s", code, text)
	}
	// Cloud-only work goes to cloud past an idle linked host, but not past a host pin.
	override()
	profile.RoutingPolicy.WorkTypes["cloud_only"] = config.WorkTypePolicy{CloudPools: []string{"cloud-codex"}}
	save()
	if code, text, got := resolve("--work", "cloud_only", "--mode", "t3", "--fanout", "2", "--linked-hosts", "studio=0.2"); code != 0 || got.Placement != "cloud" || got.Host != "" || got.SpillReason != "no_t3_candidates" {
		t.Fatalf("cloud-only work: (%d) %s", code, text)
	}
	override("--pin", "m1-mac-studio")
	if code, text, _ := resolve("--work", "cloud_only", "--mode", "t3", "--fanout", "2", "--linked-hosts", "studio=0.2"); code == 0 {
		t.Fatalf("cloud-only work ignored a host pin: %s", text)
	}
	// Linked hosts must have the capabilities the state requires.
	override()
	codeOnly := profile.RoutingPolicy.StatePools["code_only"]
	codeOnly.Requires = []string{"linux"}
	profile.RoutingPolicy.StatePools["code_only"] = codeOnly
	save()
	if code, text, got := resolve("--work", "coding", "--mode", "t3", "--linked-hosts", "studio=0.1,multica-worker-1=0.4"); code != 0 || got.Placement != "linked_t3" || got.Host != "multica-worker-1" {
		t.Fatalf("required capabilities: (%d) %s", code, text)
	}
	// So must this host: neither a pin nor the last fallback may place work on it.
	profile.RoutingPolicy.HostCapabilities["m5-mbp"] = []string{"macos"}
	save()
	if code, text, _ := resolve("--work", "review", "--mode", "t3", "--linked-hosts", "studio=0.1"); code == 0 || !strings.Contains(text, "lacks required capabilities") {
		t.Fatalf("fallback to an incapable local host: (%d) %s", code, text)
	}
	override("--pin", "m5-mbp")
	if code, text, got := resolve("--work", "coding", "--mode", "t3", "--linked-hosts", "multica-worker-1=0.4"); code != 0 || got.Placement != "linked_t3" || got.Host != "multica-worker-1" {
		t.Fatalf("pin of an incapable local host: (%d) %s", code, text)
	}
	delete(profile.RoutingPolicy.HostCapabilities, "m5-mbp")
	codeOnly.Requires = nil
	profile.RoutingPolicy.StatePools["code_only"] = codeOnly
	// Without route.this_host, overrides apply to the "local" host.
	profile.Route.ThisHost = ""
	save()
	override("--pin", "local")
	if code, text, got := resolve("--work", "coding", "--mode", "t3", "--fanout", "4"); code != 0 || got.Placement != "local" || got.Host != "local" || got.SpillReason != "" {
		t.Fatalf("pin local without this_host: (%d) %s", code, text)
	}
	override("--exclude", "local")
	if code, text, _ := resolve("--work", "review", "--mode", "t3", "--fanout", "2"); code == 0 || !strings.Contains(text, `local host`) {
		t.Fatalf("exclude local without this_host: (%d) %s", code, text)
	}
}

func TestRouteOverrideCLILifecycleAndDelegateWorkSelector(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	factsJSON := `{
		"schema_version": 1,
		"generated_at": "2026-12-18T18:00:00Z",
		"accounts": [
			{"id": "devin", "windows": [{"name": "weekly", "used_ratio": 0.10, "resets_at": "2026-12-19T00:00:00Z"}]},
			{"id": "codex", "windows": [{"name": "weekly", "used_ratio": 0.30, "resets_at": "2026-12-21T23:00:00Z"}]},
			{"id": "codex-2", "windows": [{"name": "weekly", "used_ratio": 0.90, "resets_at": "2026-12-21T19:00:00Z"}], "reset_credits_available": 1.0, "reset_credits_next_expires_at": "2026-12-26T06:00:00Z"},
			{"id": "claude-1", "windows": [{"name": "weekly", "used_ratio": 0.20, "resets_at": "2026-12-23T21:00:00Z"}]}
		]
	}`
	configPath, _, a := setupRouteTestEnv(t, now, factsJSON)

	// Set a pin override targeting claude-1 with --until-reset claude-1 and --reason.
	code, out, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", "--pin", "claude-1", "--work", "coding", "--until-reset", "claude-1", "--reason", "test pin")
	if code != 0 {
		t.Fatalf("override set failed (%d): stdout=%s stderr=%s", code, out, errOut)
	}
	var setEnv struct {
		OK     bool `json:"ok"`
		Result struct {
			Override route.RouteOverride `json:"override"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &setEnv); err != nil || !setEnv.OK || setEnv.Result.Override.ID == "" {
		t.Fatalf("decode override set: %v %s", err, out)
	}
	ovID := setEnv.Result.Override.ID

	// List shows the active override.
	code, listOut, errOut := runRouteCLI(t, a, configPath, "route", "override", "list")
	if code != 0 || !strings.Contains(listOut, ovID) {
		t.Fatalf("override list failed (%d): stdout=%s stderr=%s", code, listOut, errOut)
	}

	// delegate --plan with CLI --work coding --state local_dirty resolves to ui / claude-1 via the active pin override!
	dir := testutil.TempDir(t)
	promptPath := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte("Fix the bug"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, delOut, delErr := runRouteCLI(t, a, configPath,
		"delegate",
		"--cwd", dir,
		"--work", "coding",
		"--state", "local_dirty",
		"--request-json", `{"schema_version":1,"request_key":"rk-work-1","selector":{}}`,
		"--prompt-file", promptPath,
		"--plan",
	)
	if code != 0 {
		t.Fatalf("delegate --work --plan failed (%d): stdout=%s stderr=%s", code, delOut, delErr)
	}
	if !strings.Contains(delOut, `"pool":"ui"`) || !strings.Contains(delOut, `"account":"claude-1"`) {
		t.Fatalf("expected delegate --work to resolve ui/claude-1 via pin override, got: %s", delOut)
	}

	// Clear the override and verify list is empty.
	code, _, errOut = runRouteCLI(t, a, configPath, "route", "override", "clear", ovID)
	if code != 0 {
		t.Fatalf("override clear failed (%d): stderr=%s", code, errOut)
	}
	code, listOut, _ = runRouteCLI(t, a, configPath, "route", "override", "list")
	if code != 0 || strings.Contains(listOut, ovID) {
		t.Fatalf("expected override cleared, got: %s", listOut)
	}

	// Set a drain override with --until-reset-consumed and an exclude override with --expires, then clear --all.
	code, drainOut, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", "--drain", "codex-2", "--ceiling", "0.99", "--until-reset-consumed", "codex-2", "--reason", "burn credit")
	if code != 0 || !strings.Contains(drainOut, `"initial_reset_credits":1`) {
		t.Fatalf("override set drain failed (%d): stdout=%s stderr=%s", code, drainOut, errOut)
	}
	code, exclOut, errOut := runRouteCLI(t, a, configPath, "route", "override", "set", "--exclude", "multica-worker-1", "--expires", "2d", "--reason", "maint")
	if code != 0 || !strings.Contains(exclOut, `"action":"exclude"`) {
		t.Fatalf("override set exclude failed (%d): stdout=%s stderr=%s", code, exclOut, errOut)
	}
	code, clearAllOut, errOut := runRouteCLI(t, a, configPath, "route", "override", "clear", "--all")
	if code != 0 || !strings.Contains(clearAllOut, `"removed":2`) {
		t.Fatalf("override clear --all failed (%d): stdout=%s stderr=%s", code, clearAllOut, errOut)
	}

	// Also verify selector.work directly in request JSON (without CLI --work flag) works!
	code, delOut2, delErr2 := runRouteCLI(t, a, configPath,
		"delegate",
		"--cwd", dir,
		"--request-json", `{"schema_version":1,"request_key":"rk-work-2","selector":{"work":"review","state":"local_dirty"}}`,
		"--prompt-file", promptPath,
		"--plan",
	)
	if code != 0 {
		t.Fatalf("delegate selector.work --plan failed (%d): stdout=%s stderr=%s", code, delOut2, delErr2)
	}
	if !strings.Contains(delOut2, `"pool":"review"`) || !strings.Contains(delOut2, `"account":"codex-2"`) {
		t.Fatalf("expected delegate selector.work=review to pick review/codex-2, got: %s", delOut2)
	}
}

func TestRouteOverridePresetsAndStatus(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	const facts = `{"schema_version":1,"generated_at":"2026-12-18T18:00:00Z","accounts":[
		{"id":"codex-2","reset_credits_available":1,"windows":[{"name":"weekly","used_ratio":0.2,"resets_at":"2026-12-20T18:00:00Z"}]},
		{"id":"codex","windows":[{"name":"weekly","used_ratio":0.5,"resets_at":"2026-12-20T18:00:00Z"}]}
	]}`
	for _, tc := range []struct {
		name, preset, action string
		args                 []string
		reserve, ceiling     float64
	}{
		{"credit", "burn-credit", "drain", nil, 0, 1},
		{"protect", "protect", "reserve", nil, .10, .75},
		{"custom", "protect", "reserve", []string{"--reserve-per-day", "0.15"}, .15, .65},
		{"sprint", "sprint", "reserve", nil, 0, .98},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, path, a := setupRouteTestEnv(t, now, facts)
			args := append([]string{"route", "override", "set", "--preset", tc.preset, "codex-2"}, tc.args...)
			if code, out, stderr := runRouteCLI(t, a, cfg, args...); code != 0 {
				t.Fatalf("set: %s %s", out, stderr)
			}
			overrides, err := route.LoadOverrides(path)
			if err != nil || len(overrides) != 1 {
				t.Fatalf("load: %+v %v", overrides, err)
			}
			ov := overrides[0]
			if ov.Action != tc.action || ov.Target != "codex-2" || ov.ReservePerDay == nil || *ov.ReservePerDay != tc.reserve {
				t.Fatalf("override: %+v", ov)
			}
			if tc.preset == "burn-credit" {
				if ov.UntilResetConsumedAccount != "codex-2" || ov.InitialResetCredits == nil || *ov.InitialResetCredits != 1 {
					t.Fatalf("credit snapshot: %+v", ov)
				}
			} else if ov.UntilResetAccount != "codex-2" || ov.UntilResetAt == nil || !ov.UntilResetAt.Equal(now.Add(48*time.Hour)) {
				t.Fatalf("reset snapshot: %+v", ov)
			}
			code, out, stderr := runRouteCLI(t, a, cfg, "route", "status")
			var status struct {
				Result struct {
					Accounts []struct {
						Reserve *float64 `json:"reserve_per_day"`
						Hours   float64  `json:"hours_to_reset"`
						Ceiling float64  `json:"long_ceiling"`
					}
				}
			}
			if code != 0 || json.Unmarshal([]byte(out), &status) != nil || len(status.Result.Accounts) != 2 {
				t.Fatalf("status: %s %s", out, stderr)
			}
			acct := status.Result.Accounts[0]
			if acct.Reserve == nil || *acct.Reserve != tc.reserve || acct.Hours != 48 || acct.Ceiling != tc.ceiling {
				t.Fatalf("status: %s", out)
			}
			if tc.name == "protect" {
				code, out, stderr = runRouteCLI(t, a, cfg, "route", "status", "--output", "text")
				if code != 0 || !strings.Contains(out, "reserve_per_day=0.1") || !strings.Contains(out, "hours_to_reset=48") || !strings.Contains(out, "long_ceiling=0.75") {
					t.Fatalf("text: %s %s", out, stderr)
				}
			}
		})
	}
	cfg, path, a := setupRouteTestEnv(t, now, facts)
	args := []string{"route", "override", "set", "--preset", "burn-credit", "codex"}
	if code, out, stderr := runRouteCLI(t, a, cfg, args...); code == 0 || !strings.Contains(out+stderr, "reset_credits_available") {
		t.Fatalf("missing credit: %s %s", out, stderr)
	}
	if code, out, stderr := runRouteCLI(t, a, cfg, append(args, "--expires", "2h")...); code != 0 {
		t.Fatalf("explicit stop: %s %s", out, stderr)
	}
	all, err := route.LoadOverrides(path)
	if err != nil || len(all) != 1 || all[0].UntilResetConsumedAccount != "" || all[0].ExpiresAt == nil || !all[0].ExpiresAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("explicit expiry: %+v %v", all, err)
	}
}

func TestRouteOverrideBurnCreditTargetsOnlyNamedAccountInDelegatePool(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	const facts = `{"schema_version":1,"generated_at":"2026-12-18T18:00:00Z","accounts":[
		{"id":"codex","reset_credits_available":1,"windows":[{"name":"weekly","used_ratio":0.5,"resets_at":"2026-12-20T18:00:00Z"}]},
		{"id":"codex-2","windows":[{"name":"weekly","used_ratio":0.1,"resets_at":"2026-12-19T18:00:00Z"}]}
	]}`
	cfgPath, _, a := setupRouteTestEnv(t, now, facts)
	if code, out, stderr := runRouteCLI(t, a, cfgPath, "route", "override", "set", "--preset", "burn-credit", "codex"); code != 0 {
		t.Fatalf("set: %s %s", out, stderr)
	}
	code, out, stderr := runRouteCLI(t, a, cfgPath, "route", "status")
	if code != 0 || strings.Count(out, `"long_ceiling":1`) != 1 || !strings.Contains(out, `"long_ceiling":0.95`) {
		t.Fatalf("status: %s %s", out, stderr)
	}
	code, out, stderr = runRouteCLI(t, a, cfgPath, "route", "resolve", "--work", "review", "--state", "local_dirty")
	var resolved struct{ Result route.ResolveResult }
	if code != 0 || json.Unmarshal([]byte(out), &resolved) != nil || resolved.Result.Account != "codex" {
		t.Fatalf("resolve: %s %s", out, stderr)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	sel, problem := a.selectDelegatePool(context.Background(), common{journalPath: filepath.Join(testutil.TempDir(t), "journal.db")}, cfg.Profiles["fleet"], delegation.Selector{Pool: "review", Work: "review", State: "local_dirty"}, cloudEnvironmentRequest{})
	if problem != nil || sel.capacity == nil || sel.capacity.Account != "codex" {
		t.Fatalf("delegate: %+v %v", sel.capacity, problem)
	}
}

func TestPlacementLaunchWarning(t *testing.T) {
	cfg, _, a := setupRouteTestEnv(t, time.Now().UTC(), "")
	code, out, errOut := runRouteCLI(t, a, cfg, "--journal", filepath.Dir(cfg), "route", "resolve", "--work", "coding", "--output", "json")
	if code != 0 || !strings.Contains(out, "capacity_recent_launches_unread") {
		t.Fatalf("code=%d out=%s err=%s", code, out, errOut)
	}
}
