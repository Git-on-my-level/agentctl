package capacity

import (
	"math"
	"testing"
	"time"
)

func ptrFloat(v float64) *float64 { return &v }

func TestDynamicCeilingBaseAndFinalDrainRamp(t *testing.T) {
	scoring := DefaultScoringPolicy()

	// Far from reset (48h): base_ceiling_long = 0.95, base_ceiling_short = 0.98.
	expiry := testNow.Add(7 * 24 * time.Hour) // A banked credit does not change default ceilings.
	far := testNow.Add(48 * time.Hour)
	if got, unlocked := DynamicCeiling(scoring, &far, 1, &expiry, testNow); got != 0.95 || unlocked {
		t.Fatalf("far long ceiling=%v unlocked=%v want 0.95 false", got, unlocked)
	}
	shortScoring := scoring
	shortScoring.TaskLength = TaskLengthShort
	if got, unlocked := DynamicCeiling(shortScoring, &far, 1, &expiry, testNow); got != 0.98 || unlocked {
		t.Fatalf("far short ceiling=%v unlocked=%v want 0.98 false", got, unlocked)
	}

	// Boundary at 6h: still base ceiling 0.95.
	at6h := testNow.Add(6 * time.Hour)
	if got, _ := DynamicCeiling(scoring, &at6h, 0, nil, testNow); got != 0.95 {
		t.Fatalf("at 6h ceiling=%v want 0.95", got)
	}
	// Midpoint at 3h: linear ramp halfway from 0.95 to 0.99 = 0.97.
	at3h := testNow.Add(3 * time.Hour)
	if got, unlocked := DynamicCeiling(scoring, &at3h, 1, &expiry, testNow); got != 0.97 || unlocked {
		t.Fatalf("at 3h ceiling=%v want 0.97", got)
	}
	// At 1.5h: 75% of ramp -> 0.98.
	at90m := testNow.Add(90 * time.Minute)
	if got, _ := DynamicCeiling(scoring, &at90m, 0, nil, testNow); got != 0.98 {
		t.Fatalf("at 1.5h ceiling=%v want 0.98", got)
	}
	// Short task at 3h: halfway from 0.98 to 0.99 = 0.985.
	if got, _ := DynamicCeiling(shortScoring, &at3h, 0, nil, testNow); got != 0.985 {
		t.Fatalf("short at 3h ceiling=%v want 0.985", got)
	}

	// Verify Select uses the ramped ceiling: 0.965 is over 0.95 far from reset,
	// but eligible at 3h (ceiling 0.97).
	inFar := Input{
		Candidates: []Candidate{{Account: "codex-2"}, {Account: "codex"}},
		Facts: factsWith(
			Account{ID: "codex-2", Windows: []Window{{Name: "weekly", UsedRatio: 0.965, ResetsAt: &far}}},
			weekly("codex", 0.20),
		),
		Scoring: &scoring,
		MaxAge:  time.Hour,
		Now:     testNow,
	}
	gotFar := Select(inFar)
	if gotFar.Index != 1 || gotFar.Evaluations[0].Eligible || gotFar.Evaluations[0].EffectiveCeiling != 0.95 {
		t.Fatalf("far selection: %+v", gotFar)
	}

	inRamp := inFar
	inRamp.Facts = factsWith(
		Account{ID: "codex-2", Windows: []Window{{Name: "weekly", UsedRatio: 0.965, ResetsAt: &at3h}}},
		weekly("codex", 0.20),
	)
	gotRamp := Select(inRamp)
	if gotRamp.Index != 0 || !gotRamp.Evaluations[0].Eligible || gotRamp.Evaluations[0].EffectiveCeiling != 0.97 {
		t.Fatalf("ramp selection: %+v", gotRamp)
	}
}

func TestBankedResetUnlockLiftsCeilingToOne(t *testing.T) {
	scoring := DefaultScoringPolicy()
	scoring.BankedResetUnlockDays = 10
	farReset := testNow.Add(72 * time.Hour)
	expWithin := testNow.Add(7 * 24 * time.Hour)  // 7d <= 10d -> unlocked
	expBeyond := testNow.Add(80 * 24 * time.Hour) // 80d > 10d -> locked
	expPast := testNow.Add(-time.Hour)            // expired -> locked

	if got, unlocked := DynamicCeiling(scoring, &farReset, 1.0, &expWithin, testNow); got != 1.0 || !unlocked {
		t.Fatalf("within 10d: ceiling=%v unlocked=%v want 1.0 true", got, unlocked)
	}
	if got, unlocked := DynamicCeiling(scoring, &farReset, 2.0, &expBeyond, testNow); got != 0.95 || unlocked {
		t.Fatalf("beyond 10d: ceiling=%v unlocked=%v want 0.95 false", got, unlocked)
	}
	if got, unlocked := DynamicCeiling(scoring, &farReset, 1.0, &expPast, testNow); got != 0.95 || unlocked {
		t.Fatalf("past expiry: ceiling=%v unlocked=%v want 0.95 false", got, unlocked)
	}
	if got, unlocked := DynamicCeiling(scoring, &farReset, 0, &expWithin, testNow); got != 0.95 || unlocked {
		t.Fatalf("zero credits: ceiling=%v unlocked=%v want 0.95 false", got, unlocked)
	}

	// Unlock keeps codex-2 eligible at 0.95. Within the co-reset group,
	// codex still has more headroom.
	codexReset := testNow.Add(76 * time.Hour)
	facts := factsWith(
		Account{
			ID:                        "codex-2",
			Windows:                   []Window{{Name: "weekly", UsedRatio: 0.95, ResetsAt: &farReset}},
			ResetCreditsAvailable:     1.0,
			ResetCreditsNextExpiresAt: &expWithin,
		},
		Account{
			ID:      "codex",
			Windows: []Window{{Name: "weekly", UsedRatio: 0.39, ResetsAt: &codexReset}},
		},
	)
	got := Select(Input{
		Candidates: []Candidate{{Account: "codex-2"}, {Account: "codex"}},
		Facts:      facts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        testNow,
	})
	if got.Index != 1 || !got.Evaluations[0].Eligible || !got.Evaluations[0].BankedResetUnlocked || got.Evaluations[0].EffectiveCeiling != 1.0 {
		t.Fatalf("banked unlock should keep codex-2 eligible at 0.95: %+v", got)
	}

	// Exhausted account (1.00) must still be ineligible even when banked reset is unlocked.
	facts.Accounts[0].Windows[0].UsedRatio = 1.0
	gotExhausted := Select(Input{
		Candidates: []Candidate{{Account: "codex-2"}, {Account: "codex"}},
		Facts:      facts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        testNow,
	})
	if gotExhausted.Index != 1 || gotExhausted.Evaluations[0].Eligible || !gotExhausted.Evaluations[0].Exhausted {
		t.Fatalf("exhausted account must not win even with banked unlock: %+v", gotExhausted)
	}
}

func TestShortWindowCeilingSeparateVsPrimary(t *testing.T) {
	scoring := DefaultScoringPolicy()
	soon5h := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(72 * time.Hour)

	// claude-2 has weekly (0.40) and 5h (0.91 >= 0.90) -> ineligible due to 5h burst cap.
	facts := factsWith(
		Account{ID: "claude-2", Windows: []Window{
			{Name: "5h", UsedRatio: 0.91, ResetsAt: &soon5h},
			{Name: "weekly", UsedRatio: 0.40, ResetsAt: &weeklyReset},
		}},
		weekly("claude-1", 0.50),
	)
	got := Select(Input{
		Candidates: []Candidate{{Account: "claude-2"}, {Account: "claude-1"}},
		Facts:      facts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        testNow,
	})
	if got.Index != 1 || got.Evaluations[0].Eligible || got.Evaluations[0].Window != "5h" {
		t.Fatalf("5h burst cap should block claude-2: %+v", got)
	}

	// zai has ONLY a 5h window: it is treated as primary, so 0.92 < 0.95 is eligible.
	zaiFacts := factsWith(Account{ID: "zai", Windows: []Window{{Name: "5h", UsedRatio: 0.92, ResetsAt: &soon5h}}})
	gotZai := Select(Input{
		Candidates: []Candidate{{Account: "zai"}},
		Facts:      zaiFacts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        testNow,
	})
	if !gotZai.Evaluations[0].Eligible {
		t.Fatalf("5h-only account should use primary ceiling: %+v", gotZai)
	}
}

func TestExplicitOnlySkippedInAutoSelectionAndFallback(t *testing.T) {
	scoring := DefaultScoringPolicy()
	soon := testNow.Add(6 * time.Hour)
	late := testNow.Add(96 * time.Hour)

	// devin has earliest reset and lowest usage, but routing_mode=explicit_only skips it.
	facts := factsWith(
		Account{ID: "devin", Windows: []Window{{Name: "weekly", UsedRatio: 0.16, ResetsAt: &soon}}},
		Account{ID: "codex", Windows: []Window{{Name: "weekly", UsedRatio: 0.60, ResetsAt: &late}}},
	)
	got := Select(Input{
		Candidates: []Candidate{
			{Account: "devin", RoutingMode: RoutingModeExplicitOnly},
			{Account: "codex", RoutingMode: RoutingModeAuto},
		},
		Facts:   facts,
		Scoring: &scoring,
		MaxAge:  time.Hour,
		Now:     testNow,
	})
	if got.Index != 1 || !got.Evaluations[0].ExplicitOnly || got.Evaluations[0].Eligible {
		t.Fatalf("explicit_only account must be skipped: %+v", got)
	}

	// Even when all auto accounts are over ceiling, fallback must not leak onto explicit_only.
	facts.Accounts[1].Windows[0].UsedRatio = 0.97
	gotOver := Select(Input{
		Candidates: []Candidate{
			{Account: "devin", RoutingMode: RoutingModeExplicitOnly},
			{Account: "codex", RoutingMode: RoutingModeAuto},
		},
		Facts:   facts,
		Scoring: &scoring,
		MaxAge:  time.Hour,
		Now:     testNow,
	})
	if gotOver.Index != 1 || gotOver.Reason != ReasonAllOverThreshold {
		t.Fatalf("all-over fallback leaked onto explicit_only: %+v", gotOver)
	}

	// When explicitly requested (AllowExplicit: true), devin IS eligible and wins.
	gotExplicit := Select(Input{
		Candidates: []Candidate{
			{Account: "devin", RoutingMode: RoutingModeExplicitOnly, AllowExplicit: true},
			{Account: "codex", RoutingMode: RoutingModeAuto},
		},
		Facts:   facts,
		Scoring: &scoring,
		MaxAge:  time.Hour,
		Now:     testNow,
	})
	if gotExplicit.Index != 0 || !gotExplicit.Evaluations[0].Eligible || gotExplicit.Evaluations[0].ExplicitOnly {
		t.Fatalf("explicitly allowed account should win: %+v", gotExplicit)
	}

	// Pool containing only explicit_only candidates marks ReasonAllExplicitOnly.
	gotAllExplicit := Select(Input{
		Candidates: []Candidate{{Account: "devin", RoutingMode: RoutingModeExplicitOnly}},
		Facts:      facts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        testNow,
	})
	if gotAllExplicit.Reason != ReasonAllExplicitOnly || gotAllExplicit.Evaluations[0].Eligible {
		t.Fatalf("all explicit_only pool: %+v", gotAllExplicit)
	}
}

func TestCrossProviderStrandingTieBreakAndSameProviderEDF(t *testing.T) {
	scoring := DefaultScoringPolicy()
	scoring.QualityStrict = false

	// claude-2 resets in 10h at 90% used (projected ~0.957, strandedRate ~0.0043/h).
	// codex resets in 12h at 20% used (projected ~0.215, strandedRate ~0.065/h).
	// Cross-provider stranding should pick codex (higher stranded rate) even though claude-2 resets 2h sooner.
	in10h := testNow.Add(10 * time.Hour)
	in12h := testNow.Add(12 * time.Hour)
	in48h := testNow.Add(48 * time.Hour)
	facts := factsWith(
		Account{ID: "claude-2", Windows: []Window{{Name: "weekly", UsedRatio: 0.90, ResetsAt: &in10h}}},
		Account{ID: "claude-1", Windows: []Window{{Name: "weekly", UsedRatio: 0.10, ResetsAt: &in48h}}},
		Account{ID: "codex", Windows: []Window{{Name: "weekly", UsedRatio: 0.20, ResetsAt: &in12h}}},
	)
	got := Select(Input{
		Candidates: []Candidate{
			{Account: "claude-2", Provider: "claude"},
			{Account: "claude-1", Provider: "claude"},
			{Account: "codex", Provider: "codex"},
		},
		Facts:   facts,
		Scoring: &scoring,
		MaxAge:  time.Hour,
		Now:     testNow,
	})
	if got.Index != 2 || got.Reason != ReasonCrossProviderStranding {
		t.Fatalf("expected codex to win cross-provider stranding: %+v", got)
	}
	if got.Evaluations[2].StrandedRate <= got.Evaluations[0].StrandedRate {
		t.Fatalf("expected codex strandedRate (%v) > claude-2 (%v)", got.Evaluations[2].StrandedRate, got.Evaluations[0].StrandedRate)
	}

	// Within the SAME provider (claude-2 vs claude-1), EDF drain-before-reset is preserved:
	// claude-2 resets in 10h vs claude-1 in 48h, so claude-2 wins even though claude-1 has higher strandedRate!
	gotSameProvider := Select(Input{
		Candidates: []Candidate{
			{Account: "claude-1", Provider: "claude"},
			{Account: "claude-2", Provider: "claude"},
		},
		Facts:   facts,
		Scoring: &scoring,
		MaxAge:  time.Hour,
		Now:     testNow,
	})
	if gotSameProvider.Index != 1 || gotSameProvider.Reason != ReasonDrainBeforeReset {
		t.Fatalf("same-provider selection must preserve EDF: %+v", gotSameProvider)
	}

	// Disable co-reset and cross-provider stranding to isolate strict EDF.
	strict := scoring
	strict.CoResetHours = 0
	strict.QualityStrict = true
	gotStrict := Select(Input{
		Candidates: []Candidate{
			{Account: "claude-2", Provider: "claude"},
			{Account: "codex", Provider: "codex"},
		},
		Facts:   facts,
		Scoring: &strict,
		MaxAge:  time.Hour,
		Now:     testNow,
	})
	if gotStrict.Index != 0 || gotStrict.Reason != ReasonDrainBeforeReset {
		t.Fatalf("quality_strict=true should use EDF, not cross-provider stranding: %+v", gotStrict)
	}
}

func TestFactsDecodeResetCreditsAndProjectedAtReset(t *testing.T) {
	body := []byte(`{
		"schema_version": 1,
		"generated_at": "2026-12-18T18:26:10Z",
		"accounts": [
			{
				"id": "codex-2",
				"windows": [{"name": "weekly", "used_ratio": 0.50, "resets_at": "2026-12-21T19:51:41Z", "projected_at_reset": 0.65}],
				"reset_credits_available": 2.0,
				"reset_credits_next_expires_at": "2026-12-26T06:03:48Z"
			}
		]
	}`)
	facts, err := DecodeFacts(body)
	if err != nil {
		t.Fatalf("DecodeFacts failed: %v", err)
	}
	acct := facts.Accounts[0]
	if acct.ResetCreditsAvailable != 2.0 || acct.ResetCreditsNextExpiresAt == nil {
		t.Fatalf("unexpected account credits: %+v", acct)
	}
	if acct.Windows[0].ProjectedAtReset == nil || *acct.Windows[0].ProjectedAtReset != 0.65 {
		t.Fatalf("unexpected projected_at_reset: %+v", acct.Windows[0])
	}

	// Verify explicit projected_at_reset is used in StrandedRate = (1 - 0.65) / max(hours, 1.0).
	now := facts.GeneratedAt
	scoring := DefaultScoringPolicy()
	got := Select(Input{
		Candidates: []Candidate{{Account: "codex-2"}},
		Facts:      &facts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        now,
	})
	hours := acct.Windows[0].ResetsAt.Sub(now).Hours()
	wantRate := (1.0 - 0.65) / math.Max(hours, 1.0)
	if math.Abs(got.Evaluations[0].StrandedRate-wantRate) > 1e-9 {
		t.Fatalf("strandedRate=%v want %v", got.Evaluations[0].StrandedRate, wantRate)
	}

	// Verify CeilingOverride works.
	gotOverride := Select(Input{
		Candidates: []Candidate{{Account: "codex-2", CeilingOverride: ptrFloat(0.45)}},
		Facts:      &facts,
		Scoring:    &scoring,
		MaxAge:     time.Hour,
		Now:        now,
	})
	if gotOverride.Evaluations[0].EffectiveCeiling != 0.45 || gotOverride.Evaluations[0].Eligible {
		t.Fatalf("ceiling override not respected: %+v", gotOverride.Evaluations[0])
	}
}

func TestReservedDynamicCeiling(t *testing.T) {
	s := DefaultScoringPolicy()
	c := Candidate{ReservePerDay: 0.10}
	for _, tc := range []struct {
		hours int
		want  float64
	}{
		{240, 0}, {168, 0.25}, {48, 0.75}, {6, 0.925}, {3, 0.9575}, {0, 0.99},
	} {
		reset := testNow.Add(time.Duration(tc.hours) * time.Hour)
		if got, _ := c.DynamicCeiling(s, &reset, 0, nil, testNow); got != tc.want {
			t.Errorf("%dh: ceiling %v, want %v", tc.hours, got, tc.want)
		}
	}
	s.TaskLength = TaskLengthShort
	reset := testNow.Add(48 * time.Hour)
	if got, _ := c.DynamicCeiling(s, &reset, 0, nil, testNow); got != 0.78 {
		t.Errorf("short ceiling = %v", got)
	}
	c.ReserveOverride = new(0.0)
	if got, _ := c.DynamicCeiling(s, &reset, 0, nil, testNow); got != 0.98 {
		t.Errorf("zero override ceiling = %v", got)
	}
}

func TestProportionalCoReset(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		first, second                           time.Duration
		limit, reserve, firstUsage, secondUsage float64
		want                                    int
	}{
		{"dedicated at boundary", 18 * time.Hour, 22*time.Hour + 30*time.Minute, 24, .1, .1, .8, 1},
		{"separate resets", 18 * time.Hour, 40 * time.Hour, 24, .1, .1, .8, 0},
		{"absolute cap", 120 * time.Hour, 145 * time.Hour, 24, .1, .1, .8, 0},
		{"disabled", 18 * time.Hour, 19 * time.Hour, 0, .1, .1, .8, 0},
		{"most headroom", 18 * time.Hour, 19 * time.Hour, 24, 0, .8, .1, 1},
		{"earlier reset", 18 * time.Hour, 19 * time.Hour, 24, 0, .1, .1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := DefaultScoringPolicy()
			s.CoResetHours = tc.limit
			got := Select(Input{
				Candidates: []Candidate{{Account: "codex", ReservePerDay: tc.reserve}, {Account: "codex-2"}},
				Facts: factsWith(
					Account{ID: "codex", Windows: []Window{{Name: "weekly", UsedRatio: tc.firstUsage, ResetsAt: new(testNow.Add(tc.first))}}},
					Account{ID: "codex-2", Windows: []Window{{Name: "weekly", UsedRatio: tc.secondUsage, ResetsAt: new(testNow.Add(tc.second))}}},
				), Scoring: &s, Now: testNow, MaxAge: time.Hour,
			})
			if got.Index != tc.want || got.Evaluations[0].ReservePerDay != tc.reserve || *got.Evaluations[0].HoursToReset != tc.first.Hours() {
				t.Fatalf("want index %d, got %+v", tc.want, got)
			}
		})
	}
}

func TestOverageBeforePressure(t *testing.T) {
	s := DefaultScoringPolicy()
	reset := testNow.Add(48 * time.Hour)
	// First account has a 0.75 ceiling. The second is only 0.01 over
	// budget and wins even at equal overage because its reserve is zero.
	for _, used := range []float64{.80, .76} {
		got := Select(Input{
			Candidates: []Candidate{{Account: "codex", ReservePerDay: .10}, {Account: "codex-2"}},
			Facts: factsWith(
				Account{ID: "codex", Windows: []Window{{Name: "weekly", UsedRatio: used, ResetsAt: &reset}}},
				Account{ID: "codex-2", Windows: []Window{{Name: "weekly", UsedRatio: .96, ResetsAt: &reset}}},
			), Scoring: &s, Now: testNow, MaxAge: time.Hour,
		})
		if got.Index != 1 || got.Reason != ReasonAllOverThreshold {
			t.Fatalf("overage: %+v", got)
		}
	}
}

func TestScoredLaunchDebitByTaskLength(t *testing.T) {
	s := DefaultScoringPolicy()
	for _, tc := range []struct {
		length   string
		want     float64
		eligible bool
	}{
		{TaskLengthLong, .95, false}, {TaskLengthShort, .92, true},
	} {
		s.TaskLength = tc.length
		got := Select(Input{Candidates: []Candidate{{Account: "codex"}}, Scoring: &s, Now: testNow, MaxAge: time.Hour,
			Facts:    factsWith(Account{ID: "codex", Windows: []Window{{Name: "weekly", UsedRatio: .91}}}),
			Launches: []Launch{{Account: "codex"}}, LaunchDebit: .02,
		}).Evaluations[0]
		if got.Eligible != tc.eligible || math.Abs(got.pressure-tc.want) > 1e-9 || got.drainPressure.Cmp(decimalRatio(tc.want)) != 0 {
			t.Errorf("%s debit: %+v", tc.length, got)
		}
	}
}

func TestLegacyDebitWithScoredProfile(t *testing.T) {
	in := input(factsWith(weekly("codex", .87)), Candidate{Account: "codex", Threshold: .95})
	in.Scoring = new(DefaultScoringPolicy())
	in.Launches = []Launch{{Account: "codex"}}
	if got := Select(in).Evaluations[0]; !got.Eligible || math.Abs(got.pressure-.89) > 1e-9 {
		t.Fatalf("legacy pool should keep configured debit: %+v", got)
	}
}

func TestOverageUsesBlockingBurstCeiling(t *testing.T) {
	a := weekly("codex", .1)
	a.Windows = append(a.Windows, Window{Name: "5h", UsedRatio: .94})
	in := drainInput(factsWith(a, weekly("codex-2", .96)), Candidate{Account: "codex"}, Candidate{Account: "codex-2"})
	in.Scoring = new(DefaultScoringPolicy())
	// The burst is four points over budget, the other weekly window only one.
	if got := Select(in); got.Index != 1 || got.Reason != ReasonAllOverThreshold || got.Evaluations[0].EffectiveCeiling != .90 {
		t.Fatalf("burst overage: %+v", got)
	}
	// Both windows now block the second account. Its eight-point burst
	// overage outweighs the first account's four-point overage.
	in.Facts.Accounts[1].Windows = append(in.Facts.Accounts[1].Windows, Window{Name: "5h", UsedRatio: .98})
	if got := Select(in); got.Index != 0 || got.Evaluations[1].Window != "5h" {
		t.Fatalf("dual overage: %+v", got)
	}

}

func TestExhaustedFallbackKeepsPeakPressure(t *testing.T) {
	// A's burst has a larger overage than its weekly window, but lower
	// pressure than B. Only A has a pending launch.
	a := weekly("codex", 1)
	a.Windows = append(a.Windows, Window{Name: "5h", UsedRatio: .955})
	in := drainInput(factsWith(a, weekly("codex-2", 1)), Candidate{Account: "codex"}, Candidate{Account: "codex-2"})
	in.Scoring = new(DefaultScoringPolicy())
	in.Launches = []Launch{{Account: "codex"}}
	if got := Select(in); got.Index != 1 || got.Evaluations[0].Window != "weekly" {
		t.Fatalf("exhausted fallback: %+v", got)
	}
}

func TestDecimalRatioAndDynamicCeilingOverflowSafe(t *testing.T) {
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if r := decimalRatio(bad); r == nil || r.Sign() != 0 {
			t.Fatalf("decimalRatio(%v) = %v, want 0", bad, r)
		}
	}
	s := DefaultScoringPolicy()
	s.BankedResetUnlockDays = 1e6
	exp := testNow.Add(48 * time.Hour)
	ceiling, unlocked := DynamicCeiling(s, nil, 1.0, &exp, testNow)
	if !unlocked || ceiling != 1.0 {
		t.Fatalf("large BankedResetUnlockDays overflowed: ceiling=%v unlocked=%v", ceiling, unlocked)
	}
}

func TestSelectCrossProviderPermutationInvariant(t *testing.T) {
	t1 := testNow.Add(10 * time.Hour)
	t2 := testNow.Add(11 * time.Hour)
	t3 := testNow.Add(12 * time.Hour)
	evals := []Evaluation{
		{Provider: "p1", Account: "a1", Eligible: true, StrandedRate: 0.5, rankingReset: &t3, rankingPressure: decimalRatio(0.3)},
		{Provider: "p2", Account: "a2", Eligible: true, StrandedRate: 0.5 - 6e-10, rankingReset: &t1, rankingPressure: decimalRatio(0.2)},
		{Provider: "p3", Account: "a3", Eligible: true, StrandedRate: 0.5 - 1.2e-9, rankingReset: &t2, rankingPressure: decimalRatio(0.1)},
	}
	perms := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	want, ok := selectCrossProvider(evals, perms[0], 0)
	if !ok {
		t.Fatal("expected cross-provider selection")
	}
	for _, perm := range perms[1:] {
		got, ok := selectCrossProvider(evals, perm, 0)
		if !ok || got != want {
			t.Fatalf("perm %v chose %d, want %d", perm, got, want)
		}
	}
}

func TestEffectiveProviderHarnessAliases(t *testing.T) {
	for input, want := range map[string]string{
		"claude-code":  "claude",
		"claude":       "claude",
		"claude-cloud": "claude",
		"cursor-agent": "cursor",
		"cursor":       "cursor",
		"agy":          "gemini",
		"antigravity":  "gemini",
		"oh-my-pi":     "omp",
		"omp":          "omp",
	} {
		if got := EffectiveProvider(input, "acct-1"); got != want {
			t.Fatalf("EffectiveProvider(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSelectEmptyCandidatesAndNonFiniteScoringSafe(t *testing.T) {
	empty := Select(Input{Now: testNow})
	if empty.Index != -1 {
		t.Fatalf("empty candidates Index = %d, want -1", empty.Index)
	}

	nan := math.NaN()
	inf := math.Inf(1)
	scoring := ScoringPolicy{
		BaseCeilingLong:       nan,
		BaseCeilingShort:      inf,
		ShortWindowCeiling:    nan,
		FinalDrainHours:       nan,
		FinalDrainCeiling:     inf,
		BankedResetUnlockDays: nan,
		CoResetHours:          nan,
		LaunchDebitLong:       inf,
		LaunchDebitShort:      nan,
	}
	reset := testNow.Add(24 * time.Hour)
	facts := &Facts{
		SchemaVersion: 1,
		GeneratedAt:   testNow,
		Accounts: []Account{
			{ID: "a1", Windows: []Window{{Name: "weekly", UsedRatio: 0.2, ResetsAt: &reset}}},
		},
	}
	got := Select(Input{
		Candidates: []Candidate{
			{Account: "a1", CeilingOverride: &nan, ReservePerDay: nan, ReserveOverride: &inf},
		},
		Facts:       facts,
		LaunchDebit: nan,
		Scoring:     &scoring,
		MaxAge:      time.Hour,
		Now:         testNow,
	})
	if got.Index != 0 || len(got.Evaluations) != 1 {
		t.Fatalf("unexpected non-finite selection: %+v", got)
	}
	ev := got.Evaluations[0]
	if math.IsNaN(ev.EffectiveCeiling) || math.IsInf(ev.EffectiveCeiling, 0) || math.IsNaN(ev.ReservePerDay) || math.IsInf(ev.ReservePerDay, 0) {
		t.Fatalf("non-finite values leaked into evaluation: %+v", ev)
	}
}
