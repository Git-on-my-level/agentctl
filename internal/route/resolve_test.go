package route

import (
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
)

func testRoutingProfile(withCloud bool) config.Profile {
	pools := map[string]config.CapacityPool{
		"implement": {
			Candidates: []config.CapacityCandidate{
				{Harness: "codex", Model: "gpt-5.4", Account: "codex"},
				{Harness: "codex", Model: "gpt-5.4", Account: "codex-2"},
				{Harness: "devin", Model: "swe-2-high", Account: "devin"},
			},
		},
		"ui": {
			Candidates: []config.CapacityCandidate{
				{Harness: "claude", Model: "claude-opus-4-6", Account: "claude-1"},
				{Harness: "claude", Model: "claude-opus-4-6", Account: "claude-2"},
			},
		},
		"astra": {
			Candidates: []config.CapacityCandidate{
				{Harness: "codex", Model: "gpt-5.4", Effort: "xhigh", Account: "codex"},
				{Harness: "codex", Model: "gpt-5.4", Effort: "xhigh", Account: "codex-2"},
			},
		},
		"review": {
			Candidates: []config.CapacityCandidate{
				{Harness: "codex", Model: "gpt-5.4", Account: "codex"},
				{Harness: "codex", Model: "gpt-5.4", Account: "codex-2"},
			},
		},
	}
	if withCloud {
		pools["cloud-codex"] = config.CapacityPool{
			Candidates: []config.CapacityCandidate{
				{Harness: "codex-cloud", Model: "gpt-5.4", Account: "codex", Environments: map[string]string{"owner/repo": "env-codex-1"}},
				{Harness: "codex-cloud", Model: "gpt-5.4", Account: "codex-2", Environments: map[string]string{"owner/repo": "env-codex-2"}},
			},
		}
		pools["cloud-claude"] = config.CapacityPool{
			Candidates: []config.CapacityCandidate{
				{Harness: "claude-cloud", Model: "claude-opus-4-6", Account: "claude-1", Environments: map[string]string{"owner/repo": "env_claude_1"}},
				{Harness: "claude-cloud", Model: "claude-opus-4-6", Account: "claude-2", Environments: map[string]string{"owner/repo": "env_claude_2"}},
			},
		}
	}
	return config.Profile{
		Route: &config.Route{
			ThisHost: "m1-mac-studio",
			Hosts:    map[string]string{"studio": "m1-mac-studio", "worker1": "multica-worker-1"},
			SSHHosts: map[string]string{"multica-worker-1": "multica-worker-1.tail"},
		},
		Capacity: &config.Capacity{Pools: pools},
		RoutingPolicy: &config.RoutingPolicy{
			SchemaVersion: 1,
			Accounts: map[string]config.AccountPolicy{
				"devin": {RoutingMode: capacity.RoutingModeExplicitOnly, ReservedFor: []string{"ios", "grok-bot"}},
			},
			WorkTypes: map[string]config.WorkTypePolicy{
				"coding":      {Pools: []string{"implement", "ui"}, CloudPools: []string{"cloud-codex", "cloud-claude"}, QualityStrict: false, TaskLength: "long"},
				"hard_coding": {Pools: []string{"astra"}, CloudPools: []string{"cloud-codex"}, QualityStrict: true, TaskLength: "long"},
				"review":      {Pools: []string{"review"}, CloudPools: []string{"cloud-codex"}, QualityStrict: true, TaskLength: "short"},
			},
			StatePools: map[string]config.StatePoolPolicy{
				"code_only":   {Priority: []string{"cloud", "worker_vm", "idle_mac", "local"}, Requires: nil},
				"prod_ro":     {Priority: []string{"prod_ro", "local"}, Requires: []string{"prod-ro"}},
				"macos_xcode": {Priority: []string{"macos_xcode"}, Requires: []string{"macos", "xcode"}},
				"local_dirty": {Priority: []string{"local"}, Requires: []string{"local"}},
			},
			HostCapabilities: map[string][]string{
				"omi-control-01":   {"linux", "prod-ro"},
				"multica-worker-1": {"linux", "worker_vm", "code_only"},
				"multica-worker-2": {"linux", "worker_vm", "code_only"},
				"m1-mac-studio":    {"macos", "xcode", "macos_xcode", "desktop-e2e", "prod-ro"},
				"omi-mac-mini":     {"macos", "xcode", "macos_xcode", "idle_mac"},
			},
		},
	}
}

func TestResolveCLIModeCloudFirstThenWorkerVMFallback(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	codexReset := now.Add(72 * time.Hour)
	codex2Reset := now.Add(70 * time.Hour)
	creditExp := now.Add(7 * 24 * time.Hour)
	claude2Reset := now.Add(10 * time.Hour)
	devinReset := now.Add(5 * time.Hour)

	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "devin", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &devinReset}}},
			{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.39, ResetsAt: &codexReset}}},
			{
				ID:                        "codex-2",
				Windows:                   []capacity.Window{{Name: "weekly", UsedRatio: 0.95, ResetsAt: &codex2Reset}},
				ResetCreditsAvailable:     1.0,
				ResetCreditsNextExpiresAt: &creditExp,
			},
			{ID: "claude-2", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.90, ResetsAt: &claude2Reset}}},
		},
	}

	// With cloud pools configured: cloud wins first; devin (explicit_only) is skipped;
	// codex-2 unlocks to 1.00 via expiring reset credit.
	res, err := Resolve(ResolveRequest{Work: "coding", State: "code_only", Mode: ResolveModeCLI, Repo: "owner/repo"}, testRoutingProfile(true), facts, nil, nil, now)
	if err != nil {
		t.Fatalf("Resolve cloud: %v", err)
	}
	if res.Placement != "cloud" || res.Account == "devin" {
		t.Fatalf("expected cloud placement and non-devin account: %+v", res)
	}

	// Without cloud pools: falls through to worker_vm (multica-worker-1)!
	resVM, err := Resolve(ResolveRequest{Work: "coding", State: "code_only", Mode: ResolveModeCLI}, testRoutingProfile(false), facts, nil, nil, now)
	if err != nil {
		t.Fatalf("Resolve worker_vm: %v", err)
	}
	if resVM.Placement != "worker_vm" || resVM.Host != "multica-worker-1" {
		t.Fatalf("expected worker_vm / multica-worker-1, got %+v", resVM)
	}
	if resVM.Account == "devin" {
		t.Fatalf("devin explicit_only leaked into auto coding selection: %+v", resVM)
	}
}

func TestResolveT3ModeEmitsProviderInstanceIDAndCrossProviderStranding(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	in10h := now.Add(10 * time.Hour)
	in12h := now.Add(12 * time.Hour)
	in96h := now.Add(96 * time.Hour)

	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "claude-2", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.90, ResetsAt: &in10h}}},
			{ID: "claude-1", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.30, ResetsAt: &in96h}}},
			{ID: "codex-2", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.20, ResetsAt: &in12h}}},
			{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.40, ResetsAt: &in96h}}},
		},
	}

	res, err := Resolve(ResolveRequest{
		Work:      "coding",
		State:     "code_only",
		Mode:      ResolveModeT3,
		Instances: []string{"claudeAgent", "claudeAgent_2", "codex", "codex_2"},
	}, testRoutingProfile(true), facts, nil, nil, now)
	if err != nil {
		t.Fatalf("Resolve t3: %v", err)
	}
	// coding has quality_strict=false; codex-2 has much higher stranded rate than claude-2.
	if res.Account != "codex-2" || res.T3ProviderInstanceID != "codex_2" || res.SelectionReason != capacity.ReasonCrossProviderStranding {
		t.Fatalf("expected codex-2 / codex_2 via cross_provider_stranding, got %+v", res)
	}
	if res.EffectiveCeiling != 0.95 {
		t.Fatalf("effective_ceiling=%v want 0.95", res.EffectiveCeiling)
	}
}

func TestResolveMulticaModeEmitsRequiresAndCapabilityHosts(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour)
	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts:      []capacity.Account{{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.25, ResetsAt: &reset}}}},
	}

	// macos_xcode -> requires ["macos", "xcode"], hosts m1-mac-studio & omi-mac-mini.
	resMac, err := Resolve(ResolveRequest{Work: "hard_coding", State: "macos_xcode", Mode: ResolveModeMultica}, testRoutingProfile(true), facts, nil, nil, now)
	if err != nil {
		t.Fatalf("Resolve multica macos_xcode: %v", err)
	}
	if resMac.Placement != "macos_xcode" || len(resMac.MulticaRequires) != 2 || resMac.MulticaRequires[0] != "macos" || resMac.MulticaRequires[1] != "xcode" {
		t.Fatalf("unexpected macos_xcode multica result: %+v", resMac)
	}
	if len(resMac.Hosts) != 2 || resMac.Hosts[0] != "m1-mac-studio" || resMac.Hosts[1] != "omi-mac-mini" {
		t.Fatalf("unexpected macos_xcode hosts: %+v", resMac.Hosts)
	}

	// prod_ro -> matches normalized "prod-ro" on omi-control-01 & m1-mac-studio.
	resProd, err := Resolve(ResolveRequest{Work: "review", State: "prod_ro", Mode: ResolveModeMultica}, testRoutingProfile(false), facts, nil, nil, now)
	if err != nil {
		t.Fatalf("Resolve multica prod_ro: %v", err)
	}
	if resProd.Placement != "prod_ro" || len(resProd.MulticaRequires) != 1 || resProd.MulticaRequires[0] != "prod-ro" {
		t.Fatalf("unexpected prod_ro result: %+v", resProd)
	}
	if resProd.EffectiveCeiling != 0.98 {
		t.Fatalf("review is task_length=short, expected effective_ceiling=0.98, got %v", resProd.EffectiveCeiling)
	}
}

func TestResolveAppliesActiveOverridesAndIgnoresExpired(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "devin", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &reset}}},
			{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.20, ResetsAt: &reset}}},
			{ID: "claude-1", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.30, ResetsAt: &reset}}},
		},
	}

	// Active pin override unlocks explicit_only devin!
	expFuture := now.Add(2 * time.Hour)
	expPast := now.Add(-time.Minute)
	overrides := []RouteOverride{
		{ID: "ov-expired", Action: OverrideActionPin, Target: "claude-1", ExpiresAt: &expPast},
		{ID: "ov-pin-devin", Action: OverrideActionPin, Target: "devin", Work: []string{"coding"}, ExpiresAt: &expFuture, Reason: "ios sprint"},
	}

	res, err := Resolve(ResolveRequest{Work: "coding", State: "local_dirty", Mode: ResolveModeCLI}, testRoutingProfile(false), facts, overrides, nil, now)
	if err != nil {
		t.Fatalf("Resolve with pin override: %v", err)
	}
	if res.Account != "devin" || len(res.ActiveOverrides) != 1 || res.ActiveOverrides[0].ID != "ov-pin-devin" {
		t.Fatalf("expected active pin override to select devin and ignore expired: %+v", res)
	}

	// Active exclude override removes multica-worker-1 and picks multica-worker-2.
	exclOverrides := []RouteOverride{
		{ID: "ov-excl-w1", Action: OverrideActionExclude, Target: "multica-worker-1", ExpiresAt: &expFuture, Reason: "maintenance"},
	}
	resExcl, err := Resolve(ResolveRequest{Work: "coding", State: "code_only", Mode: ResolveModeCLI}, testRoutingProfile(false), facts, exclOverrides, nil, now)
	if err != nil {
		t.Fatalf("Resolve with exclude override: %v", err)
	}
	if resExcl.Host != "multica-worker-2" {
		t.Fatalf("expected multica-worker-2 after excluding multica-worker-1, got %+v", resExcl)
	}
}

func TestResolveT3FiltersUnmappedAndFailsClosedOnAllExplicitOnly(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	profile := testRoutingProfile(false)
	profile.Capacity.Pools["unmapped_only"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "opencode", Model: "morph/morph-dsv41flash-1214", Account: "morph"},
		},
	}
	profile.Capacity.Pools["devin_only"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "devin", Model: "swe-2-high", Account: "devin"},
		},
	}
	profile.RoutingPolicy.WorkTypes["unmapped_work"] = config.WorkTypePolicy{
		Pools: []string{"unmapped_only"}, TaskLength: "short",
	}
	profile.RoutingPolicy.WorkTypes["devin_work"] = config.WorkTypePolicy{
		Pools: []string{"devin_only"}, TaskLength: "long",
	}
	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "morph", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &reset}}},
			{ID: "devin", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &reset}}},
		},
	}

	if _, err := Resolve(ResolveRequest{Work: "unmapped_work", Mode: ResolveModeT3}, profile, facts, nil, nil, now); err == nil {
		t.Fatalf("expected unmapped T3 account to be filtered out instead of leaking raw account name")
	}
	if _, err := Resolve(ResolveRequest{Work: "devin_work", Mode: ResolveModeT3}, profile, facts, nil, nil, now); err == nil {
		t.Fatalf("expected all-explicit_only pool without override to fail closed in T3 mode")
	}
	if _, err := Resolve(ResolveRequest{Work: "devin_work", State: "local_dirty", Mode: ResolveModeCLI}, profile, facts, nil, nil, now); err == nil {
		t.Fatalf("expected all-explicit_only pool without override to fail closed in CLI mode")
	}
}

func TestReserveOverrideChangesLimitsWithoutPreference(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	p := testRoutingProfile(false)
	p.RoutingPolicy.Accounts["codex-2"] = config.AccountPolicy{ReservePerDay: new(.1)}
	facts := &capacity.Facts{GeneratedAt: now, Accounts: []capacity.Account{
		{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: .1, ResetsAt: &reset}}},
		{ID: "codex-2", Windows: []capacity.Window{{Name: "weekly", UsedRatio: .2, ResetsAt: &reset}}},
	}}
	req := ResolveRequest{Work: "hard_coding", State: "local_dirty", Mode: ResolveModeCLI}
	ov := RouteOverride{Action: OverrideActionReserve, Target: "codex-2", ReservePerDay: new(.05), ExpiresAt: &reset}
	if err := ov.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		overrides []RouteOverride
		want      float64
	}{
		{nil, .75}, {[]RouteOverride{ov}, .85},
	} {
		got, err := Resolve(req, p, facts, tc.overrides, nil, now)
		if err != nil || got.Account != "codex" || len(got.Considered) != 2 || got.Considered[1].EffectiveCeiling != tc.want {
			t.Fatalf("want second ceiling %v: %+v, %v", tc.want, got, err)
		}
	}
	ov.ReservePerDay = new(1.01)
	if ov.Validate() == nil {
		t.Fatal("accepted invalid reserve")
	}
}

func TestReserveOverrideNewestFieldWinsAcrossPresetAndManualLimits(t *testing.T) {
	preset := RouteOverride{Action: OverrideActionDrain, Target: "codex-2", AccountOnly: true, Ceiling: new(1.0), ReservePerDay: new(0.0)}
	manual := RouteOverride{Action: OverrideActionReserve, Target: "codex-2", Ceiling: new(.70)}
	for _, tc := range []struct {
		overrides []RouteOverride
		want      float64
	}{
		{[]RouteOverride{preset, manual}, .70}, {[]RouteOverride{manual, preset}, 1},
	} {
		c := capacity.Candidate{Account: "codex-2", ReservePerDay: .10}
		ApplyCapacityOverrides(&c, "review", "codex", tc.overrides)
		if c.CeilingOverride == nil || *c.CeilingOverride != tc.want || c.EffectiveReservePerDay() != 0 || !c.Preferred {
			t.Fatalf("want ceiling %v and unchanged drain preference: %+v", tc.want, c)
		}
	}
}

func TestResolveLocalExcludeAndExplicitOnlyCloudNoFallback(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	profile := testRoutingProfile(true)
	profile.RoutingPolicy.StatePools["local_only"] = config.StatePoolPolicy{Priority: []string{"local"}}
	exp := now.Add(time.Hour)

	// Excluding thisHost skips the local tier rather than returning it.
	ov := RouteOverride{ID: "ov-ex-local", Action: OverrideActionExclude, Target: "m1-mac-studio", ExpiresAt: &exp}
	if res, err := Resolve(ResolveRequest{Work: "coding", State: "local_only", Mode: ResolveModeCLI}, profile, nil, []RouteOverride{ov}, nil, now); err == nil {
		t.Fatalf("excluded local host was selected: %+v", res)
	}

	// Cloud pool with only explicit_only candidates must not become cloudFallback.
	cloudOnly := testRoutingProfile(false)
	cloudOnly.Capacity.Pools["cloud-explicit"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{{Harness: "codex-cloud", Model: "gpt-5.4", Account: "devin"}},
	}
	cloudOnly.RoutingPolicy.WorkTypes["coding"] = config.WorkTypePolicy{CloudPools: []string{"cloud-explicit"}}
	cloudOnly.RoutingPolicy.StatePools["cloud_only"] = config.StatePoolPolicy{Priority: []string{"cloud"}}
	if res, err := Resolve(ResolveRequest{Work: "coding", State: "cloud_only", Mode: ResolveModeCLI}, cloudOnly, nil, nil, nil, now); err == nil {
		t.Fatalf("explicit_only cloud pool leaked into cloudFallback: %+v", res)
	}

	// rankLinkedHosts preserves caller order and strict weak order on excluded hosts with mixed nil/non-nil loads.
	low, high := 0.1, 0.2
	linked := []LinkedHost{
		{Host: "multica-worker-1", LoadPerCPU: &high},
		{Host: "omi-mac-mini", LoadPerCPU: nil},
		{Host: "omi-control-01", LoadPerCPU: &low},
	}
	directives := buildOverrideDirectives([]RouteOverride{
		{Action: OverrideActionExclude, Target: "multica-worker-1"},
		{Action: OverrideActionExclude, Target: "omi-mac-mini"},
		{Action: OverrideActionExclude, Target: "omi-control-01"},
	})
	ranked, err := rankLinkedHosts(linked, "m1-mac-studio", nil, profile, directives)
	if err != nil || len(ranked) != 3 || ranked[0].Host != "multica-worker-1" || ranked[1].Host != "omi-mac-mini" || ranked[2].Host != "omi-control-01" {
		t.Fatalf("excluded host ranking broke caller order: %+v err=%v", ranked, err)
	}
}

func TestCapabilitiesOfCaseVariantDeterminism(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	makeProfile := func(thisHost string, hostCaps map[string][]string) config.Profile {
		p := testRoutingProfile(false)
		p.Route = &config.Route{ThisHost: thisHost}
		p.RoutingPolicy.HostCapabilities = hostCaps
		p.RoutingPolicy.StatePools["local_mac"] = config.StatePoolPolicy{
			Priority: []string{"local"},
			Requires: []string{"macos"},
		}
		return p
	}

	// Repeated runs guard against Go's randomized map iteration order.
	for i := 0; i < 100; i++ {
		caps := map[string][]string{
			"worker-1": {"macos"},
			"WORKER-1": {},
		}
		// Exact match "worker-1" always satisfies "macos".
		res, err := Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI}, makeProfile("worker-1", caps), nil, nil, nil, now)
		if err != nil || res.Placement != "local" || res.Host != "worker-1" {
			t.Fatalf("iter %d exact worker-1 failed: res=%+v err=%v", i, res, err)
		}

		// Exact match "WORKER-1" always lacks "macos".
		if res, err := Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI}, makeProfile("WORKER-1", caps), nil, nil, nil, now); err == nil {
			t.Fatalf("iter %d exact WORKER-1 unexpectedly resolved: %+v", i, res)
		}

		// Explicit host exact matches behave identically.
		res, err = Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI, Host: "worker-1"}, makeProfile("other", caps), nil, nil, nil, now)
		if err != nil || res.Host != "worker-1" {
			t.Fatalf("iter %d explicit worker-1 failed: res=%+v err=%v", i, res, err)
		}
		if res, err := Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI, Host: "WORKER-1"}, makeProfile("other", caps), nil, nil, nil, now); err == nil {
			t.Fatalf("iter %d explicit WORKER-1 unexpectedly resolved: %+v", i, res)
		}

		// Ambiguous case-folded lookup ("Worker-1") fails deterministically with sorted keys.
		_, err = Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI}, makeProfile("Worker-1", caps), nil, nil, nil, now)
		if err == nil || !strings.Contains(err.Error(), "ambiguous host_capabilities") || !strings.Contains(err.Error(), "WORKER-1, worker-1") {
			t.Fatalf("iter %d ambiguous local lookup err=%v, want deterministic sorted ambiguity error", i, err)
		}
		_, err = Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI, Host: "Worker-1"}, makeProfile("other", caps), nil, nil, nil, now)
		if err == nil || !strings.Contains(err.Error(), "ambiguous host_capabilities") || !strings.Contains(err.Error(), "WORKER-1, worker-1") {
			t.Fatalf("iter %d ambiguous explicit lookup err=%v, want deterministic sorted ambiguity error", i, err)
		}

		// Single case-folded match succeeds deterministically.
		single := map[string][]string{"worker-1": {"macos"}}
		res, err = Resolve(ResolveRequest{Work: "coding", State: "local_mac", Mode: ResolveModeCLI}, makeProfile("Worker-1", single), nil, nil, nil, now)
		if err != nil || res.Placement != "local" || res.Host != "Worker-1" {
			t.Fatalf("iter %d single case-folded lookup failed: res=%+v err=%v", i, res, err)
		}

		// knownHost / rankLinkedHosts rejects ambiguous case-folded entries deterministically.
		_, err = rankLinkedHosts([]LinkedHost{{Host: "Worker-1"}}, "other", nil, makeProfile("other", caps), overrideDirectives{})
		if err == nil || !strings.Contains(err.Error(), "ambiguous host_capabilities") || !strings.Contains(err.Error(), "WORKER-1, worker-1") {
			t.Fatalf("iter %d ambiguous linked host err=%v", i, err)
		}
	}
}

func TestApplyCapacityOverridesAndResolveHonorHarnessAliasesWithPrecedence(t *testing.T) {
	// cursor-agent alias vs cursor provider: account > pool > cursor-agent > cursor.
	ovProv := RouteOverride{Action: OverrideActionReserve, Target: "cursor", Ceiling: new(0.60)}
	ovAlias := RouteOverride{Action: OverrideActionReserve, Target: "cursor-agent", Ceiling: new(0.75)}
	ovPool := RouteOverride{Action: OverrideActionReserve, Target: "work", Ceiling: new(0.85)}
	ovAcct := RouteOverride{Action: OverrideActionReserve, Target: "cursor-1", Ceiling: new(0.92)}

	c := capacity.Candidate{Account: "cursor-1", Provider: "cursor", RoutingMode: capacity.RoutingModeExplicitOnly}
	ApplyCapacityOverrides(&c, "work", "cursor", []RouteOverride{ovProv, ovAlias}, "cursor-agent")
	if c.CeilingOverride == nil || *c.CeilingOverride != 0.75 {
		t.Fatalf("alias ceiling should beat provider: %+v", c)
	}
	c = capacity.Candidate{Account: "cursor-1", Provider: "cursor"}
	ApplyCapacityOverrides(&c, "work", "cursor", []RouteOverride{ovProv, ovAlias, ovPool}, "cursor-agent")
	if c.CeilingOverride == nil || *c.CeilingOverride != 0.85 {
		t.Fatalf("pool ceiling should beat alias: %+v", c)
	}
	c = capacity.Candidate{Account: "cursor-1", Provider: "cursor"}
	ApplyCapacityOverrides(&c, "work", "cursor", []RouteOverride{ovProv, ovAlias, ovPool, ovAcct}, "cursor-agent")
	if c.CeilingOverride == nil || *c.CeilingOverride != 0.92 {
		t.Fatalf("account ceiling should beat pool: %+v", c)
	}

	// claude-code canonical harness vs claude provider/alias: claude-code beats claude.
	cClaude := capacity.Candidate{Account: "claude-1", Provider: "claude"}
	ApplyCapacityOverrides(&cClaude, "ui", "claude-code", []RouteOverride{
		{Action: OverrideActionReserve, Target: "claude", Ceiling: new(0.60)},
		{Action: OverrideActionReserve, Target: "claude-code", Ceiling: new(0.80)},
	}, "claude")
	if cClaude.CeilingOverride == nil || *cClaude.CeilingOverride != 0.80 {
		t.Fatalf("canonical harness claude-code should beat provider claude: %+v", cClaude)
	}

	// Resolve honors --pin and --exclude targeting configured alias "cursor-agent".
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	p := testRoutingProfile(false)
	p.Capacity.Pools["mixed"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "codex", Model: "gpt-5.4", Account: "codex"},
			{Harness: "cursor-agent", Model: "cursor-grok-4.6-high", Account: "cursor-1"},
		},
	}
	p.RoutingPolicy.WorkTypes["mixed_work"] = config.WorkTypePolicy{Pools: []string{"mixed"}, TaskLength: "long"}

	res, err := Resolve(ResolveRequest{Work: "mixed_work", State: "local_dirty", Mode: ResolveModeCLI}, p, nil, []RouteOverride{
		{ID: "ov-pin", Action: OverrideActionPin, Target: "cursor-agent", ExpiresAt: &exp},
	}, nil, now)
	if err != nil || res.Account != "cursor-1" || res.Harness != "cursor" {
		t.Fatalf("Resolve pin cursor-agent = %+v err=%v", res, err)
	}

	res, err = Resolve(ResolveRequest{Work: "mixed_work", State: "local_dirty", Mode: ResolveModeCLI}, p, nil, []RouteOverride{
		{ID: "ov-excl", Action: OverrideActionExclude, Target: "cursor-agent", ExpiresAt: &exp},
	}, nil, now)
	if err != nil || res.Account != "codex" || len(res.Considered) != 1 {
		t.Fatalf("Resolve exclude cursor-agent = %+v err=%v", res, err)
	}
}

func TestScorePoolSetAliasPinPreservesMatchingPool(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour)
	p := testRoutingProfile(false)
	p.RoutingPolicy.Accounts["cursor-1"] = config.AccountPolicy{RoutingMode: capacity.RoutingModeExplicitOnly}
	p.Capacity.Pools["pool-canonical"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor", Model: "cursor-grok-4.6-high", Account: "cursor-1"},
		},
	}
	p.Capacity.Pools["pool-alias"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor-agent", Model: "cursor-grok-4.6-high", Account: "cursor-1"},
		},
	}
	p.RoutingPolicy.WorkTypes["shared_work"] = config.WorkTypePolicy{
		Pools:      []string{"pool-canonical", "pool-alias"},
		TaskLength: "long",
	}
	p.RoutingPolicy.WorkTypes["canonical_only_work"] = config.WorkTypePolicy{
		Pools:      []string{"pool-canonical"},
		TaskLength: "long",
	}

	pin := []RouteOverride{{ID: "ov-pin-alias", Action: OverrideActionPin, Target: "cursor-agent", ExpiresAt: &exp}}
	// Both pools listed: pool-alias matched the alias pin, so it must win over pool-canonical.
	res, err := Resolve(ResolveRequest{Work: "shared_work", State: "local_dirty", Mode: ResolveModeCLI}, p, nil, pin, nil, now)
	if err != nil || res.Pool != "pool-alias" || res.Account != "cursor-1" {
		t.Fatalf("shared_work pin cursor-agent = %+v err=%v, want pool-alias/cursor-1", res, err)
	}

	// Out-of-pool alias pin via appendOverriddenEntries must also replace pool-canonical with pool-alias.
	res, err = Resolve(ResolveRequest{Work: "canonical_only_work", State: "local_dirty", Mode: ResolveModeCLI}, p, nil, pin, nil, now)
	if err != nil || res.Pool != "pool-alias" || res.Account != "cursor-1" {
		t.Fatalf("canonical_only_work out-of-pool pin cursor-agent = %+v err=%v, want pool-alias/cursor-1", res, err)
	}
}

func TestResolveT3FallbackDoesNotRestoreExcludedAliasInstance(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour)
	p := testRoutingProfile(false)
	p.Capacity.Pools["cursor_only"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor-agent", Model: "cursor-grok-4.6-high", Account: "cursor-1"},
		},
	}
	p.RoutingPolicy.WorkTypes["cursor_work"] = config.WorkTypePolicy{
		Pools:      []string{"cursor_only"},
		TaskLength: "long",
	}
	excl := []RouteOverride{{ID: "ov-excl-alias", Action: OverrideActionExclude, Target: "cursor-agent", ExpiresAt: &exp}}

	// Single excluded instance: T3 fallback must fail closed rather than resurrecting cursor.
	if res, err := Resolve(ResolveRequest{Work: "cursor_work", State: "code_only", Mode: ResolveModeT3, Instances: []string{"cursor"}}, p, nil, excl, nil, now); err == nil {
		t.Fatalf("excluded cursor instance was resurrected by T3 synthesis: %+v", res)
	}

	// Mixed excluded + unconfigured instances: skip excluded cursor, synthesize unconfigured codex.
	res, err := Resolve(ResolveRequest{Work: "cursor_work", State: "code_only", Mode: ResolveModeT3, Instances: []string{"cursor", "codex"}}, p, nil, excl, nil, now)
	if err != nil || res.Account != "codex" || res.T3ProviderInstanceID != "codex" {
		t.Fatalf("mixed T3 synthesis = %+v err=%v, want codex", res, err)
	}

	// Alias exclusion defined only in another pool (outside the work type's pools)
	// must still prevent T3 synthesis from resurrecting cursor.
	p.RoutingPolicy.WorkTypes["codex_only_work"] = config.WorkTypePolicy{
		Pools:      []string{"fast_cli"},
		TaskLength: "long",
	}
	if res, err := Resolve(ResolveRequest{Work: "codex_only_work", State: "code_only", Mode: ResolveModeT3, Instances: []string{"cursor"}}, p, nil, excl, nil, now); err == nil {
		t.Fatalf("cross-pool excluded cursor instance was resurrected by T3 synthesis: %+v", res)
	}
	// Local alias exclusion ("agy") must still prevent T3 synthesis from resurrecting antigravity.
	agyExcl := []RouteOverride{{ID: "ov-excl-agy", Action: OverrideActionExclude, Target: "agy", ExpiresAt: &exp}}
	if res, err := Resolve(ResolveRequest{Work: "codex_only_work", State: "code_only", Mode: ResolveModeT3, Instances: []string{"antigravity"}}, p, nil, agyExcl, nil, now); err == nil {
		t.Fatalf("excluded local agy alias was resurrected by T3 synthesis: %+v", res)
	}

	// Excluding a cloud-only harness ("antigravity-cloud", "claude-cloud", "codex-cloud")
	// must NOT exclude the corresponding local T3 instance even when cloud pools are configured.
	pWithCloud := testRoutingProfile(true)
	pWithCloud.Capacity.Pools["cloud-antigravity"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "antigravity-cloud", Model: "gemini-4-neon-high", Account: "antigravity"},
		},
	}
	pWithCloud.RoutingPolicy.WorkTypes["codex_only_work"] = config.WorkTypePolicy{
		Pools:      []string{"fast_cli"},
		CloudPools: []string{"cloud-antigravity"},
		TaskLength: "long",
	}
	cloudExcl := []RouteOverride{{ID: "ov-excl-agy-cloud", Action: OverrideActionExclude, Target: "antigravity-cloud", ExpiresAt: &exp}}
	res, err = Resolve(ResolveRequest{Work: "codex_only_work", State: "code_only", Mode: ResolveModeT3, Instances: []string{"antigravity"}}, pWithCloud, nil, cloudExcl, nil, now)
	if err != nil || res.Account != "antigravity" || res.T3ProviderInstanceID != "antigravity" || res.Harness != "antigravity" {
		t.Fatalf("excluding antigravity-cloud wrongly excluded local T3 antigravity: res=%+v err=%v", res, err)
	}
}

func TestT3SynthTargetKeysAndPinLimitPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour)
	reset := now.Add(24 * time.Hour)

	// 1. t3SynthTargetKeys keeps harness names before generic provider and omits *-cloud.
	for _, tc := range []struct {
		acct, inst, provider string
		want                 []string
	}{
		{"cursor-1", "cursor", "cursor", []string{"cursor-1", "cursor-agent", "cursor"}},
		{"claude-1", "claudeAgent", "claude", []string{"claude-1", "claudeagent", "claude-code", "claude"}},
		{"antigravity", "antigravity", "gemini", []string{"antigravity", "agy", "gemini"}},
		{"codex-2", "codex_2", "codex", []string{"codex-2", "codex_2", "codex"}},
	} {
		got := t3SynthTargetKeys(tc.acct, tc.inst, tc.provider)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("t3SynthTargetKeys(%q,%q,%q) = %v, want %v", tc.acct, tc.inst, tc.provider, got, tc.want)
		}
	}

	// 2. Pinning antigravity-cloud (or claude-cloud / codex-cloud) must NOT pin local T3 antigravity.
	p := testRoutingProfile(true)
	p.Capacity.Pools["cloud-antigravity"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "antigravity-cloud", Model: "gemini-4-neon-high", Account: "antigravity"},
		},
	}
	p.RoutingPolicy.WorkTypes["synth_work"] = config.WorkTypePolicy{
		Pools:      []string{"fast_cli"},
		CloudPools: []string{"cloud-antigravity"},
		TaskLength: "long",
	}
	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "antigravity", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.90, ResetsAt: &reset}}},
			{ID: "claude-1", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &reset}}},
			{ID: "cursor-1", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.50, ResetsAt: &reset}}},
		},
	}
	pinCloud := []RouteOverride{{ID: "ov-pin-agy-cloud", Action: OverrideActionPin, Target: "antigravity-cloud", ExpiresAt: &exp}}
	res, err := Resolve(ResolveRequest{
		Work:      "synth_work",
		State:     "code_only",
		Mode:      ResolveModeT3,
		Instances: []string{"antigravity", "claudeAgent"},
	}, p, facts, pinCloud, nil, now)
	if err != nil || res.Account != "claude-1" || res.T3ProviderInstanceID != "claudeAgent" {
		t.Fatalf("pinning antigravity-cloud wrongly selected local T3 antigravity: res=%+v err=%v", res, err)
	}

	// 3. Harness-specific reserve limits beat generic provider limits in T3 synthesis
	// (including cursor-agent > cursor when inst == "cursor", claude-code > claude, agy > gemini).
	for _, tc := range []struct {
		name     string
		inst     string
		provider string
		harness  string
	}{
		{"cursor", "cursor", "cursor", "cursor-agent"},
		{"claude", "claudeAgent", "claude", "claude-code"},
		{"antigravity", "antigravity", "gemini", "agy"},
	} {
		t.Run("t3_synth_limit_"+tc.name, func(t *testing.T) {
			overrides := []RouteOverride{
				{ID: "ov-prov", Action: OverrideActionReserve, Target: tc.provider, Ceiling: new(0.60), ExpiresAt: &exp},
				{ID: "ov-harn", Action: OverrideActionReserve, Target: tc.harness, Ceiling: new(0.82), ExpiresAt: &exp},
			}
			got, err := Resolve(ResolveRequest{
				Work:      "synth_work",
				State:     "code_only",
				Mode:      ResolveModeT3,
				Instances: []string{tc.inst},
			}, p, facts, overrides, nil, now)
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.name, err)
			}
			if got.EffectiveCeiling != 0.82 {
				t.Fatalf("t3 synth ceiling for %s = %v, want 0.82 (harness %q must beat provider %q)", tc.name, got.EffectiveCeiling, tc.harness, tc.provider)
			}
		})
	}

	// 4. Pin specificity precedence: harness distinct from provider beats generic provider,
	// while a single provider-wide `--pin codex` still keeps both codex and codex-2 eligible.
	pPin := testRoutingProfile(false)
	pPin.Capacity.Pools["pool-canonical"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor", Model: "cursor-grok-4.6-high", Account: "cursor-1"},
		},
	}
	pPin.Capacity.Pools["pool-alias"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor-agent", Model: "cursor-grok-4.6-high", Account: "cursor-1"},
		},
	}
	pPin.RoutingPolicy.WorkTypes["cursor_shared"] = config.WorkTypePolicy{
		Pools:      []string{"pool-canonical", "pool-alias"},
		TaskLength: "long",
	}
	bothPins := []RouteOverride{
		{ID: "ov-pin-prov", Action: OverrideActionPin, Target: "cursor", ExpiresAt: &exp},
		{ID: "ov-pin-alias", Action: OverrideActionPin, Target: "cursor-agent", ExpiresAt: &exp},
	}
	res, err = Resolve(ResolveRequest{Work: "cursor_shared", State: "local_dirty", Mode: ResolveModeCLI}, pPin, nil, bothPins, nil, now)
	if err != nil || res.Pool != "pool-alias" {
		t.Fatalf("harness pin should beat provider pin during dedup: res=%+v err=%v", res, err)
	}

	codexFacts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.85, ResetsAt: &reset}}},
			{ID: "codex-2", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &reset}}},
		},
	}
	pinCodex := []RouteOverride{{ID: "ov-pin-codex", Action: OverrideActionPin, Target: "codex", ExpiresAt: &exp}}
	res, err = Resolve(ResolveRequest{Work: "coding", State: "local_dirty", Mode: ResolveModeCLI}, pPin, codexFacts, pinCodex, nil, now)
	seenAccounts := map[string]bool{}
	for _, c := range res.Considered {
		seenAccounts[c.Account] = true
	}
	if err != nil || !seenAccounts["codex"] || !seenAccounts["codex-2"] || len(seenAccounts) != 2 || res.Account != "codex-2" {
		t.Fatalf("provider-wide pin codex should keep both codex and codex-2: res=%+v err=%v", res, err)
	}
	pinCodexAndTwo := append(pinCodex, RouteOverride{ID: "ov-pin-codex2", Action: OverrideActionPin, Target: "codex-2", ExpiresAt: &exp})
	codexFactsFlip := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "codex", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &reset}}},
			{ID: "codex-2", Windows: []capacity.Window{{Name: "weekly", UsedRatio: 0.80, ResetsAt: &reset}}},
		},
	}
	res, err = Resolve(ResolveRequest{Work: "coding", State: "local_dirty", Mode: ResolveModeCLI}, pPin, codexFactsFlip, pinCodexAndTwo, nil, now)
	seenAccounts = map[string]bool{}
	for _, c := range res.Considered {
		seenAccounts[c.Account] = true
	}
	if err != nil || len(seenAccounts) != 1 || !seenAccounts["codex-2"] || res.Account != "codex-2" {
		t.Fatalf("account pin codex-2 should beat generic pin codex: res=%+v err=%v", res, err)
	}
}

func TestQualityStrictPoolOrderPreservedAfterPreferDedupReplacement(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour)
	p := testRoutingProfile(false)
	p.Capacity.Pools["pool_a"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "codex", Model: "gpt-5.4", Effort: "high", Account: "shared-acct"},
			{Harness: "codex", Model: "gpt-5.4", Effort: "medium", Account: "acct-a"},
		},
	}
	p.Capacity.Pools["pool_b"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "codex", Model: "gpt-5.4", Effort: "high", Account: "shared-acct"},
			{Harness: "codex", Model: "gpt-5.4", Effort: "medium", Account: "acct-b"},
		},
	}
	p.RoutingPolicy.WorkTypes["strict_work"] = config.WorkTypePolicy{
		Pools:         []string{"pool_a", "pool_b"},
		TaskLength:    "long",
		QualityStrict: true,
	}
	// shared-acct is over ceiling (ineligible), while both acct-a (pool_a) and acct-b (pool_b) are eligible.
	// Preferring pool_b's alias replaces shared-acct in-place with poolOrder=1, which must NOT invert pool_a ahead of pool_b.
	in24h := now.Add(24 * time.Hour)
	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{ID: "shared-acct", Windows: []capacity.Window{{Name: "5h", UsedRatio: 0.99, ResetsAt: &in24h}}},
			{ID: "acct-a", Windows: []capacity.Window{{Name: "5h", UsedRatio: 0.50, ResetsAt: &in24h}}},
			{ID: "acct-b", Windows: []capacity.Window{{Name: "5h", UsedRatio: 0.10, ResetsAt: &in24h}}},
		},
	}
	p.Capacity.Pools["pool_a"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor", Model: "m1", Effort: "high", Account: "shared-acct"},
			{Harness: "codex", Model: "gpt-5.4", Effort: "medium", Account: "acct-a"},
		},
	}
	p.Capacity.Pools["pool_b"] = config.CapacityPool{
		Candidates: []config.CapacityCandidate{
			{Harness: "cursor-agent", Model: "m1", Effort: "high", Account: "shared-acct"},
			{Harness: "codex", Model: "gpt-5.4", Effort: "medium", Account: "acct-b"},
		},
	}
	aliasPrefer := []RouteOverride{{ID: "ov-prefer-alias", Action: OverrideActionPrefer, Target: "cursor-agent", ExpiresAt: &exp}}
	res, err := Resolve(ResolveRequest{Work: "strict_work", State: "code_only", Mode: ResolveModeCLI}, p, facts, aliasPrefer, nil, now)
	if err != nil {
		t.Fatalf("Resolve with alias prefer failed: %v", err)
	}
	if res.Pool != "pool_a" || res.Account != "acct-a" {
		t.Fatalf("strict pool priority inverted: got pool=%q account=%q, want pool_a / acct-a", res.Pool, res.Account)
	}
}

func TestKnownHostExactPrecedenceOverCaseFoldedThisHost(t *testing.T) {
	p := testRoutingProfile(false)
	p.Route = &config.Route{
		ThisHost: "Studio",
		Hosts: map[string]string{
			"studio": "worker-studio",
			"BoxA":   "host-a",
			"boxa":   "host-b",
		},
	}
	p.RoutingPolicy.HostCapabilities = map[string][]string{
		"Studio":        {"macos"},
		"worker-studio": {"linux"},
	}

	for i := 0; i < 100; i++ {
		// Exact route.hosts alias "studio" must beat case-folded ThisHost "Studio".
		host, ok, err := knownHost("studio", p)
		if err != nil || !ok || host != "worker-studio" {
			t.Fatalf("iter %d knownHost(studio) = (%q, %v, %v), want (worker-studio, true, nil)", i, host, ok, err)
		}
		// Exact ThisHost "Studio" still returns "Studio".
		host, ok, err = knownHost("Studio", p)
		if err != nil || !ok || host != "Studio" {
			t.Fatalf("iter %d knownHost(Studio) = (%q, %v, %v), want (Studio, true, nil)", i, host, ok, err)
		}
		// Case-folded "STUDIO" still resolves to ThisHost when no exact match exists.
		host, ok, err = knownHost("STUDIO", p)
		if err != nil || !ok || host != "Studio" {
			t.Fatalf("iter %d knownHost(STUDIO) = (%q, %v, %v), want (Studio, true, nil)", i, host, ok, err)
		}
		// Ambiguous case-folded route.hosts lookup fails deterministically with sorted IDs.
		_, _, err = knownHost("Boxa", p)
		if err == nil || !strings.Contains(err.Error(), "ambiguous route.hosts") || !strings.Contains(err.Error(), "host-a, host-b") {
			t.Fatalf("iter %d knownHost(Boxa) err = %v, want deterministic ambiguity error", i, err)
		}
	}
}

func TestResolveLoadPreferenceOnlyAffectsPortableCLI(t *testing.T) {
	profile := testRoutingProfile(true)
	profile.RoutingPolicy.StatePools["code_only"] = config.StatePoolPolicy{Priority: []string{"local", "cloud"}}
	for _, tc := range []struct {
		mode, state, host string
		busy              bool
		want              string
	}{
		{"cli", "code_only", "", false, "local"},
		{"cli", "code_only", "", true, "cloud"},
		{"cli", "code_only", "local", true, "local"},
		{"cli", "local_dirty", "", true, "local"},
		{"multica", "code_only", "", true, "local"},
		{"t3", "code_only", "", true, "local"},
	} {
		res, err := Resolve(ResolveRequest{Work: "coding", Repo: "owner/repo", Mode: tc.mode, State: tc.state, Host: tc.host, PreferCloud: tc.busy}, profile, nil, nil, nil, time.Unix(1, 0))
		if err != nil || res.Placement != tc.want {
			t.Fatalf("%+v: got %s, err %v", tc, res.Placement, err)
		}
	}
}

func TestResolveLocalCapabilitiesDeclaredOnAlias(t *testing.T) {
	p := testRoutingProfile(false)
	p.RoutingPolicy.HostCapabilities = map[string][]string{"studio": {"macos"}}
	p.RoutingPolicy.StatePools["local_build"] = config.StatePoolPolicy{Priority: []string{"local"}, Requires: []string{"xcode"}}
	for _, host := range []string{"", "studio", "local", p.Route.ThisHost} {
		req := ResolveRequest{Mode: ResolveModeCLI, Work: "coding", State: "local_build", Host: host}
		if got, err := Resolve(req, p, nil, nil, nil, time.Time{}); err == nil {
			t.Fatalf("host %q bypassed missing xcode: %+v", host, got)
		}
	}
	p.RoutingPolicy.HostCapabilities["studio"] = []string{"macos", "xcode"}
	got, err := Resolve(ResolveRequest{Mode: ResolveModeCLI, Work: "coding", State: "local_build", Host: "studio"}, p, nil, nil, nil, time.Time{})
	if err != nil || got.Host != p.Route.ThisHost {
		t.Fatalf("host %q, err %v", got.Host, err)
	}
}

func TestResolvePoolMiss(t *testing.T) {
	p := testRoutingProfile(true)
	policy := p.RoutingPolicy
	work := policy.WorkTypes["coding"]
	work.Pools = []string{"missing"}
	policy.WorkTypes["coding"] = work
	now := time.Now().UTC()
	req := ResolveRequest{Work: "coding", State: "code_only", Mode: ResolveModeCLI, Repo: "owner/repo"}
	facts := &capacity.Facts{SchemaVersion: 1, GeneratedAt: now}
	reset := now.Add(72 * time.Hour)
	for _, id := range []string{"codex", "codex-2", "claude-1", "claude-2"} {
		facts.Accounts = append(facts.Accounts, capacity.Account{ID: id, Windows: []capacity.Window{{Name: "weekly", UsedRatio: 1, ResetsAt: &reset}}})
	}
	for _, tiers := range [][]string{{"local", "cloud"}, {"cloud", "local"}, {"cloud", "worker_vm"}} {
		policy.StatePools["code_only"] = config.StatePoolPolicy{Priority: tiers}
		got, err := Resolve(req, p, facts, nil, nil, now)
		if err != nil || got.Placement != "cloud" || got.Pool == "" {
			t.Errorf("%v: placement=%s pool=%s err=%v", tiers, got.Placement, got.Pool, err)
		}
	}
	req.Host = p.Route.ThisHost
	if got, err := Resolve(req, p, facts, nil, nil, now); err == nil {
		t.Errorf("explicit host selected %s with pool %s", got.Placement, got.Pool)
	}
}
