package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// poolFixture has two accounts on one model, each with its own launcher, so a
// test can prove which executable actually ran.
type poolFixture struct {
	delegateFixture
	facts string
}

func newPoolFixture(t *testing.T, candidateExtras ...map[string]any) poolFixture {
	t.Helper()
	f := poolFixture{delegateFixture: newDelegateFixture(t, delegateSuccessScript)}
	f.facts = filepath.Join(f.root, "capacity.json")
	base, err := os.ReadFile(filepath.Join(f.root, "cursor-agent"))
	if err != nil {
		t.Fatal(err)
	}
	var candidates []any
	for i, account := range []string{"account-a", "account-b"} {
		path := filepath.Join(f.root, account)
		marker := "echo " + account + " >> '" + filepath.Join(f.root, "ran") + "'\n"
		script := strings.Replace(string(base), "#!/bin/sh\n", "#!/bin/sh\nif [ \"$1\" != '--version' ]; then "+strings.TrimSpace(marker)+"; fi\n", 1)
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		candidate := map[string]any{"harness": "cursor", "model": "cursor-grok-4.6-high", "account": account, "executable": path}
		if i < len(candidateExtras) {
			for k, v := range candidateExtras[i] {
				candidate[k] = v
			}
		}
		candidates = append(candidates, candidate)
	}
	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["profiles"].(map[string]any)["test"].(map[string]any)["capacity"] = map[string]any{"file": f.facts,
		"pools": map[string]any{"work": map[string]any{"candidates": candidates}}}
	body, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
	f.selectRequest(t, `{"pool":"work"}`)
	return f
}

func (f poolFixture) writeFacts(t *testing.T, used map[string]float64) {
	t.Helper()
	var accounts []string
	for id, ratio := range used {
		accounts = append(accounts, fmt.Sprintf(`{"id":%q,"windows":[{"name":"weekly","used_ratio":%v}]}`, id, ratio))
	}
	body := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[%s]}`, time.Now().UTC().Format(time.RFC3339), strings.Join(accounts, ","))
	if err := os.WriteFile(f.facts, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f poolFixture) updateCapacity(t *testing.T, update func(map[string]any)) {
	t.Helper()
	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	update(cfg["profiles"].(map[string]any)["test"].(map[string]any)["capacity"].(map[string]any))
	body, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.config, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func (f poolFixture) plan(t *testing.T) (map[string]any, []any) {
	t.Helper()
	code, out := f.invoke("work", "--plan")
	if code != 0 {
		t.Fatalf("exit=%d %s", code, out)
	}
	var document struct {
		Result   map[string]any `json:"result"`
		Warnings []any          `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &document); err != nil {
		t.Fatal(err)
	}
	capacity, ok := document.Result["capacity"].(map[string]any)
	if !ok {
		t.Fatalf("no capacity in %s", out)
	}
	return capacity, document.Warnings
}

func warningCodes(warnings []any) string {
	var codes []string
	for _, warning := range warnings {
		codes = append(codes, warning.(map[string]any)["code"].(string))
	}
	return strings.Join(codes, ",")
}

func TestPoolRunsTheChosenAccountsExecutable(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": 0.9, "account-b": 0.1})
	code, out := f.invoke("work", "--wait", "--content")
	if code != 0 {
		t.Fatalf("exit=%d %s", code, out)
	}
	ran, err := os.ReadFile(filepath.Join(f.root, "ran"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(ran)) != "account-b" {
		t.Fatalf("ran %q", ran)
	}
}

func TestPoolExemptAccountStaysEligiblePastItsLimit(t *testing.T) {
	f := newPoolFixture(t, map[string]any{"cutoff_exempt": true})
	f.updateCapacity(t, func(c map[string]any) { c["policy"] = "soonest_reset" })
	f.writeFacts(t, map[string]float64{"account-a": 1.3, "account-b": 0.99})
	capacity, warnings := f.plan(t)
	if capacity["account"] != "account-a" || capacity["reason"] != "configured_order" || len(warnings) != 0 {
		t.Fatalf("capacity=%v warnings=%v", capacity, warnings)
	}
}

// The default threshold is 0.95, and a candidate needs 5% headroom below it, so
// an account at 0.92 is out and one at 0.85 is in. Expected results come from
// the same rule the capacity package tests cover.
func TestPoolLegacyThresholdAndHeadroomFloor(t *testing.T) {
	f := newPoolFixture(t)
	f.updateCapacity(t, func(c map[string]any) {
		c["pools"].(map[string]any)["work"].(map[string]any)["policy"] = "soonest_reset"
	})
	f.writeFacts(t, map[string]float64{"account-a": 0.95, "account-b": 0.2})
	if capacity, _ := f.plan(t); capacity["account"] != "account-b" || capacity["mode"] != "soonest_reset" {
		t.Fatalf("capacity=%v", capacity)
	}
	f.writeFacts(t, map[string]float64{"account-a": 0.85, "account-b": 0.92})
	if capacity, _ := f.plan(t); capacity["account"] != "account-a" {
		t.Fatalf("capacity=%v", capacity)
	}
}

func TestPoolPrefersSoonestResetOverFreshAccount(t *testing.T) {
	f := newPoolFixture(t)
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[`+
		`{"id":"account-a","windows":[{"name":"weekly","used_ratio":0.5,"resets_at":%q}]},`+
		`{"id":"account-b","windows":[{"name":"weekly","used_ratio":0.1,"resets_at":%q}]}]}`,
		now.Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339), now.Add(5*24*time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(f.facts, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	capacity, _ := f.plan(t)
	if capacity["account"] != "account-a" || capacity["reason"] != "drain_before_reset" || capacity["mode"] != "drain_before_reset" {
		t.Fatalf("capacity=%v", capacity)
	}
	f.updateCapacity(t, func(c map[string]any) {
		c["policy"] = "soonest_reset"
		c["pools"].(map[string]any)["work"].(map[string]any)["policy"] = "drain_before_reset"
	})
	if capacity, _ := f.plan(t); capacity["mode"] != "drain_before_reset" {
		t.Fatalf("pool override was ignored: %v", capacity)
	}
}

func TestPoolCandidateThresholdOverridesDefault(t *testing.T) {
	f := newPoolFixture(t, map[string]any{"switch_threshold": 0.5})
	f.updateCapacity(t, func(c map[string]any) { c["policy"] = "soonest_reset" })
	f.writeFacts(t, map[string]float64{"account-a": 0.6, "account-b": 0.7})
	if capacity, _ := f.plan(t); capacity["account"] != "account-b" {
		t.Fatalf("capacity=%v", capacity)
	}
}

func TestPoolNeverBlocksWhenEveryAccountIsOver(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": 0.99, "account-b": 0.97})
	capacity, warnings := f.plan(t)
	if capacity["account"] != "account-b" || capacity["reason"] != "all_over_threshold" || !strings.Contains(warningCodes(warnings), "capacity_all_over_threshold") {
		t.Fatalf("capacity=%v warnings=%v", capacity, warnings)
	}
}

func TestPoolUnusableFactsKeepOrderAndWarn(t *testing.T) {
	f := newPoolFixture(t)
	capacity, warnings := f.plan(t)
	if capacity["account"] != "account-a" || capacity["mode"] != "soonest_reset" || capacity["facts_status"] != "missing" || warningCodes(warnings) != "capacity_facts_unusable" {
		t.Fatalf("capacity=%v warnings=%v", capacity, warnings)
	}
	if err := os.WriteFile(f.facts, []byte(`{"schema_version":1,"generated_at":"2020-01-01T00:00:00Z","accounts":[{"id":"account-a","windows":[{"name":"w","used_ratio":1}]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	capacity, warnings = f.plan(t)
	if capacity["account"] != "account-a" || capacity["mode"] != "soonest_reset" || capacity["facts_status"] != "stale" || warningCodes(warnings) != "capacity_facts_unusable" {
		t.Fatalf("capacity=%v warnings=%v", capacity, warnings)
	}
	if err := os.WriteFile(f.facts, []byte(`invalid JSON`), 0600); err != nil {
		t.Fatal(err)
	}
	capacity, warnings = f.plan(t)
	if capacity["mode"] != "soonest_reset" || capacity["facts_status"] != "invalid" || warningCodes(warnings) != "capacity_facts_unusable" {
		t.Fatalf("capacity=%v warnings=%v", capacity, warnings)
	}
	f.updateCapacity(t, func(c map[string]any) { delete(c, "file") })
	capacity, warnings = f.plan(t)
	if capacity["mode"] != "soonest_reset" || capacity["facts_status"] != "not_configured" || warningCodes(warnings) != "capacity_facts_unusable" {
		t.Fatalf("capacity=%v warnings=%v", capacity, warnings)
	}
	f.updateCapacity(t, func(c map[string]any) { c["policy"] = "soonest_reset" })
	if _, warnings := f.plan(t); len(warnings) != 0 {
		t.Fatalf("legacy policy changed warnings: %v", warnings)
	}
}

func TestPoolUnreadJournalFallsBackToLegacyPolicy(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": 0.92, "account-b": 0.92})
	// A directory at the journal path forces the read to fail without relying on
	// a race or filesystem permissions.
	if err := os.MkdirAll(f.journal, 0700); err != nil {
		t.Fatal(err)
	}
	// The launch's earlier replay lookup also reads the journal. Exercise the
	// selector directly to model a scan failure after that lookup succeeded.
	cfg, err := config.Load(f.config)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	selection, problem := a.selectDelegatePool(context.Background(), common{journalPath: f.journal}, cfg.Profiles["test"], delegation.Selector{Pool: "work"}, cloudEnvironmentRequest{})
	if problem != nil {
		t.Fatal(problem)
	}
	got, warnings := selection.capacity, selection.warnings
	if got.Mode != "soonest_reset" || got.Reason != "all_over_threshold" || got.FactsStatus != "ok" || len(warnings) != 2 ||
		warnings[0].Code != "capacity_recent_launches_unread" || warnings[1].Code != "capacity_all_over_threshold" {
		t.Fatalf("capacity=%+v warnings=%v", got, warnings)
	}
}

func TestPoolFreshFactsWithStaleWindowWarnAndUseLegacyPolicy(t *testing.T) {
	f := newPoolFixture(t)
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[
		{"id":"account-a","windows":[{"name":"weekly","used_ratio":0.91,"resets_at":%q},
		{"name":"5h","used_ratio":0.1,"observed_at":%q}]},
		{"id":"account-b","windows":[{"name":"weekly","used_ratio":0.1,"resets_at":%q}]}]}`,
		now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339), now.Add(-2*time.Hour).Format(time.RFC3339), now.Add(24*time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(f.facts, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	got, warnings := f.plan(t)
	if got["account"] != "account-b" || got["mode"] != "soonest_reset" || got["facts_status"] != "ok" ||
		warningCodes(warnings) != "capacity_window_unusable" {
		t.Fatalf("capacity=%v warnings=%v", got, warnings)
	}
}

func TestPoolDrainWarnsWhenLegacyLimitsAreConfigured(t *testing.T) {
	f := newPoolFixture(t, map[string]any{"cutoff_exempt": true, "windows": []string{"weekly"}})
	f.updateCapacity(t, func(c map[string]any) { c["switch_threshold"] = .5 })
	f.writeFacts(t, map[string]float64{"account-a": .1, "account-b": .2})
	got, warnings := f.plan(t)
	if got["mode"] != "drain_before_reset" || warningCodes(warnings) != "capacity_policy_overrides_limits,capacity_policy_overrides_limits" {
		t.Fatalf("capacity=%v warnings=%v", got, warnings)
	}
	details := warnings[0].(map[string]any)["details"].(map[string]any)
	if details["account"] != "account-a" || details["pool"] != "work" || fmt.Sprint(details["fields"]) != "[switch_threshold cutoff_exempt]" {
		t.Fatalf("warning should identify the affected account and fields: %v", details)
	}
	f.updateCapacity(t, func(c map[string]any) { c["policy"] = "soonest_reset" })
	if _, warnings := f.plan(t); len(warnings) != 0 {
		t.Fatalf("legacy policy changed warnings: %v", warnings)
	}
}

func TestPoolReplayKeepsOriginalChoiceAfterFactsChange(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": 0.1, "account-b": 0.9})
	if code, out := f.invoke("work", "--wait", "--content"); code != 0 {
		t.Fatalf("exit=%d %s", code, out)
	}
	f.writeFacts(t, map[string]float64{"account-a": 0.9, "account-b": 0.1})
	if capacity, _ := f.plan(t); capacity["account"] != "account-a" {
		t.Fatalf("capacity=%v", capacity)
	}
	ran, err := os.ReadFile(filepath.Join(f.root, "ran"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(ran)) != "account-a" {
		t.Fatalf("ran %q", ran)
	}
}

func TestPoolFanOutSpreadsWhileFactsLag(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": 0.1, "account-b": 0.1})
	for i := 0; i < 2; i++ {
		if err := os.WriteFile(f.request, []byte(fmt.Sprintf(`{"schema_version":1,"request_key":"fan-%d","selector":{"pool":"work"}}`, i)), 0600); err != nil {
			t.Fatal(err)
		}
		if code, out := f.invoke("work", "--wait", "--content"); code != 0 {
			t.Fatalf("exit=%d %s", code, out)
		}
	}
	ran, err := os.ReadFile(filepath.Join(f.root, "ran"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(ran)); len(got) != 2 || got[0] == got[1] {
		t.Fatalf("ran %q", got)
	}
}

func TestPoolRecordStaysReadableByStrictDecode(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": 0.1})
	code, out := f.invoke("work", "--wait")
	if code != 0 {
		t.Fatalf("exit=%d %s", code, out)
	}
	var document struct {
		Result struct {
			Requested map[string]any `json:"requested"`
			Capacity  struct {
				Pool string `json:"pool"`
			} `json:"capacity"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &document); err != nil {
		t.Fatal(err)
	}
	if _, stored := document.Result.Requested["pool"]; stored || document.Result.Requested["model"] != "cursor-grok-4.6-high" || document.Result.Capacity.Pool != "work" {
		t.Fatalf("result=%+v", document.Result)
	}
}

func TestPoolRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		selector, code string
		exit           output.Code
	}{
		"unknown pool": {`{"pool":"absent"}`, "delegate_unknown_pool", output.CodeUsage},
		"with family":  {`{"pool":"work","family":"grok"}`, "delegate_invalid_request", output.CodeUsage},
		"with model":   {`{"pool":"work","model":"cursor-grok-4.6-high"}`, "delegate_invalid_request", output.CodeUsage},
		"with effort":  {`{"pool":"work","settings":{"effort":"high"}}`, "delegate_invalid_request", output.CodeUsage},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPoolFixture(t)
			f.selectRequest(t, tc.selector)
			code, out := f.invoke("work", "--plan")
			if code != output.ExitCodeFor(tc.exit) {
				t.Fatalf("exit=%d %s", code, out)
			}
			if issue := decodeDelegateDiagnostic(t, out); issue.Details["diagnostic_code"] != tc.code {
				t.Fatalf("issue=%#v", issue)
			}
		})
	}
}

func TestPoolCannotWidenTheAllowlist(t *testing.T) {
	unreviewed := map[string]any{"model": "unreviewed"}
	f := newPoolFixture(t, unreviewed, unreviewed)
	code, out := f.invoke("work", "--plan")
	if code != output.ExitCodeFor(output.CodeCapabilityUnavailable) {
		t.Fatalf("exit=%d %s", code, out)
	}
	if issue := decodeDelegateDiagnostic(t, out); issue.Details["diagnostic_code"] != "delegate_pool_no_candidate" {
		t.Fatalf("issue=%#v", issue)
	}
}

func TestPoolCandidateEffortCountsAsDefaulted(t *testing.T) {
	entries := []delegation.Entry{{Harness: "zcode", Model: "m", Effort: "high"}, {Harness: "zcode", Model: "m", Effort: "low"}}
	resolution, err := resolvePoolCandidate(config.CapacityCandidate{Harness: "zcode", Model: "m", Effort: "high", Account: "a"}, entries)
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Resolved.Effort != "high" || !strings.Contains(strings.Join(resolution.Defaulted, ","), "effort") {
		t.Fatalf("resolution=%+v", resolution)
	}
}

func TestPoolFreshObservationRestoresSoonestResetAccount(t *testing.T) {
	f := newPoolFixture(t)
	now := time.Now().UTC()
	publish := func(ratio float64, observed time.Time) {
		t.Helper()
		body := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[`+
			`{"id":"account-a","windows":[{"name":"weekly","used_ratio":%v,"resets_at":%q,"observed_at":%q}]},`+
			`{"id":"account-b","windows":[{"name":"weekly","used_ratio":0.29,"resets_at":%q}]}]}`,
			time.Now().UTC().Format(time.RFC3339Nano), ratio, now.Add(14*time.Hour).Format(time.RFC3339Nano), observed.Format(time.RFC3339Nano), now.Add(5*24*time.Hour).Format(time.RFC3339Nano))
		if err := os.WriteFile(f.facts, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish(.1, now)
	for i := 0; i < 11; i++ {
		if err := os.WriteFile(f.request, []byte(fmt.Sprintf(`{"schema_version":1,"request_key":"completed-%d","selector":{"pool":"work"}}`, i)), 0600); err != nil {
			t.Fatal(err)
		}
		if code, out := f.invoke("work", "--wait"); code != 0 {
			t.Fatalf("exit=%d %s", code, out)
		}
	}
	// The provider has measured the completed work. Republishing without a
	// newer observation must not retire it; an actual observation must.
	if err := os.WriteFile(f.request, []byte(`{"schema_version":1,"request_key":"after-observation","selector":{"pool":"work"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	publish(.75, now)
	if got, _ := f.plan(t); got["account"] != "account-b" {
		t.Fatalf("unobserved work was not reserved: %v", got)
	}
	publish(.75, time.Now().UTC())
	got, _ := f.plan(t)
	if got["account"] != "account-a" || got["reason"] != "drain_before_reset" {
		t.Fatalf("observation did not restore soonest reset: %v", got)
	}
	first := got["considered"].([]any)[0].(map[string]any)
	if first["recent_launches"] != float64(0) || first["eligible"] != true {
		t.Fatalf("completed work debited again: %v", first)
	}
}

func TestPoolLaunchScanUsesCompletionTimeAndKeepsOldRunningWork(t *testing.T) {
	f := newPoolFixture(t)
	f.writeFacts(t, map[string]float64{"account-a": .1})
	code, out := f.invoke("seed", "--wait")
	if code != 0 {
		t.Fatalf("seed: %d %s", code, out)
	}
	ctx := context.Background()
	j, err := store.Open(f.journal, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := ids.ParseExecutionID(resultID(t, out))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := j.GetExecution(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old, ended := now.Add(-3*time.Hour), now.Add(-time.Minute)
	for _, account := range []string{"long-completed", "long-running", "old-completed"} {
		e := seed
		e.ID = ids.ExecutionID("")
		e.CreatedAt, e.StartedAt, e.TerminalAt = old, &old, &ended
		e.SourceBindings = nil
		binding, capacity := *seed.Delegation, *seed.Delegation.Capacity
		capacity.Account = account
		binding.Capacity = &capacity
		e.Delegation = &binding
		if account == "long-running" {
			e.State, e.Liveness, e.TerminalAt = model.StateRunning, model.LivenessAlive, nil
		}
		if account == "old-completed" {
			e.TerminalAt = &old
		}
		if _, _, err := j.CreateExecution(ctx, e, contracts.MutationKey{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	launches, err := a.recentPoolLaunches(ctx, common{journalPath: f.journal}, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, launch := range launches {
		counts[launch.Account]++
	}
	if counts["long-completed"] != 1 || counts["long-running"] != 1 || counts["old-completed"] != 0 {
		t.Fatalf("launches=%v", counts)
	}
}

func TestPoolModelConflictNamesOnlyConfiguredModels(t *testing.T) {
	f := newPoolFixture(t, map[string]any{"model": "model-z"}, map[string]any{"model": "model-a"})
	f.selectRequest(t, `{"pool":"work","model":"private-model"}`)
	code, out := f.invoke("task", "--plan")
	if code != 2 || strings.Contains(out, "private-model") {
		t.Fatalf("pool conflict %d %s", code, out)
	}
	issue := decodeDelegateDiagnostic(t, out)
	if issue.Details["violation"] != "pool_conflict" || fmt.Sprint(issue.Details["configured_models"]) != "[model-a model-z]" || !strings.Contains(issue.Message, "model-a, model-z") || !strings.Contains(issue.Message, "Omit selector.model") || !strings.Contains(issue.Message, "choose a pool configured") {
		t.Fatalf("missing pool guidance: %s", out)
	}
	f.selectRequest(t, `{"pool":"work","model":"private-model","host":"remote"}`)
	if code, out := f.invoke("task", "--plan"); code != 2 || strings.Contains(out, "configured_models") || !strings.Contains(out, "Omit selector.model") {
		t.Fatalf("remote conflict must not guess local settings: %d %s", code, out)
	}
	assertDelegateNoExecutionSideEffects(t, f.delegateFixture)
}

func TestInjectDelegateWorkFlagsPreservesMalformedJSON(t *testing.T) {
	trailing := []byte(`{"schema_version":1,"request_key":"k","selector":{"harness":"codex"}} {"extra":1}`)
	got, problem := injectDelegateWorkFlags(trailing, "coding", "")
	if problem != nil || string(got) != string(trailing) {
		t.Fatalf("trailing tokens were silently dropped: got=%q problem=%v", got, problem)
	}
	nonString := []byte(`{"schema_version":1,"request_key":"k","selector":{"work":123}}`)
	got, problem = injectDelegateWorkFlags(nonString, "coding", "")
	if problem != nil || string(got) != string(nonString) {
		t.Fatalf("non-string selector.work was overwritten: got=%q problem=%v", got, problem)
	}
}

func TestPoolOverridesHonorConfiguredHarnessAlias(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour)
	overridesPath := filepath.Join(t.TempDir(), "route-overrides.json")
	t.Setenv("AGENTCTL_ROUTE_OVERRIDES", overridesPath)

	baseProfile := func(candidates []config.CapacityCandidate, accounts map[string]config.AccountPolicy) config.Profile {
		return config.Profile{
			AgentPreferences: &config.AgentPreferences{
				Mode: "advisory",
				Preferred: []config.AgentPreference{
					{Agent: "codex", Model: "gpt-5.4", Speed: "regular"},
					{Agent: "cursor", Model: "cursor-grok-4.6-high", Speed: "regular"},
				},
			},
			Capacity: &config.Capacity{
				Pools: map[string]config.CapacityPool{
					"work": {Candidates: candidates},
				},
			},
			RoutingPolicy: &config.RoutingPolicy{
				SchemaVersion: 1,
				Accounts:      accounts,
				WorkTypes: map[string]config.WorkTypePolicy{
					"coding": {Pools: []string{"work"}, TaskLength: "long"},
				},
			},
		}
	}

	codexCand := config.CapacityCandidate{Harness: "codex", Model: "gpt-5.4", Account: "codex-1"}
	cursorAliasCand := config.CapacityCandidate{Harness: "cursor-agent", Model: "cursor-grok-4.6-high", Account: "cursor-1"}

	runSelect := func(profile config.Profile, overrides []route.RouteOverride) (poolSelection, *output.Error) {
		if _, err := route.SaveOverrides(overridesPath, overrides, nil, now); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.now = func() time.Time { return now }
		journalRoot, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return a.selectDelegatePool(
			context.Background(),
			common{journalPath: filepath.Join(journalRoot, "state", "journal.db")},
			profile,
			delegation.Selector{Pool: "work", Work: "coding"},
			cloudEnvironmentRequest{},
		)
	}

	// Without overrides or facts, configured order selects codex-1.
	sel, problem := runSelect(baseProfile([]config.CapacityCandidate{codexCand, cursorAliasCand}, nil), nil)
	if problem != nil || sel.capacity == nil || sel.capacity.Account != "codex-1" {
		t.Fatalf("baseline selection = %+v problem=%v, want codex-1", sel, problem)
	}

	// Pinning the configured alias "cursor-agent" narrows the pool to cursor-1.
	pinAlias := route.RouteOverride{ID: "ov-pin", Action: route.OverrideActionPin, Target: "cursor-agent", ExpiresAt: &exp}
	sel, problem = runSelect(baseProfile([]config.CapacityCandidate{codexCand, cursorAliasCand}, nil), []route.RouteOverride{pinAlias})
	if problem != nil || sel.capacity == nil || sel.capacity.Account != "cursor-1" || sel.resolution.Resolved.Harness != "cursor" {
		t.Fatalf("pin cursor-agent selection = %+v problem=%v, want cursor-1 (cursor)", sel, problem)
	}

	// Pinning the configured alias also unlocks an explicit_only account during scoring.
	explicitAccounts := map[string]config.AccountPolicy{
		"cursor-1": {RoutingMode: capacity.RoutingModeExplicitOnly},
	}
	sel, problem = runSelect(baseProfile([]config.CapacityCandidate{codexCand, cursorAliasCand}, explicitAccounts), []route.RouteOverride{pinAlias})
	if problem != nil || sel.capacity == nil || sel.capacity.Account != "cursor-1" {
		t.Fatalf("pin cursor-agent on explicit_only = %+v problem=%v, want cursor-1", sel, problem)
	}

	// Excluding the configured alias "cursor-agent" drops cursor-1 even when listed first.
	exclAlias := route.RouteOverride{ID: "ov-excl", Action: route.OverrideActionExclude, Target: "cursor-agent", ExpiresAt: &exp}
	sel, problem = runSelect(baseProfile([]config.CapacityCandidate{cursorAliasCand, codexCand}, nil), []route.RouteOverride{exclAlias})
	if problem != nil || sel.capacity == nil || sel.capacity.Account != "codex-1" {
		t.Fatalf("exclude cursor-agent selection = %+v problem=%v, want codex-1", sel, problem)
	}

	// Scoring limits honor configured alias and preserve account > pool > alias > provider precedence.
	factsPath := filepath.Join(t.TempDir(), "facts.json")
	reset := now.Add(24 * time.Hour).Format(time.RFC3339)
	factsBody := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"accounts":[{"id":"cursor-1","windows":[{"name":"weekly","used_ratio":0.70,"resets_at":%q}]}]}`, now.Format(time.RFC3339), reset)
	if err := os.WriteFile(factsPath, []byte(factsBody), 0600); err != nil {
		t.Fatal(err)
	}
	singleProfile := baseProfile([]config.CapacityCandidate{cursorAliasCand}, nil)
	singleProfile.Capacity.File = factsPath

	// Provider ("cursor") ceiling=0.60 vs configured alias ("cursor-agent") ceiling=0.80 -> alias wins (eligible at 0.70).
	ovProvider := route.RouteOverride{ID: "ov-prov", Action: route.OverrideActionReserve, Target: "cursor", Ceiling: new(0.60), ExpiresAt: &exp}
	ovAlias := route.RouteOverride{ID: "ov-alias", Action: route.OverrideActionReserve, Target: "cursor-agent", Ceiling: new(0.80), ExpiresAt: &exp}
	sel, problem = runSelect(singleProfile, []route.RouteOverride{ovProvider, ovAlias})
	if problem != nil || sel.capacity == nil || len(sel.capacity.Considered) != 1 || sel.capacity.Considered[0].Threshold != 0.80 || !sel.capacity.Considered[0].Eligible {
		t.Fatalf("alias ceiling precedence failed: sel=%+v warnings=%+v problem=%v", sel.capacity, sel.warnings, problem)
	}

	// Pool ("work") ceiling=0.65 overrides alias ceiling=0.80.
	ovPool := route.RouteOverride{ID: "ov-pool", Action: route.OverrideActionReserve, Target: "work", Ceiling: new(0.65), ExpiresAt: &exp}
	sel, problem = runSelect(singleProfile, []route.RouteOverride{ovProvider, ovAlias, ovPool})
	if problem != nil || sel.capacity == nil || len(sel.capacity.Considered) != 1 || sel.capacity.Considered[0].Threshold != 0.65 || sel.capacity.Considered[0].Eligible {
		t.Fatalf("pool ceiling precedence failed: sel=%+v problem=%v", sel.capacity, problem)
	}

	// Account ("cursor-1") ceiling=0.90 overrides pool ceiling=0.65.
	ovAccount := route.RouteOverride{ID: "ov-acct", Action: route.OverrideActionReserve, Target: "cursor-1", Ceiling: new(0.90), ExpiresAt: &exp}
	sel, problem = runSelect(singleProfile, []route.RouteOverride{ovProvider, ovAlias, ovPool, ovAccount})
	if problem != nil || sel.capacity == nil || len(sel.capacity.Considered) != 1 || sel.capacity.Considered[0].Threshold != 0.90 || !sel.capacity.Considered[0].Eligible {
		t.Fatalf("account ceiling precedence failed: sel=%+v problem=%v", sel.capacity, problem)
	}

	// Excluding every candidate in an explicit pool must fail closed with delegate_pool_excluded,
	// distinct from delegate_pool_explicit_only, rather than restoring excluded candidates.
	_, problem = runSelect(singleProfile, []route.RouteOverride{exclAlias})
	if problem == nil || problem.Code != output.CodeCapabilityUnavailable || problem.Details["diagnostic_code"] != "delegate_pool_excluded" || problem.Details["pool"] != "work" {
		t.Fatalf("all-excluded pool = %#v, want delegate_pool_excluded", problem)
	}

	// Work-based routing with shared explicit_only account across canonical and alias pools:
	// Resolve picks the alias-matching pool so pool-scoped selection also unlocks explicit_only.
	sharedProfile := baseProfile(nil, explicitAccounts)
	sharedProfile.Capacity.Pools = map[string]config.CapacityPool{
		"pool-canonical": {Candidates: []config.CapacityCandidate{{Harness: "cursor", Model: "cursor-grok-4.6-high", Account: "cursor-1"}}},
		"pool-alias":     {Candidates: []config.CapacityCandidate{cursorAliasCand}},
	}
	sharedProfile.RoutingPolicy.WorkTypes["coding"] = config.WorkTypePolicy{Pools: []string{"pool-canonical", "pool-alias"}, TaskLength: "long"}
	resolved, err := route.Resolve(route.ResolveRequest{Work: "coding", State: "code_only", Mode: route.ResolveModeCLI}, sharedProfile, nil, []route.RouteOverride{pinAlias}, nil, now)
	if err != nil || resolved.Pool != "pool-alias" {
		t.Fatalf("route.Resolve shared alias pin = %+v err=%v, want pool-alias", resolved, err)
	}
	if _, err := route.SaveOverrides(overridesPath, []route.RouteOverride{pinAlias}, nil, now); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.now = func() time.Time { return now }
	journalRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sel, problem = a.selectDelegatePool(
		context.Background(),
		common{journalPath: filepath.Join(journalRoot, "state", "journal.db")},
		sharedProfile,
		delegation.Selector{Pool: resolved.Pool, Work: "coding"},
		cloudEnvironmentRequest{},
	)
	if problem != nil || sel.capacity == nil || sel.capacity.Pool != "pool-alias" || sel.capacity.Account != "cursor-1" {
		t.Fatalf("work-based pool re-selection after alias pin = %+v problem=%v, want pool-alias/cursor-1", sel, problem)
	}
}

func TestFilterPoolCandidatesByOverridesPinSpecificity(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	viable := []viablePoolCandidate{
		{
			candidate:  config.CapacityCandidate{Harness: "cursor", Model: "m1", Account: "cursor-1"},
			resolution: delegation.Resolution{Resolved: delegation.Entry{Harness: "cursor", Model: "m1"}},
		},
		{
			candidate:  config.CapacityCandidate{Harness: "cursor-agent", Model: "m1", Account: "cursor-2"},
			resolution: delegation.Resolution{Resolved: delegation.Entry{Harness: "cursor", Model: "m1"}},
		},
	}

	// Harness-specific pin ("cursor-agent") beats generic provider pin ("cursor").
	got := filterPoolCandidatesByOverrides(viable, "work", []route.RouteOverride{
		{ID: "ov-prov", Action: route.OverrideActionPin, Target: "cursor", ExpiresAt: &exp},
		{ID: "ov-harn", Action: route.OverrideActionPin, Target: "cursor-agent", ExpiresAt: &exp},
	})
	if len(got) != 1 || got[0].candidate.Account != "cursor-2" {
		t.Fatalf("harness pin should beat provider pin: got=%+v", got)
	}

	// Account pin ("cursor-1") beats pool + harness + provider pins.
	got = filterPoolCandidatesByOverrides(viable, "work", []route.RouteOverride{
		{ID: "ov-prov", Action: route.OverrideActionPin, Target: "cursor", ExpiresAt: &exp},
		{ID: "ov-harn", Action: route.OverrideActionPin, Target: "cursor-agent", ExpiresAt: &exp},
		{ID: "ov-pool", Action: route.OverrideActionPin, Target: "work", ExpiresAt: &exp},
		{ID: "ov-acct", Action: route.OverrideActionPin, Target: "cursor-1", ExpiresAt: &exp},
	})
	if len(got) != 1 || got[0].candidate.Account != "cursor-1" {
		t.Fatalf("account pin should beat pool/harness/provider pins: got=%+v", got)
	}
}
