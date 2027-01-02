package capacity

import (
	"cmp"
	"math"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Policy is the configured selection rule. An empty policy uses the default.
type Policy string

const (
	ModeSoonestReset     = "soonest_reset"
	ModeDrainBeforeReset = "drain_before_reset"
)

// Routing modes for accounts.
const (
	RoutingModeAuto         = "auto"
	RoutingModeExplicitOnly = "explicit_only"

	TaskLengthLong  = "long"
	TaskLengthShort = "short"

	DefaultCoResetHours          = 24.0
	DefaultLaunchDebitLong       = 0.04
	DefaultLaunchDebitShort      = 0.01
	DefaultBaseCeilingLong       = 0.95
	DefaultBaseCeilingShort      = 0.98
	DefaultShortWindowCeiling    = 0.90
	DefaultFinalDrainHours       = 6.0
	DefaultFinalDrainCeiling     = 0.99
	DefaultBankedResetUnlockDays = 0.0
)

// HeadroomFloor is the least room, as a share of the window, that a candidate
// must keep below its threshold to stay eligible. It stops an account that is
// nearly full from winning on a short reset.
const HeadroomFloor = 0.05

const minRankingResetCredit = 0.05

// Reason says why a candidate was chosen. Values are stable identifiers.
const (
	ReasonSoonestReset           = "soonest_reset"
	ReasonDrainBeforeReset       = "drain_before_reset"
	ReasonCrossProviderStranding = "cross_provider_stranding"
	ReasonConfiguredOrder        = "configured_order"
	ReasonAllOverThreshold       = "all_over_threshold"
	ReasonAllExplicitOnly        = "all_explicit_only"
)

// ScoringPolicy configures dynamic ceilings, banked-reset unlock, and
// cross-provider stranding tie-breaks for drain_before_reset selection.
type ScoringPolicy struct {
	LaunchDebitShort      float64
	LaunchDebitLong       float64
	CoResetHours          float64
	BaseCeilingLong       float64
	BaseCeilingShort      float64
	ShortWindowCeiling    float64
	FinalDrainHours       float64
	FinalDrainCeiling     float64
	BankedResetUnlockDays float64
	TaskLength            string
	QualityStrict         bool
}

// DefaultScoringPolicy returns the routing-policy-v1 scoring defaults.
func DefaultScoringPolicy() ScoringPolicy {
	return ScoringPolicy{
		LaunchDebitShort:      DefaultLaunchDebitShort,
		LaunchDebitLong:       DefaultLaunchDebitLong,
		CoResetHours:          DefaultCoResetHours,
		BaseCeilingLong:       DefaultBaseCeilingLong,
		BaseCeilingShort:      DefaultBaseCeilingShort,
		ShortWindowCeiling:    DefaultShortWindowCeiling,
		FinalDrainHours:       DefaultFinalDrainHours,
		FinalDrainCeiling:     DefaultFinalDrainCeiling,
		BankedResetUnlockDays: DefaultBankedResetUnlockDays,
		TaskLength:            TaskLengthLong,
	}
}

func validFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func normalizeScoring(in ScoringPolicy) ScoringPolicy {
	if in.BaseCeilingLong == 0 && in.BaseCeilingShort == 0 && in.ShortWindowCeiling == 0 &&
		in.FinalDrainHours == 0 && in.FinalDrainCeiling == 0 && in.BankedResetUnlockDays == 0 &&
		in.CoResetHours == 0 && in.LaunchDebitLong == 0 && in.LaunchDebitShort == 0 {
		out := DefaultScoringPolicy()
		out.TaskLength = in.TaskLength
		out.QualityStrict = in.QualityStrict
		in = out
	}
	if !validFinite(in.BaseCeilingLong) || in.BaseCeilingLong <= 0 {
		in.BaseCeilingLong = DefaultBaseCeilingLong
	}
	if !validFinite(in.BaseCeilingShort) || in.BaseCeilingShort <= 0 {
		in.BaseCeilingShort = DefaultBaseCeilingShort
	}
	if !validFinite(in.ShortWindowCeiling) || in.ShortWindowCeiling <= 0 {
		in.ShortWindowCeiling = DefaultShortWindowCeiling
	}
	if !validFinite(in.FinalDrainCeiling) || in.FinalDrainCeiling <= 0 {
		in.FinalDrainCeiling = DefaultFinalDrainCeiling
	}
	if !validFinite(in.FinalDrainHours) || in.FinalDrainHours < 0 {
		in.FinalDrainHours = 0
	}
	if !validFinite(in.BankedResetUnlockDays) || in.BankedResetUnlockDays < 0 {
		in.BankedResetUnlockDays = 0
	}
	if !validFinite(in.CoResetHours) || in.CoResetHours < 0 {
		in.CoResetHours = 0
	}
	if !validFinite(in.LaunchDebitLong) || in.LaunchDebitLong < 0 {
		in.LaunchDebitLong = 0
	}
	if !validFinite(in.LaunchDebitShort) || in.LaunchDebitShort < 0 {
		in.LaunchDebitShort = 0
	}
	if strings.ToLower(strings.TrimSpace(in.TaskLength)) == TaskLengthShort {
		in.TaskLength = TaskLengthShort
	} else {
		in.TaskLength = TaskLengthLong
	}
	return in
}

// Candidate is one pool entry, reduced to what selection needs.
type Candidate struct {
	Account         string
	Provider        string
	Windows         []string
	Threshold       float64
	Exempt          bool
	RoutingMode     string
	AllowExplicit   bool
	Preferred       bool
	CeilingOverride *float64
	ReservePerDay   float64
	ReserveOverride *float64
}

// Launch is one local pool execution. A nil TerminalAt means work is still in
// flight. Completed work needs a debit only until a usage observation includes it.
type Launch struct {
	Account    string
	TerminalAt *time.Time
}

// Input is everything one choice depends on, so a choice is reproducible from
// it. Facts is nil when the file is unusable; then no account has known usage.
type Input struct {
	Candidates   []Candidate
	Facts        *Facts
	Launches     []Launch
	LaunchDebit  float64
	Policy       Policy
	Epsilon      float64
	ExpectedCost float64
	Scoring      *ScoringPolicy
	MaxAge       time.Duration
	Now          time.Time
}

// Evaluation explains how one candidate looked at selection time. Pressure is
// the used ratio plus the debit for recent launches, the figure eligibility uses.
type Evaluation struct {
	Account          string
	Provider         string
	UsageKnown       bool
	UsedRatio        float64
	Window           string
	ResetsAt         *time.Time
	Threshold        float64
	EffectiveCeiling float64
	Exempt           bool
	Eligible         bool
	ExplicitOnly     bool
	RecentLaunches   int
	// Exhausted means a fresh observation reports a limiting window at or
	// past its limit, where further work can spend paid credits.
	Exhausted           bool
	BankedResetUnlocked bool
	ReservePerDay       float64
	HoursToReset        *float64
	StrandedRate        float64
	pressure            float64
	drainPressure       *big.Rat
	rankingReset        *time.Time
	rankingPressure     *big.Rat
	unusableWindow      bool
}

// Choice is the selected candidate index, why, and every evaluation in pool order.
type Choice struct {
	Index       int
	Mode        string
	Reason      string
	Evaluations []Evaluation
}

// Select chooses exactly one candidate from a nonempty list. It never refuses: a
// pool blocks no work on a number that may be stale, so when every candidate is
// over its limit the smallest overage wins and the reason says so.
//
// Drain ranks accounts by their latest usable reset. The legacy policy ranks
// by the limiting window's reset. Candidates with known usage but no known
// reset come next, then candidates with unknown usage.
func Select(input Input) Choice {
	mode := ModeDrainBeforeReset
	if input.Policy == ModeSoonestReset || input.Facts == nil {
		mode = ModeSoonestReset
	}
	if len(input.Candidates) == 0 {
		return Choice{Index: -1, Mode: mode}
	}
	var coResetHours float64
	if input.Scoring != nil {
		scoring := normalizeScoring(*input.Scoring)
		input.Scoring = &scoring
		coResetHours = scoring.CoResetHours
	}
	evaluations := evaluateCandidates(input, mode)
	if mode == ModeDrainBeforeReset && slices.ContainsFunc(evaluations, func(e Evaluation) bool { return e.unusableWindow }) {
		// A fresh snapshot can carry a stale observation for one window.
		// Use the legacy rule if we cannot check every limiting window.
		mode = ModeSoonestReset
		evaluations = evaluateCandidates(input, mode)
	}
	choice := Choice{Mode: mode, Evaluations: evaluations}
	eligible := make([]int, 0, len(evaluations))
	for i, evaluation := range evaluations {
		if evaluation.Eligible {
			eligible = append(eligible, i)
		}
	}
	// Paid credits are a fallback. An exhausted account stays eligible only
	// through cutoff_exempt, and then only when no account with room is.
	if withRoom := slices.DeleteFunc(slices.Clone(eligible), func(i int) bool { return evaluations[i].Exhausted }); len(withRoom) != 0 && len(withRoom) != len(eligible) {
		for _, i := range eligible {
			if evaluations[i].Exhausted {
				evaluations[i].Eligible = false
			}
		}
		eligible = withRoom
	}
	if len(eligible) == 0 {
		nonExplicit := make([]int, 0, len(evaluations))
		for i, evaluation := range evaluations {
			if !evaluation.ExplicitOnly {
				nonExplicit = append(nonExplicit, i)
			}
		}
		if len(nonExplicit) == 0 {
			choice.Index, choice.Reason = leastUsedIndexes(evaluations, allIndexes(len(evaluations))), ReasonAllExplicitOnly
			return choice
		}
		choice.Index, choice.Reason = leastUsedIndexes(evaluations, nonExplicit), ReasonAllOverThreshold
		return choice
	}
	// A drain/prefer directive only narrows the pool when its target can run.
	if slices.ContainsFunc(eligible, func(i int) bool { return input.Candidates[i].Preferred }) {
		eligible = slices.DeleteFunc(eligible, func(i int) bool { return !input.Candidates[i].Preferred })
	}
	if input.Scoring != nil && !input.Scoring.QualityStrict && mode == ModeDrainBeforeReset {
		if idx, usedCrossProvider := selectCrossProvider(evaluations, eligible, coResetHours); usedCrossProvider {
			choice.Index = idx
			if evaluations[idx].rankingReset == nil {
				choice.Reason = ReasonConfiguredOrder
			} else {
				choice.Reason = ReasonCrossProviderStranding
			}
			return choice
		}
	}
	choice.Index = soonestReset(evaluations, eligible, coResetHours)
	switch {
	case evaluations[choice.Index].rankingReset == nil:
		choice.Reason = ReasonConfiguredOrder
	case mode == ModeDrainBeforeReset:
		choice.Reason = ReasonDrainBeforeReset
	default:
		choice.Reason = ReasonSoonestReset
	}
	return choice
}

func evaluateCandidates(input Input, mode string) []Evaluation {
	if !validFinite(input.LaunchDebit) || input.LaunchDebit < 0 {
		input.LaunchDebit = 0
	}
	var budget *drainBudget
	var scoring *ScoringPolicy
	if mode == ModeDrainBeforeReset {
		scoring = input.Scoring
		if scoring != nil {
			input.LaunchDebit = scoring.LaunchDebitLong
			if scoring.TaskLength == TaskLengthShort {
				input.LaunchDebit = scoring.LaunchDebitShort
			}
		}
		ceiling := new(big.Rat).Sub(big.NewRat(1, 1), decimalRatio(input.Epsilon))
		threshold, _ := ceiling.Float64()
		ceiling.Sub(ceiling, decimalRatio(input.ExpectedCost))
		budget = &drainBudget{launchDebit: decimalRatio(input.LaunchDebit), pressureLimit: ceiling, threshold: threshold}
	}
	evaluations := make([]Evaluation, len(input.Candidates))
	for i, candidate := range input.Candidates {
		if scoring != nil {
			evaluations[i] = evaluateScored(candidate, input, budget, *scoring)
		} else {
			evaluations[i] = evaluate(candidate, input, budget)
		}
	}
	return evaluations
}

type drainBudget struct {
	launchDebit   *big.Rat
	pressureLimit *big.Rat // Available pressure before adding the next run's cost.
	threshold     float64  // Projected usage ceiling reported in the receipt.
}

// Use the shortest round-trip decimal for each input ratio. Exact decimal
// arithmetic keeps inclusive limits and equal pressures stable across sums.
func decimalRatio(value float64) *big.Rat {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return new(big.Rat)
	}
	ratio, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	if !ok {
		return new(big.Rat)
	}
	return ratio
}

func (budget *drainBudget) pressure(used float64, recent int) *big.Rat {
	debit := new(big.Rat).Mul(budget.launchDebit, big.NewRat(int64(recent), 1))
	return debit.Add(debit, decimalRatio(used))
}

func findAccount(facts *Facts, id string) *Account {
	if facts == nil {
		return nil
	}
	for i := range facts.Accounts {
		if facts.Accounts[i].ID == id {
			return &facts.Accounts[i]
		}
	}
	return nil
}

// EffectiveProvider infers the provider family from an explicit provider string
// or an account identifier (e.g. "claude-1" -> "claude", "codex-2" -> "codex").
func EffectiveProvider(provider, account string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		p = strings.ToLower(strings.TrimSpace(account))
		if prefix, _, ok := strings.Cut(p, "-"); ok && prefix != "" {
			p = prefix
		}
	}
	switch p {
	case "antigravity", "antigravity-cloud", "agy", "neon", "gemini":
		return "gemini"
	case "anthropic", "claude", "claude-code", "claude-cloud", "claudeagent":
		return "claude"
	case "openai", "codex", "codex-cloud":
		return "codex"
	case "cursor", "cursor-agent", "cursor-cloud":
		return "cursor"
	case "devin", "devin-cloud":
		return "devin"
	case "omp", "oh-my-pi":
		return "omp"
	case "zcode", "zai":
		return "zai"
	case "xai", "grok":
		return "xai"
	default:
		return p
	}
}

// IsShortWindow reports whether a capacity window name is a short 5-hour window.
func IsShortWindow(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "5h" || strings.HasSuffix(lower, "-5h")
}

func isExplicitOnlySkipped(candidate Candidate) bool {
	return strings.EqualFold(strings.TrimSpace(candidate.RoutingMode), RoutingModeExplicitOnly) && !candidate.AllowExplicit
}

// EffectiveReservePerDay includes an explicit override, even a zero rate.
func (c Candidate) EffectiveReservePerDay() float64 {
	v := c.ReservePerDay
	if c.ReserveOverride != nil {
		v = *c.ReserveOverride
	}
	if !validFinite(v) || v < 0 {
		return 0
	}
	return v
}

// DynamicCeiling computes the ceiling without account-specific settings.
func DynamicCeiling(scoring ScoringPolicy, resetsAt *time.Time, creditsAvailable float64, creditsExpiresAt *time.Time, now time.Time) (ceiling float64, bankedUnlocked bool) {
	return Candidate{}.DynamicCeiling(scoring, resetsAt, creditsAvailable, creditsExpiresAt, now)
}

// DynamicCeiling releases the remaining reserve linearly during final drain.
func (c Candidate) DynamicCeiling(scoring ScoringPolicy, resetsAt *time.Time, creditsAvailable float64, creditsExpiresAt *time.Time, now time.Time) (ceiling float64, bankedUnlocked bool) {
	if c.CeilingOverride != nil && validFinite(*c.CeilingOverride) && *c.CeilingOverride >= 0 {
		return roundCeiling(*c.CeilingOverride), false
	}
	scoring = normalizeScoring(scoring)
	base := scoring.BaseCeilingLong
	if scoring.TaskLength == TaskLengthShort {
		base = scoring.BaseCeilingShort
	}
	if creditsAvailable > 0 && creditsExpiresAt != nil && creditsExpiresAt.After(now) && scoring.BankedResetUnlockDays > 0 {
		if creditsExpiresAt.Sub(now).Hours() <= scoring.BankedResetUnlockDays*24 {
			return 1.0, true
		}
	}
	if resetsAt != nil && !resetsAt.Before(now) {
		hours := resetsAt.Sub(now).Hours()
		reserved := c.EffectiveReservePerDay() * (max(hours, scoring.FinalDrainHours) / 24)
		start := max(0, min(base, base-reserved))
		if scoring.FinalDrainHours > 0 && hours <= scoring.FinalDrainHours {
			fraction := 1 - hours/scoring.FinalDrainHours
			return roundCeiling(start + (scoring.FinalDrainCeiling-start)*fraction), false
		}
		return roundCeiling(start), false
	}
	return roundCeiling(base), false
}

func roundCeiling(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

func windowDurationHours(name string) float64 {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "5h" || strings.HasSuffix(lower, "-5h"):
		return 5.0
	case lower == "monthly" || lower == "total" || lower == "cursor" || lower == "third-party":
		return 720.0
	default:
		return 168.0
	}
}

func projectedAtReset(window Window, pressure, hoursToReset float64) float64 {
	if window.ProjectedAtReset != nil {
		return clampUnit(*window.ProjectedAtReset)
	}
	windowHours := windowDurationHours(window.Name)
	elapsed := windowHours - hoursToReset
	if hoursToReset >= windowHours || elapsed < 1.0 {
		return clampUnit(pressure)
	}
	return clampUnit(pressure * (windowHours / elapsed))
}

func clampUnit(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

type evaluatedWindow struct {
	window        Window
	ratio         float64
	resets        *time.Time
	recent        int
	pressure      float64
	exactPressure *big.Rat
}

func evaluateScored(candidate Candidate, input Input, budget *drainBudget, scoring ScoringPolicy) Evaluation {
	evaluation := Evaluation{
		Account:  candidate.Account,
		Provider: EffectiveProvider(candidate.Provider, candidate.Account),
		Exempt:   false,
	}
	evaluation.RecentLaunches = pendingLaunches(input, candidate.Account, input.Now.Add(-input.MaxAge))
	evaluation.pressure = input.LaunchDebit * float64(evaluation.RecentLaunches)

	account := findAccount(input.Facts, candidate.Account)
	var nonShort []evaluatedWindow
	var shortWins []evaluatedWindow
	if account != nil {
		for _, window := range account.Windows {
			if !limits(candidate.Windows, window.Name) {
				continue
			}
			observed := input.Facts.GeneratedAt
			if window.ObservedAt != nil {
				observed = *window.ObservedAt
			}
			if input.Now.Sub(observed) > input.MaxAge || observed.After(input.Now.Add(maxClockSkew)) {
				evaluation.unusableWindow = true
				continue
			}
			ratio, resets := window.UsedRatio, window.ResetsAt
			if resets != nil && !resets.After(input.Now) {
				ratio = 0
				if resets.After(observed) {
					observed = *resets
				}
				resets = nil
			}
			if ratio >= 1 {
				evaluation.Exhausted = true
			}
			if observed.After(input.Now) {
				observed = input.Now
			}
			recent := pendingLaunches(input, candidate.Account, observed)
			pressure := ratio + input.LaunchDebit*float64(recent)
			ew := evaluatedWindow{
				window:        window,
				ratio:         ratio,
				resets:        resets,
				recent:        recent,
				pressure:      pressure,
				exactPressure: budget.pressure(ratio, recent),
			}
			if IsShortWindow(window.Name) {
				shortWins = append(shortWins, ew)
			} else {
				nonShort = append(nonShort, ew)
			}
		}
	}

	primary := nonShort
	var burst []evaluatedWindow
	if len(primary) > 0 {
		burst = shortWins
	} else {
		primary = shortWins
	}

	var bestPrimary *evaluatedWindow
	for i := range primary {
		ew := &primary[i]
		if ew.resets != nil && (evaluation.rankingReset == nil || ew.resets.After(*evaluation.rankingReset) ||
			(ew.resets.Equal(*evaluation.rankingReset) && ew.exactPressure.Cmp(evaluation.rankingPressure) > 0)) {
			evaluation.rankingReset, evaluation.rankingPressure = ew.resets, ew.exactPressure
		}
		if bestPrimary == nil || ew.exactPressure.Cmp(bestPrimary.exactPressure) > 0 ||
			(ew.exactPressure.Cmp(bestPrimary.exactPressure) == 0 && earlierReset(ew.resets, bestPrimary.resets)) {
			bestPrimary = ew
		}
	}

	var credits float64
	var creditExpiry *time.Time
	if account != nil {
		credits = account.ResetCreditsAvailable
		creditExpiry = account.ResetCreditsNextExpiresAt
	}

	longReset := evaluation.rankingReset
	evaluation.ReservePerDay = candidate.EffectiveReservePerDay()
	effectiveCeiling, bankedUnlocked := candidate.DynamicCeiling(scoring, longReset, credits, creditExpiry, input.Now)
	evaluation.EffectiveCeiling = effectiveCeiling
	evaluation.Threshold = effectiveCeiling
	evaluation.BankedResetUnlocked = bankedUnlocked

	// An expiring banked reset credit can pull the deadline earlier than the
	// weekly reset when it expires sooner.
	if credits >= minRankingResetCredit && creditExpiry != nil && creditExpiry.After(input.Now) {
		if evaluation.rankingReset == nil || creditExpiry.Before(*evaluation.rankingReset) {
			evaluation.rankingReset = creditExpiry
			if bestPrimary != nil && evaluation.rankingPressure == nil {
				evaluation.rankingPressure = bestPrimary.exactPressure
			}
		}
	}

	if evaluation.rankingReset != nil {
		evaluation.HoursToReset = new(evaluation.rankingReset.Sub(input.Now).Hours())
	}
	primaryOK := true
	if bestPrimary != nil {
		evaluation.UsageKnown = true
		evaluation.UsedRatio = bestPrimary.ratio
		evaluation.Window = bestPrimary.window.Name
		evaluation.ResetsAt = bestPrimary.resets
		evaluation.RecentLaunches = bestPrimary.recent
		evaluation.pressure = bestPrimary.pressure
		evaluation.drainPressure = bestPrimary.exactPressure

		ceilingRat := decimalRatio(effectiveCeiling)
		for i := range primary {
			if primary[i].ratio >= 1 || primary[i].exactPressure.Cmp(ceilingRat) >= 0 || primary[i].exactPressure.Cmp(budget.pressureLimit) > 0 {
				primaryOK = false
				break
			}
		}
		if bestPrimary.resets != nil && bestPrimary.resets.After(input.Now) {
			hours := bestPrimary.resets.Sub(input.Now).Hours()
			projected := projectedAtReset(bestPrimary.window, bestPrimary.pressure, hours)
			evaluation.StrandedRate = (1.0 - projected) / math.Max(hours, 1.0)
		}
	} else {
		evaluation.rankingPressure = budget.pressure(0, evaluation.RecentLaunches)
	}

	burstOK := true
	shortCeiling := roundCeiling(scoring.ShortWindowCeiling)
	shortRat := decimalRatio(shortCeiling)
	for _, w := range burst {
		if w.exactPressure.Cmp(shortRat) < 0 && w.exactPressure.Cmp(budget.pressureLimit) <= 0 {
			continue
		}
		burstOK = false
		// Match the fallback comparator. Exhausted accounts are a last
		// resort ranked by peak pressure, the others by worst overage.
		if evaluation.Exhausted {
			if w.exactPressure.Cmp(evaluation.drainPressure) <= 0 {
				continue
			}
		} else if new(big.Rat).Sub(w.exactPressure, shortRat).Cmp(evaluation.overage()) <= 0 {
			continue
		}
		evaluation.UsedRatio = w.ratio
		evaluation.Window = w.window.Name
		evaluation.ResetsAt = w.resets
		evaluation.RecentLaunches = w.recent
		evaluation.pressure = w.pressure
		evaluation.drainPressure = w.exactPressure
		evaluation.EffectiveCeiling = shortCeiling
		evaluation.Threshold = shortCeiling
	}

	if evaluation.rankingReset == nil {
		evaluation.rankingPressure = evaluation.drainPressure
		if !evaluation.UsageKnown {
			evaluation.rankingPressure = budget.pressure(0, evaluation.RecentLaunches)
		}
	}

	switch {
	case isExplicitOnlySkipped(candidate):
		evaluation.ExplicitOnly = true
		evaluation.Eligible = false
	case !evaluation.UsageKnown:
		evaluation.Eligible = true
	default:
		evaluation.Eligible = !evaluation.Exhausted && primaryOK && burstOK
	}
	return evaluation
}

// evaluate takes the tightest limiting window. A window past its reset counts as
// empty with no known next reset, and one observed longer ago than MaxAge says
// nothing about now.
func evaluate(candidate Candidate, input Input, budget *drainBudget) Evaluation {
	drain := budget != nil
	evaluation := Evaluation{
		Account:          candidate.Account,
		Provider:         EffectiveProvider(candidate.Provider, candidate.Account),
		Threshold:        candidate.Threshold,
		EffectiveCeiling: candidate.Threshold,
		Exempt:           candidate.Exempt,
	}
	if drain {
		evaluation.Threshold = budget.threshold
		evaluation.EffectiveCeiling = budget.threshold
		evaluation.Exempt = false
	}
	// Without usable observations, retain only the bounded fallback history.
	evaluation.RecentLaunches = pendingLaunches(input, candidate.Account, input.Now.Add(-input.MaxAge))
	evaluation.pressure = input.LaunchDebit * float64(evaluation.RecentLaunches)
	if input.Facts != nil {
		for _, account := range input.Facts.Accounts {
			if account.ID != candidate.Account {
				continue
			}
			for _, window := range account.Windows {
				if !limits(candidate.Windows, window.Name) {
					continue
				}
				observed := input.Facts.GeneratedAt
				if window.ObservedAt != nil {
					observed = *window.ObservedAt
				}
				if input.Now.Sub(observed) > input.MaxAge || observed.After(input.Now.Add(maxClockSkew)) {
					evaluation.unusableWindow = true
					continue
				}
				ratio, resets := window.UsedRatio, window.ResetsAt
				if resets != nil && !resets.After(input.Now) {
					ratio = 0
					if resets.After(observed) {
						observed = *resets
					}
					resets = nil
				}
				if ratio >= 1 {
					evaluation.Exhausted = true
				}
				// A small tolerated clock skew must not erase reservations for
				// launches that have not happened at selection time.
				if observed.After(input.Now) {
					observed = input.Now
				}
				recent := pendingLaunches(input, candidate.Account, observed)
				pressure := ratio + input.LaunchDebit*float64(recent)
				comparison := cmp.Compare(pressure, evaluation.pressure)
				var exactPressure *big.Rat
				if drain {
					exactPressure = budget.pressure(ratio, recent)
					if evaluation.drainPressure != nil {
						comparison = exactPressure.Cmp(evaluation.drainPressure)
					}
					if resets != nil && (evaluation.rankingReset == nil || resets.After(*evaluation.rankingReset) ||
						(resets.Equal(*evaluation.rankingReset) && exactPressure.Cmp(evaluation.rankingPressure) > 0)) {
						evaluation.rankingReset, evaluation.rankingPressure = resets, exactPressure
					}
				}
				if !evaluation.UsageKnown || comparison > 0 ||
					(comparison == 0 && earlierReset(resets, evaluation.ResetsAt)) {
					evaluation.UsageKnown, evaluation.UsedRatio, evaluation.Window, evaluation.ResetsAt = true, ratio, window.Name, resets
					evaluation.RecentLaunches, evaluation.pressure = recent, pressure
					evaluation.drainPressure = exactPressure
				}
			}
			break
		}
	}
	if !drain {
		evaluation.rankingReset = evaluation.ResetsAt
	} else if evaluation.rankingReset == nil {
		evaluation.rankingPressure = evaluation.drainPressure
		if !evaluation.UsageKnown {
			evaluation.rankingPressure = budget.pressure(0, evaluation.RecentLaunches)
		}
	}
	switch {
	case isExplicitOnlySkipped(candidate):
		evaluation.ExplicitOnly = true
		evaluation.Eligible = false
	case evaluation.Exempt || !evaluation.UsageKnown:
		evaluation.Eligible = true
	case drain:
		evaluation.Eligible = evaluation.drainPressure.Cmp(budget.pressureLimit) <= 0
	default:
		// Add the headroom before comparing, avoiding cancellation at small
		// thresholds. One ULP covers rounding at the inclusive boundary.
		limit := math.Nextafter(candidate.Threshold, math.Inf(1))
		evaluation.Eligible = evaluation.pressure < candidate.Threshold && evaluation.pressure+HeadroomFloor <= limit
	}
	return evaluation
}

func pendingLaunches(input Input, account string, observed time.Time) int {
	count := 0
	for _, launch := range input.Launches {
		if launch.Account == account && (launch.TerminalAt == nil || launch.TerminalAt.After(observed)) {
			count++
		}
	}
	return count
}

func earlierReset(a, b *time.Time) bool {
	return a != nil && (b == nil || a.Before(*b))
}

func limits(names []string, window string) bool {
	if len(names) == 0 {
		return true
	}
	for _, name := range names {
		if name == window {
			return true
		}
	}
	return false
}

// selectCrossProvider preserves EDF drain-before-reset within each provider,
// then compares provider champions by highest stranded rate
// (1 - projected_at_reset) / max(hours_to_reset, 1.0) when multiple providers
// have eligible candidates.
func selectCrossProvider(evaluations []Evaluation, indexes []int, coResetHours float64) (int, bool) {
	byProvider := make(map[string][]int)
	var providers []string
	for _, idx := range indexes {
		p := evaluations[idx].Provider
		if _, exists := byProvider[p]; !exists {
			providers = append(providers, p)
		}
		byProvider[p] = append(byProvider[p], idx)
	}
	if len(providers) <= 1 {
		return 0, false
	}
	champions := make([]int, 0, len(providers))
	for _, p := range providers {
		champions = append(champions, soonestReset(evaluations, byProvider[p], coResetHours))
	}
	// Anchor each tier to its maximum stranded rate so epsilon tie-breaking
	// defines a strict weak order invariant to candidate permutation.
	bestRateByTier := map[int]float64{}
	for _, idx := range champions {
		e := evaluations[idx]
		t := tier(e)
		if cur, ok := bestRateByTier[t]; !ok || e.StrandedRate > cur {
			bestRateByTier[t] = e.StrandedRate
		}
	}
	const rateEps = 1e-9
	sort.SliceStable(champions, func(i, j int) bool {
		a, b := evaluations[champions[i]], evaluations[champions[j]]
		ta, tb := tier(a), tier(b)
		if ta != tb {
			return ta < tb
		}
		anchor := bestRateByTier[ta]
		aTop := anchor-a.StrandedRate <= rateEps
		bTop := anchor-b.StrandedRate <= rateEps
		if aTop != bTop {
			return aTop
		}
		if !aTop && a.StrandedRate != b.StrandedRate {
			return a.StrandedRate > b.StrandedRate
		}
		if a.rankingReset != nil && b.rankingReset != nil && !a.rankingReset.Equal(*b.rankingReset) {
			return a.rankingReset.Before(*b.rankingReset)
		}
		if a.rankingPressure != nil && b.rankingPressure != nil {
			return a.rankingPressure.Cmp(b.rankingPressure) < 0
		}
		return a.pressure < b.pressure
	})
	return champions[0], true
}

// Anchor the tie group to the earliest deadline so later accounts cannot
// join by a chain of pairwise ties. A zero tolerance setting restores EDF.
func soonestReset(evaluations []Evaluation, indexes []int, coResetHours float64) int {
	minHours := math.Inf(1)
	if coResetHours > 0 {
		for _, i := range indexes {
			if e := evaluations[i]; tier(e) == 0 && e.HoursToReset != nil {
				minHours = min(minHours, *e.HoursToReset)
			}
		}
	}
	tolerance := min(coResetHours, 0.25*minHours)
	tied := func(e Evaluation) bool {
		return coResetHours > 0 && e.HoursToReset != nil && *e.HoursToReset-minHours <= tolerance
	}
	ranked := append([]int(nil), indexes...)
	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := evaluations[ranked[i]], evaluations[ranked[j]]
		if ta, tb := tier(a), tier(b); ta != tb {
			return ta < tb
		}
		if tier(a) == 0 && tied(a) && tied(b) {
			if a.ReservePerDay != b.ReservePerDay {
				return a.ReservePerDay < b.ReservePerDay
			}
			if diff := a.overage().Cmp(b.overage()); diff != 0 {
				return diff < 0
			}
			if !a.rankingReset.Equal(*b.rankingReset) {
				return a.rankingReset.Before(*b.rankingReset)
			}
			return a.drainPressure.Cmp(b.drainPressure) < 0
		}
		if a.rankingReset != nil && b.rankingReset != nil && !a.rankingReset.Equal(*b.rankingReset) {
			return a.rankingReset.Before(*b.rankingReset)
		}
		if a.rankingPressure != nil && b.rankingPressure != nil {
			return a.rankingPressure.Cmp(b.rankingPressure) < 0
		}
		return a.pressure < b.pressure
	})
	return ranked[0]
}

func allIndexes(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// Negative overage is available headroom. Compare exact decimal margins
// so equal budgets reach the next tie-break even with different ceilings.
func (e Evaluation) overage() *big.Rat {
	pressure := e.drainPressure
	if pressure == nil {
		pressure = decimalRatio(e.pressure)
	}
	return new(big.Rat).Sub(pressure, decimalRatio(e.EffectiveCeiling))
}

// leastUsedIndexes minimizes overage, keeping exhausted and unknown accounts last.
func leastUsedIndexes(evaluations []Evaluation, indexes []int) int {
	ranked := append([]int(nil), indexes...)
	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := evaluations[ranked[i]], evaluations[ranked[j]]
		if a.Exhausted != b.Exhausted {
			return b.Exhausted
		}
		if a.UsageKnown != b.UsageKnown {
			return a.UsageKnown
		}
		if a.UsageKnown && !a.Exhausted {
			if diff := a.overage().Cmp(b.overage()); diff != 0 {
				return diff < 0
			}
			if a.ReservePerDay != b.ReservePerDay {
				return a.ReservePerDay < b.ReservePerDay
			}
		}
		if a.drainPressure != nil && b.drainPressure != nil {
			return a.drainPressure.Cmp(b.drainPressure) < 0
		}
		return a.pressure < b.pressure
	})
	return ranked[0]
}

// tier orders candidates for soonestReset: 0 known usage with a reset, 1 known
// usage without one, 2 unknown usage.
func tier(e Evaluation) int {
	switch {
	case e.UsageKnown && e.rankingReset != nil:
		return 0
	case e.UsageKnown:
		return 1
	default:
		return 2
	}
}
