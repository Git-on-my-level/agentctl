package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestHostLoadCapabilityTierAndKeepLocal(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cfgPath, _, a := setupRouteTestEnv(t, now, `{}`)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Profiles["fleet"]
	profile.Route.Hosts["other"] = "remote-mac"
	caps := profile.RoutingPolicy.HostCapabilities
	caps["remote-mac"] = []string{"macos", "xcode", "macos_xcode"}
	dir := testutil.TempDir(t)
	runGit(t, dir, "init", "--quiet")
	writeFanoutTestFile(t, dir, "task.md", "untracked task", 0600)
	a.inlineErrors = true
	a.load5 = saturatedLoad
	plan := func(host string, keep bool, want string) {
		t.Helper()
		if err := config.Save(cfgPath, cfg, true); err != nil {
			t.Fatal(err)
		}
		selector := map[string]string{"work": "coding", "state": "macos_xcode"}
		if host != "" {
			selector["host"] = host
		}
		request, err := json.Marshal(map[string]any{"schema_version": 1, "selector": selector, "request_key": "tier-check"})
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"delegate", "--plan", "--cwd", dir, "--prompt-file", "task.md", "--request-json", string(request)}
		if keep {
			args = append(args, "--keep-local", "local build")
		}
		code, out, stderr := runRouteCLI(t, a, cfgPath, args...)
		if (code == 0) != (want == "m1-mac-studio") || !strings.Contains(out+stderr, want) {
			t.Errorf("host=%q keep=%v want=%s exit=%d %.650s %s", host, keep, want, code, out, stderr)
		}
	}
	// Both placements are called macos_xcode. Only the second leaves this checkout.
	plan("", false, "m1-mac-studio")
	caps["m1-mac-studio"] = []string{"macos"}
	plan("", false, "load_checkout_not_clean")
	for _, alias := range []string{"", "local", "studio", "m1-mac-studio"} {
		plan(alias, true, "does not satisfy required capabilities")
	}
	caps["m1-mac-studio"] = []string{"macos", "xcode", "macos_xcode"}
	plan("studio", true, "m1-mac-studio")
	for _, target := range []string{"m1-mac-studio", "studio", "local"} {
		code, out, stderr := runRouteCLI(t, a, cfgPath, "route", "override", "set", "--exclude", target, "--expires", "1d", "--reason", "maintenance")
		if code != 0 {
			t.Fatal(out + stderr)
		}
		for _, alias := range []string{"", "local", "studio", "m1-mac-studio"} {
			plan(alias, true, "excluded")
		}
		if code, out, stderr := runRouteCLI(t, a, cfgPath, "route", "override", "clear", "--all"); code != 0 {
			t.Fatal(out + stderr)
		}
	}
}

func TestHostLoadConfiguredCloudState(t *testing.T) {
	f, repo := loadFixture(t)
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	states := cfg.Profiles["test"].RoutingPolicy.StatePools
	for _, state := range []string{"cloud_only", "prod_ro"} {
		states[state] = config.StatePoolPolicy{Priority: []string{"cloud"}}
	}
	if err := config.Save(f.config, cfg, true); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		state, key string
		load       float64
		want       string
	}{
		{"cloud_only", "idle", 0, "codex-cloud"},
		{"cloud_only", "busy", saturatedLoad(), "codex-cloud"},
		{"prod_ro", "guard", 0, "load_state_requires_host"},
	} {
		a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
		a.load5 = func() float64 { return tc.load }
		a.stdin = strings.NewReader("cloud task")
		code, out, stderr := runRouteCLI(t, a, f.config, "--journal", f.journal, "delegate", "--cwd", repo, "--work", "coding", "--state", tc.state, "--request-json", `{"schema_version":1,"request_key":"`+tc.key+`","selector":{}}`, "--prompt-stdin", "--wait")
		if (code == 0) != (tc.want == "codex-cloud") || !strings.Contains(out+stderr, tc.want) {
			t.Errorf("%s exit=%d %.600s %s", tc.key, code, out, stderr)
		}
	}
	if count := strings.Count(string(mustRead(t, f.count)), "launch"); count != 2 {
		t.Fatalf("cloud launches %d", count)
	}
}

func TestHostLoadWithdrawsProviderWaiter(t *testing.T) {
	f, script := admissionFixture(t, true, "30s")
	ctx, stop := context.WithTimeout(t.Context(), 6*time.Second)
	defer stop()
	run := func(a *app, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		a.stdout = &out
		if code := a.run(ctx, append([]string{"--config", f.config, "--journal", f.journal}, args...)); code != 0 {
			t.Fatalf("exit %d %.600s", code, out.String())
		}
		return out.String()
	}
	helper := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	helper.load5 = saturatedLoad
	if result := run(helper, "admission", "acquire", "--bucket", "morph", "--holder", "initial", "--pid", strconv.Itoa(os.Getpid()), "--no-wait"); !strings.Contains(result, `"granted":true`) {
		t.Fatal(result)
	}
	args := []string{"--cwd", f.root, "--", script, "run", "--format", "json", "--model", "morph/morph-dsv41flash", "--", "task"}
	c := common{configPath: f.config, journalPath: f.journal}
	slots, err := helper.admissionStore(c)
	if err != nil {
		t.Fatal(err)
	}
	_, profile, problem := helper.resolveProfile(c)
	if problem != nil {
		t.Fatal(problem)
	}
	bucket := profile.Admission.Buckets["morph"]
	first := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	// Observe the actual FIFO ticket before raising load. On the next poll,
	// exercise the later keep-local call while the first is still host-blocked.
	raised, passed := false, false
	first.load5 = func() float64 {
		if passed {
			return 0
		}
		status, err := slots.Status(ctx, "morph", bucket)
		if err != nil {
			t.Fatal(err)
		}
		if !raised {
			if status.Queued[admission.Background] == 0 {
				return 0
			}
			raised = true
			return saturatedLoad()
		}
		if status.Queued[admission.Background] != 0 {
			t.Fatal("host wait retained the provider FIFO ticket")
		}
		journal, problem := first.openRead(c)
		if problem != nil {
			t.Fatal(problem)
		}
		rows, err := journal.ListExecutions(ctx, true)
		journal.Close()
		if err != nil || len(rows) != 1 || !rows[0].ProviderQueued() || rows[0].Admission.Position != 0 || rows[0].Admission.HostLoad == nil || rows[0].DeadlineAt != nil {
			t.Fatalf("host wait should be queued without a provider position: %d rows, %v", len(rows), err)
		}
		if result := run(helper, "admission", "release", "--bucket", "morph", "--holder", "initial"); !strings.Contains(result, `"released":true`) {
			t.Fatal(result)
		}
		assertProviderGrant(t, run(helper, append([]string{"run", "--keep-local", "urgent local check"}, args...)...))
		passed = true
		return 0
	}
	assertProviderGrant(t, run(first, append([]string{"run"}, args...)...))
	if !raised || !passed {
		t.Fatal("did not exercise host wait and re-entry")
	}
	if launches := string(mustRead(t, filepath.Join(f.root, "launches"))); strings.Count(launches, "launch") != 2 {
		t.Fatalf("launches %q", launches)
	}
}

func assertProviderGrant(t *testing.T, raw string) {
	t.Helper()
	var doc struct{ Result model.Execution }
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	meta := doc.Result.Admission
	if doc.Result.State != model.StateCompleted || meta == nil || meta.Phase != "granted" || meta.HostLoad != nil || meta.Warning != "" || meta.Priority != admission.Background || meta.Window != 1 {
		t.Fatalf("expected counted provider grant, state %s, admission %+v", doc.Result.State, meta)
	}
}

func TestHostLoadExplicitOnlyLocalPool(t *testing.T) {
	f, repo := loadFixture(t)
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles["test"]
	p.Route = &config.Route{ThisHost: "here", Hosts: map[string]string{"peer": "other"}}
	p.Capacity.Pools["restricted"] = config.CapacityPool{Candidates: []config.CapacityCandidate{{Account: "manual", Harness: "codex", Model: "fixture-model"}}}
	p.RoutingPolicy.WorkTypes["coding"] = config.WorkTypePolicy{Pools: []string{"restricted"}, CloudPools: []string{"cloud"}}
	p.RoutingPolicy.Accounts = map[string]config.AccountPolicy{"manual": {RoutingMode: "explicit_only"}}
	p.RoutingPolicy.HostCapabilities = map[string][]string{"other": {"worker_vm"}}
	cfg.Profiles["test"] = p
	plan := func(load float64, host string, wantCloud bool) {
		t.Helper()
		if err := config.Save(f.config, cfg, true); err != nil {
			t.Fatal(err)
		}
		a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
		a.load5 = func() float64 { return load }
		a.stdin = strings.NewReader("task")
		selector := map[string]string{"work": "coding"}
		if host != "" {
			selector["host"] = host
		}
		req, _ := json.Marshal(map[string]any{"schema_version": 1, "request_key": "pool-check", "selector": selector})
		code, out, stderr := runRouteCLI(t, a, f.config, "--journal", f.journal, "delegate", "--plan", "--cwd", repo, "--prompt-stdin", "--request-json", string(req))
		if (code == 0) != wantCloud || wantCloud && !strings.Contains(out, "codex-cloud") || !wantCloud && !strings.Contains(out+stderr, "explicit_only") {
			t.Errorf("host %q load %g exit %d %.500s %s", host, load, code, out, stderr)
		}
	}
	plan(0, "", false)
	plan(saturatedLoad(), "", true)
	plan(saturatedLoad(), "local", false)
	p.RoutingPolicy.StatePools["code_only"] = config.StatePoolPolicy{Priority: []string{"worker_vm", "cloud"}}
	plan(saturatedLoad(), "", false)
	p.RoutingPolicy.StatePools["code_only"] = config.StatePoolPolicy{Priority: []string{"local", "cloud"}}
	p.RoutingPolicy.Accounts["primary"] = config.AccountPolicy{RoutingMode: "explicit_only"}
	plan(saturatedLoad(), "", false)
}
