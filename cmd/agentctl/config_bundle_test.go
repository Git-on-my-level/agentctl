package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func cliBundle(t *testing.T) string {
	t.Helper()
	path := filepath.Join(testutil.TempDir(t), "bundle.json")
	document := `{"schema_version":1,"default_profile":"private","profiles":{"private":{"adapters":{"codex":{"executable":"/bin/echo"}},"agent_preferences":{"mode":"advisory","preferred":[{"agent":"cursor","model":"composer-2.5","speed":"regular","use_for":"default"}],"notes":["Never select fast variants."]}}}}`
	if err := os.WriteFile(path, []byte(document), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigBundlePlanIsExplicitReadOnlyAndReportsDigest(t *testing.T) {
	bundle := cliBundle(t)
	base := filepath.Join(testutil.TempDir(t), "missing-config.json")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	args := []string{"--config", base, "--config-bundle", bundle, "config", "bundle", "plan"}
	if code := a.run(context.Background(), args); code != 0 {
		t.Fatalf("plan exit=%d output=%s", code, stdout.String())
	}
	var document struct {
		Result struct {
			Valid      bool `json:"valid"`
			Mutates    bool `json:"mutates"`
			Provenance struct {
				SHA256 string `json:"sha256"`
			} `json:"provenance"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if !document.Result.Valid || document.Result.Mutates || document.Result.Provenance.SHA256 == "" {
		t.Fatalf("unexpected plan: %s", stdout.String())
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Fatalf("plan created base config: %v", err)
	}
}

func TestConfigShowAndDoctorExposeBundleComposition(t *testing.T) {
	bundle := cliBundle(t)
	base := filepath.Join(testutil.TempDir(t), "missing-config.json")
	for _, command := range [][]string{{"config", "show"}, {"config", "doctor"}, {"doctor", "--static", "--verbose"}} {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		args := append([]string{"--config", base, "--config-bundle", bundle, "--profile", "private"}, command...)
		if code := a.run(context.Background(), args); code != 0 {
			t.Fatalf("%v exit=%d output=%s", command, code, stdout.String())
		}
		if !strings.Contains(stdout.String(), `"sha256"`) || !strings.Contains(stdout.String(), `"explicit_additive_bundle"`) {
			t.Fatalf("%v omitted bundle provenance/composition: %s", command, stdout.String())
		}
		if !strings.Contains(stdout.String(), `"agent_preferences"`) || !strings.Contains(stdout.String(), `"composer-2.5"`) {
			t.Fatalf("%v omitted advisory agent preferences: %s", command, stdout.String())
		}
	}
}

func TestConfigBundleIsNeverImplicitlyDiscovered(t *testing.T) {
	bundle := cliBundle(t)
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	base := filepath.Join(testutil.TempDir(t), "missing-config.json")
	a.getenv = func(name string) string {
		if name == "AGENTCTL_CONFIG_BUNDLE" {
			return bundle
		}
		return ""
	}
	if code := a.run(context.Background(), []string{"--config", base, "config", "show"}); code == 0 || !strings.Contains(stdout.String(), `"code":"not_found"`) {
		t.Fatalf("implicit bundle discovery occurred: exit=%d output=%s", code, stdout.String())
	}
}

func TestConfigBundleValidateReportsStaticRecipeCompatibilityWithoutProbes(t *testing.T) {
	root := testutil.TempDir(t)
	marker := filepath.Join(root, "probe-ran")
	executable := filepath.Join(root, "native")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "bundle.json")
	document := config.Bundle{SchemaVersion: config.SchemaVersion, DefaultProfile: "native", Profiles: map[string]config.BundleProfile{"native": {
		Adapters:         map[string]config.BundleAdapter{"claude-code": {Executable: executable}},
		Multica:          &config.Multica{Executable: filepath.Join(root, "absent-multica"), Profile: "p", WorkspaceID: "w", ServerURL: "https://server", AppURL: "https://app"},
		AgentPreferences: &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "claude-code", Model: "opus[1m]", Speed: "regular"}, {Agent: "devin", Model: "fusion-next-model", Speed: "regular"}}},
	}}}
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, body, 0o644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "absent-config.json")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"--config", base, "--config-bundle", bundle, "config", "bundle", "validate"}); code != 0 {
		t.Fatalf("validate exit=%d: %s", code, stdout.String())
	}
	var envelope struct {
		Result struct {
			Valid         bool                                 `json:"valid"`
			SyntaxValid   bool                                 `json:"syntax_valid"`
			LaunchRecipes map[string]config.LaunchRecipeReport `json:"launch_recipes"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	report := envelope.Result.LaunchRecipes["native"]
	if !envelope.Result.Valid || !envelope.Result.SyntaxValid || report.Compatible || report.Checks[0].DiagnosticCode != "speed_unavailable" || !report.Checks[1].Compatible {
		t.Fatalf("compatibility conflated with syntax: %s", stdout.String())
	}
	stdout.Reset()
	if code := a.run(context.Background(), []string{"--output", "text", "--config", base, "--config-bundle", bundle, "config", "bundle", "validate"}); code != 0 || !strings.Contains(stdout.String(), "compatible=false") || !strings.Contains(stdout.String(), "speed_unavailable") {
		t.Fatalf("text diagnostic missing: exit=%d %s", code, stdout.String())
	}
	stdout.Reset()
	if code := a.run(context.Background(), []string{"--config", base, "--config-bundle", bundle, "config", "doctor"}); code != 6 || !strings.Contains(stdout.String(), `"report"`) || !strings.Contains(stdout.String(), `"launch_recipes"`) || !strings.Contains(stdout.String(), `"speed_unavailable"`) {
		t.Fatalf("failed provenance lost static report: exit=%d %s", code, stdout.String())
	}
	for _, path := range []string{marker, base} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("read-only config command created %s: %v", path, err)
		}
	}
}

func TestConfigSetProfilePreservesReviewedAgentPreferences(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "config.json")
	preferences := &config.AgentPreferences{Mode: "advisory", Preferred: []config.AgentPreference{{Agent: "cursor", Model: "composer-2.5", Speed: "regular"}}, Notes: []string{"Never fast."}}
	cfg := config.Config{SchemaVersion: config.SchemaVersion, DefaultProfile: "fleet", Profiles: map[string]config.Profile{"fleet": {Adapters: map[string]config.Adapter{"cursor": {Executable: "/old/cursor"}}, AgentPreferences: preferences, Delegation: &config.DelegationPolicy{CursorWorkspaceTrust: true}}}}
	if err := config.Save(path, cfg, false); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"--config", path, "config", "set-profile", "--name", "fleet", "--adapter", "cursor=/new/cursor", "--replace"}); code != 0 {
		t.Fatalf("set-profile exit=%d output=%s", code, stdout.String())
	}
	updated, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	profile := updated.Profiles["fleet"]
	if profile.Adapters["cursor"].Executable != "/new/cursor" || profile.AgentPreferences == nil || profile.AgentPreferences.Preferred[0].Model != "composer-2.5" || profile.Delegation == nil || !profile.Delegation.CursorWorkspaceTrust {
		t.Fatalf("set-profile did not preserve preferences: %#v", profile)
	}
	stdout.Reset()
	if code := a.run(context.Background(), []string{"--config", path, "config", "set-profile", "--name", "fleet", "--adapter", "cursor=/new/cursor"}); code != 0 {
		t.Fatalf("idempotent set-profile exit=%d output=%s", code, stdout.String())
	}
}

func TestConfigSourceInitPlanIsNetworkFreeAndReadOnly(t *testing.T) {
	root := testutil.TempDir(t)
	configPath := filepath.Join(root, "runtime", "config.json")
	checkoutPath := filepath.Join(root, "checkout")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	code := a.run(context.Background(), []string{"--config", configPath, "config", "source", "init", "--remote", "git@github.com:example/private-config.git", "--checkout", checkoutPath, "--plan"})
	if code != 0 {
		t.Fatalf("source plan exit=%d output=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), `"plan_invocation_side_effects":{"network_access":false,"mutates":false}`) || !strings.Contains(stdout.String(), `"apply_invocation_side_effects":{"network_access":true,"mutates":true}`) || !strings.Contains(stdout.String(), `"remote_validated":false`) {
		t.Fatalf("source plan omitted safety contract: %s", stdout.String())
	}
	if _, err := os.Stat(filepath.Dir(configPath)); !os.IsNotExist(err) {
		t.Fatalf("source plan created config parent: %v", err)
	}
	if _, err := os.Stat(checkoutPath); !os.IsNotExist(err) {
		t.Fatalf("source plan created checkout: %v", err)
	}
}

func TestConfigSourceStatusIsExplicitlyUnconfigured(t *testing.T) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	configPath := filepath.Join(testutil.TempDir(t), "missing", "config.json")
	if code := a.run(context.Background(), []string{"--config", configPath, "config", "source", "status"}); code != 0 {
		t.Fatalf("status exit=%d output=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), `"configured":false`) || !strings.Contains(stdout.String(), `"in_sync":true`) {
		t.Fatalf("unexpected source status: %s", stdout.String())
	}
}

func TestConfigErrorsExposeSafeActionableReason(t *testing.T) {
	problem := mapConfigError("initialize config source", fmt.Errorf("%w: existing live config conflicts with Git bundle", config.ErrConflict))
	if problem.Code != output.CodeConflict || problem.Details["reason"] != "agentctl config conflict: existing live config conflicts with Git bundle" {
		t.Fatalf("unexpected mapped config error: %#v", problem)
	}
}

func TestSourceRestorePlanDistinguishesLiveDriftFromCheckoutDrift(t *testing.T) {
	tests := []struct {
		name       string
		status     config.SourceStatus
		want       bool
		wantBlocks int
	}{
		{name: "unconfigured", status: config.SourceStatus{}, want: false},
		{name: "live only", status: config.SourceStatus{Configured: true, Drift: []string{"live_config"}}, want: true},
		{name: "checkout only", status: config.SourceStatus{Configured: true, Drift: []string{"checkout_dirty"}}, wantBlocks: 1},
		{name: "live and checkout", status: config.SourceStatus{Configured: true, Drift: []string{"live_config", "checkout_revision"}}, wantBlocks: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, blockers := sourceRestorePlan(test.status)
			if got != test.want || len(blockers) != test.wantBlocks {
				t.Fatalf("would_restore=%v blockers=%v", got, blockers)
			}
		})
	}
}

func TestConfigSourceLegacyHostLocalRecoveryThroughCLI(t *testing.T) {
	root := testutil.TempDir(t)
	author := filepath.Join(root, "author")
	if err := os.Mkdir(author, 0o700); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, author, "init", "--quiet", "-b", "main")
	data, err := os.ReadFile(cliBundle(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(author, "config-bundle.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, author, "add", ".")
	gitFixtureCommand(t, author, "-c", "user.name=Agentctl Test", "-c", "user.email=agentctl@example.test", "commit", "--quiet", "-m", "fixture")
	configPath := filepath.Join(root, "runtime", "config.json")
	if _, err := config.InitSource(context.Background(), configPath, config.SourceSpec{Remote: author, CheckoutPath: filepath.Join(root, "managed")}, time.Now()); err != nil {
		t.Fatal(err)
	}
	statePath, _ := config.SourceStatePath(configPath)
	state, err := config.LoadSourceState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	live, _ := os.ReadFile(configPath)
	state.SchemaVersion = 1
	state.LiveSHA256 = fmt.Sprintf("%x", sha256.Sum256(live))
	if err := config.SaveSourceState(statePath, state, true); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	cfg.Journal = &config.Journal{Retention: &config.JournalRetention{Enabled: &off}}
	cfg.Bootstrap = &config.Bootstrap{InstructionPointers: "off"}
	if err := config.Save(configPath, cfg, true); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"config", "doctor"}, {"config", "source", "update"}, {"config", "doctor"}} {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		if code := a.run(context.Background(), append([]string{"--config", configPath}, command...)); code != 0 {
			t.Fatalf("%v exit=%d stdout=%s stderr=%s", command, code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), `"valid":false`) || !strings.Contains(stdout.String(), `"in_sync":true`) {
			t.Fatalf("%v unhealthy: %s", command, stdout.String())
		}
	}
	got, err := config.Load(configPath)
	if err != nil || got.Journal == nil || got.Journal.Retention.Enabled == nil || *got.Journal.Retention.Enabled || got.Bootstrap.InstructionPointers != "off" {
		t.Fatalf("CLI recovery lost host-local policy: %#v err=%v", got, err)
	}
}
