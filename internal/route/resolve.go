package route

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
)

const (
	ResolveModeCLI     = "cli"
	ResolveModeT3      = "t3"
	ResolveModeMultica = "multica"

	DefaultResolveState = "code_only"
)

// ResolveRequest is the 3-field checklist input to the unified router.
type ResolveRequest struct {
	Work                string
	State               string
	Mode                string
	Repo                string
	Instances           []string
	Host                string
	FactsStatus         string
	RequireRoutableHost bool
	// PreferCloud gives portable work first access to its cloud pools at local saturation.
	PreferCloud bool
	// Fanout and LinkedHosts opt a T3 code_only resolve into the fan-out
	// ladder: linked hosts, then cloud, then this host.
	Fanout      int
	LinkedHosts []LinkedHost
}

// ActiveOverrideRef summarizes one active override that influenced resolution.
type ActiveOverrideRef struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Target string `json:"target"`
	Reason string `json:"reason,omitempty"`
}

// ResolveCandidate reports how one candidate scored during resolution.
type ResolveCandidate struct {
	Pool                 string   `json:"pool,omitempty"`
	Harness              string   `json:"harness,omitempty"`
	Model                string   `json:"model,omitempty"`
	Account              string   `json:"account"`
	Provider             string   `json:"provider,omitempty"`
	T3ProviderInstanceID string   `json:"t3_provider_instance_id,omitempty"`
	UsedRatio            *float64 `json:"used_ratio,omitempty"`
	Window               string   `json:"window,omitempty"`
	EffectiveCeiling     float64  `json:"effective_ceiling"`
	ReservePerDay        float64  `json:"reserve_per_day"`
	HoursToReset         *float64 `json:"hours_to_reset,omitempty"`
	Eligible             bool     `json:"eligible"`
	ExplicitOnly         bool     `json:"explicit_only,omitempty"`
	BankedResetUnlocked  bool     `json:"banked_reset_unlocked,omitempty"`
	StrandedRate         float64  `json:"stranded_rate,omitempty"`
}

// ResolveResult is the structured target emitted by `agentctl route resolve`.
type ResolveResult struct {
	Work                 string              `json:"work"`
	State                string              `json:"state"`
	Mode                 string              `json:"mode"`
	Placement            string              `json:"placement"`
	Host                 string              `json:"host,omitempty"`
	Hosts                []string            `json:"hosts,omitempty"`
	Pool                 string              `json:"pool,omitempty"`
	Harness              string              `json:"harness,omitempty"`
	Model                string              `json:"model,omitempty"`
	Effort               string              `json:"effort,omitempty"`
	Account              string              `json:"account,omitempty"`
	Provider             string              `json:"provider,omitempty"`
	T3ProviderInstanceID string              `json:"t3_provider_instance_id,omitempty"`
	MulticaRequires      []string            `json:"multica_requires,omitempty"`
	Fanout               int                 `json:"fanout,omitempty"`
	LinkedHosts          []LinkedHost        `json:"linked_hosts,omitempty"`
	SpillReason          string              `json:"spill_reason,omitempty"`
	CloudUnavailable     bool                `json:"cloud_unavailable,omitempty"`
	EffectiveCeiling     float64             `json:"effective_ceiling"`
	BankedResetUnlocked  bool                `json:"banked_reset_unlocked,omitempty"`
	FactsStatus          string              `json:"facts_status,omitempty"`
	SelectionMode        string              `json:"selection_mode,omitempty"`
	SelectionReason      string              `json:"selection_reason,omitempty"`
	ActiveOverrides      []ActiveOverrideRef `json:"active_overrides,omitempty"`
	Reason               string              `json:"reason"`
	Considered           []ResolveCandidate  `json:"considered,omitempty"`
}

// HostPoolRejection preserves placement when the host's accounts all require an explicit override.
type HostPoolRejection struct{ Host, Work string }

func (e *HostPoolRejection) Error() string {
	return fmt.Sprintf("route resolve: all candidates for work %q are explicit_only (pass an explicit override to enable)", e.Work)
}

// Resolve evaluates the 3-field (work, state, mode) routing checklist against
// profile.RoutingPolicy, active route overrides, host capabilities, capacity
// pools, and capacity facts. It is strictly read-only.
func Resolve(req ResolveRequest, profile config.Profile, facts *capacity.Facts, overrides []RouteOverride, launches []capacity.Launch, now time.Time) (ResolveResult, error) {
	policy := profile.RoutingPolicy
	if policy == nil {
		return ResolveResult{}, errors.New("profile has no routing_policy configured")
	}
	work := strings.ToLower(strings.TrimSpace(req.Work))
	if work == "" {
		return ResolveResult{}, errors.New("--work is required")
	}
	workPolicy, ok := policy.WorkTypes[work]
	if !ok {
		return ResolveResult{}, fmt.Errorf("unknown work type %q (configured: %s)", work, strings.Join(slices.Sorted(maps.Keys(policy.WorkTypes)), ", "))
	}

	state := strings.ToLower(strings.TrimSpace(req.State))
	if state == "" {
		state = DefaultResolveState
	}
	var statePolicy config.StatePoolPolicy
	if len(policy.StatePools) > 0 {
		sp, exists := policy.StatePools[state]
		if !exists {
			return ResolveResult{}, fmt.Errorf("unknown state %q (configured: %s)", state, strings.Join(slices.Sorted(maps.Keys(policy.StatePools)), ", "))
		}
		statePolicy = sp
	} else {
		if state == DefaultResolveState {
			statePolicy = config.StatePoolPolicy{Priority: []string{"cloud", "local"}}
		} else {
			statePolicy = config.StatePoolPolicy{Priority: []string{"local"}}
		}
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = ResolveModeCLI
	}
	switch mode {
	case ResolveModeCLI, ResolveModeT3, ResolveModeMultica:
	default:
		return ResolveResult{}, fmt.Errorf("mode must be cli, t3, or multica (got %q)", req.Mode)
	}

	matchedOverrides := MatchingOverrides(overrides, facts, work, state, now)
	directives := buildOverrideDirectives(matchedOverrides)
	overrideRefs := make([]ActiveOverrideRef, 0, len(matchedOverrides))
	for _, ov := range matchedOverrides {
		overrideRefs = append(overrideRefs, ActiveOverrideRef{
			ID:     ov.ID,
			Action: ov.Action,
			Target: ov.Target,
			Reason: ov.Reason,
		})
	}

	thisHost := ""
	if profile.Route != nil {
		thisHost = strings.TrimSpace(profile.Route.ThisHost)
	}
	explicitHost := strings.TrimSpace(req.Host)
	// A local pin must pass the same exclusions and capabilities in the
	// local tier, capability tiers and explicit-host fallback.
	if mode == ResolveModeCLI && thisHost != "" {
		if strings.EqualFold(explicitHost, "local") {
			explicitHost = thisHost
		}
		if directives.isExcluded("local") {
			directives.excluded[strings.ToLower(thisHost)] = true
		}
		for alias, id := range profile.Route.Hosts {
			if !strings.EqualFold(id, thisHost) {
				continue
			}
			if strings.EqualFold(explicitHost, alias) {
				explicitHost = thisHost
			}
			if directives.isExcluded(alias) {
				directives.excluded[strings.ToLower(thisHost)] = true
			}
		}
	}

	scoring := policy.EffectiveScoring(workPolicy.TaskLength, workPolicy.QualityStrict)
	instanceMap := MapT3Instances(req.Instances)

	baseResult := ResolveResult{
		Work:            work,
		State:           state,
		Mode:            mode,
		FactsStatus:     req.FactsStatus,
		ActiveOverrides: overrideRefs,
	}

	useFanout := req.Fanout > 0 || len(req.LinkedHosts) > 0
	if useFanout && (mode != ResolveModeT3 || state != DefaultResolveState || explicitHost != "") {
		return ResolveResult{}, fmt.Errorf("--fanout and --linked-hosts need --mode t3 and --state %s, without --host", DefaultResolveState)
	}

	// T3 mode selects a T3 provider instance from work_type.pools (filtered to
	// --instances when supplied). It stays on this host unless the caller
	// supplies a fan-out size or linked host candidates.
	if mode == ResolveModeT3 {
		host := explicitHost
		if host == "" {
			host = thisHost
		}
		if host == "" {
			host = "local"
		}
		res := baseResult
		res.Placement = "local"
		res.Host = host
		// spillToCloud places the whole fan-out on this work type's cloud pools.
		spillToCloud := func(reason string) bool {
			res.SpillReason = reason
			if len(workPolicy.CloudPools) > 0 {
				scored, err := scorePoolSet(workPolicy.CloudPools, true, profile, policy, facts, launches, scoring, directives, req.Repo, nil, false, now)
				if err == nil && (scored.hasEligible || scored.pinnedMatch) {
					res.Placement, res.Host = "cloud", ""
					applyPoolScore(&res, scored, nil, false)
					res.Reason = buildResolveReason(res)
					return true
				}
			}
			res.CloudUnavailable = true
			return false
		}
		hostPinned := false
		if useFanout {
			ranked, err := rankLinkedHosts(req.LinkedHosts, thisHost, statePolicy.Requires, profile, directives)
			if err != nil {
				return ResolveResult{}, err
			}
			res.Fanout, res.LinkedHosts = req.Fanout, ranked
			// Overrides apply to the effective local host, including the
			// "local" name used when route.this_host is unset. A linked pin
			// comes before a local one: this host is last.
			// As in the CLI local tier, only a host with configured
			// capabilities can fail the state's requirements.
			localBlocked := ""
			if directives.isExcluded(host) {
				localBlocked = "is excluded"
			} else if caps, ok, capErr := capabilitiesOf(host, profile); capErr != nil {
				return ResolveResult{}, capErr
			} else if ok && !hostSatisfies(caps, "", statePolicy.Requires) {
				localBlocked = fmt.Sprintf("lacks required capabilities %v", statePolicy.Requires)
			}
			linkedPinned := hasPinnedLinkedHost(ranked, directives)
			localPinned := !linkedPinned && localBlocked == "" && directives.isPinned(host)
			hostPinned = linkedPinned || localPinned
			if !localPinned {
				linkedHost, spill := linkedPlacement(ranked, req.Fanout, directives)
				if spill != "" && spillToCloud(spill) {
					return res, nil
				}
				if linkedHost != "" {
					res.Placement, res.Host = PlacementLinkedT3, linkedHost
				} else if localBlocked != "" {
					return ResolveResult{}, fmt.Errorf("route resolve: no eligible placement for T3 fan-out (local host %q %s and no linked or cloud host is available)", host, localBlocked)
				}
			}
		}
		scored, err := scorePoolSet(workPolicy.Pools, false, profile, policy, facts, launches, scoring, directives, req.Repo, instanceMap, true, now)
		if err != nil {
			// Work with no T3 candidate, such as a cloud-only work type, can
			// still fan out to cloud unless a host pin forbids it.
			if useFanout && !hostPinned && res.SpillReason == "" && spillToCloud(spillNoT3Candidates) {
				return res, nil
			}
			return ResolveResult{}, err
		}
		if scored.choice.Reason == capacity.ReasonAllExplicitOnly {
			return ResolveResult{}, &HostPoolRejection{Host: res.Host, Work: work}
		}
		applyPoolScore(&res, scored, instanceMap, true)
		res.Reason = buildResolveReason(res)
		return res, nil
	}

	// CLI and Multica modes walk state_pools[state].priority in declared order.
	if req.PreferCloud && mode == ResolveModeCLI && state == DefaultResolveState && explicitHost == "" {
		statePolicy.Priority = append([]string{"cloud"}, statePolicy.Priority...)
	}
	var cloudFallback *poolScoreOutcome
	for _, rawTier := range statePolicy.Priority {
		tier := strings.ToLower(strings.TrimSpace(rawTier))
		if tier == "" {
			continue
		}
		if tier == "cloud" {
			if explicitHost != "" {
				continue
			}
			if len(workPolicy.CloudPools) == 0 {
				continue
			}
			scored, err := scorePoolSet(workPolicy.CloudPools, true, profile, policy, facts, launches, scoring, directives, req.Repo, nil, false, now)
			if err != nil {
				continue
			}
			if scored.hasEligible || scored.pinnedMatch {
				res := baseResult
				res.Placement = "cloud"
				applyPoolScore(&res, scored, nil, false)
				res.Reason = buildResolveReason(res)
				return res, nil
			}
			if scored.choice.Reason != capacity.ReasonAllExplicitOnly {
				cloudFallback = &scored
			}
			continue
		}

		if tier == "local" {
			if explicitHost != "" && !strings.EqualFold(explicitHost, "local") && !strings.EqualFold(explicitHost, thisHost) {
				continue
			}
			localHost := thisHost
			if localHost == "" {
				localHost = "local"
			}
			if directives.isExcluded(localHost, "local") {
				continue
			}
			if thisHost != "" && len(statePolicy.Requires) > 0 {
				caps, hasHost, capErr := capabilitiesOf(thisHost, profile)
				if capErr != nil {
					return ResolveResult{}, capErr
				}
				if hasHost && !hostSatisfies(caps, "", statePolicy.Requires) {
					continue
				}
			}
			res := baseResult
			res.Placement = "local"
			res.Host = localHost
			res.Hosts = []string{localHost}
			if mode == ResolveModeMultica {
				res.MulticaRequires = multicaRequiresFor(statePolicy.Requires, tier)
			}
			if profile.Capacity != nil && len(profile.Capacity.Pools) > 0 {
				scored, err := scorePoolSet(workPolicy.Pools, false, profile, policy, facts, launches, scoring, directives, req.Repo, nil, false, now)
				if err != nil {
					continue
				}
				if scored.choice.Reason == capacity.ReasonAllExplicitOnly {
					return ResolveResult{}, &HostPoolRejection{Host: res.Host, Work: work}
				}
				applyPoolScore(&res, scored, nil, false)
			} else if len(workPolicy.Pools) > 0 {
				res.Pool = workPolicy.Pools[0]
			}
			res.Reason = buildResolveReason(res)
			return res, nil
		}

		// Capability-matched tier (worker_vm, idle_mac, prod_ro, macos_xcode, desktop_e2e, ...).
		hosts := matchingHostsForTier(tier, statePolicy.Requires, policy.HostCapabilities, profile, thisHost, explicitHost, directives, req.RequireRoutableHost, mode)
		if len(hosts) == 0 {
			continue
		}
		res := baseResult
		res.Placement = tier
		res.Host = hosts[0]
		res.Hosts = hosts
		if mode == ResolveModeMultica {
			res.MulticaRequires = multicaRequiresFor(statePolicy.Requires, tier)
		}
		if profile.Capacity != nil && len(profile.Capacity.Pools) > 0 {
			scored, err := scorePoolSet(workPolicy.Pools, false, profile, policy, facts, launches, scoring, directives, req.Repo, nil, false, now)
			if err != nil {
				continue
			}
			if scored.choice.Reason == capacity.ReasonAllExplicitOnly {
				return ResolveResult{}, &HostPoolRejection{Host: res.Host, Work: work}
			}
			applyPoolScore(&res, scored, nil, false)
		} else if len(workPolicy.Pools) > 0 {
			res.Pool = workPolicy.Pools[0]
		}
		res.Reason = buildResolveReason(res)
		return res, nil
	}

	// If explicit --host was given and matched no tier directly, check whether
	// it exists in host_capabilities or route.hosts and satisfies requires.
	if explicitHost != "" {
		if directives.isExcluded(explicitHost) {
			return ResolveResult{}, fmt.Errorf("requested host %q is excluded by an active override", explicitHost)
		}
		caps, ok, capErr := capabilitiesOf(explicitHost, profile)
		if capErr != nil {
			return ResolveResult{}, capErr
		}
		if ok && !hostSatisfies(caps, "", statePolicy.Requires) {
			return ResolveResult{}, fmt.Errorf("host %q does not satisfy required capabilities %v for state %q", explicitHost, statePolicy.Requires, state)
		}
		res := baseResult
		res.Placement = "explicit_host"
		res.Host = explicitHost
		res.Hosts = []string{explicitHost}
		if mode == ResolveModeMultica {
			res.MulticaRequires = append([]string(nil), statePolicy.Requires...)
		}
		if profile.Capacity != nil && len(profile.Capacity.Pools) > 0 {
			scored, err := scorePoolSet(workPolicy.Pools, false, profile, policy, facts, launches, scoring, directives, req.Repo, nil, false, now)
			if err != nil {
				return ResolveResult{}, err
			}
			if scored.choice.Reason == capacity.ReasonAllExplicitOnly {
				return ResolveResult{}, &HostPoolRejection{Host: res.Host, Work: work}
			}
			applyPoolScore(&res, scored, nil, false)
		}
		res.Reason = buildResolveReason(res)
		return res, nil
	}

	// If cloud pools existed (all over ceiling) and no subsequent tier had a host,
	// fall back to the least-used cloud candidate rather than failing.
	if cloudFallback != nil {
		res := baseResult
		res.Placement = "cloud"
		applyPoolScore(&res, *cloudFallback, nil, false)
		res.Reason = buildResolveReason(res)
		return res, nil
	}

	return ResolveResult{}, fmt.Errorf("no eligible host or pool found for work=%q state=%q mode=%q", work, state, mode)
}

type overrideDirectives struct {
	excluded      map[string]bool
	pinned        map[string]bool
	prefer        map[string]bool
	limits        map[string]capacityLimits
	accountLimits map[string]capacityLimits
	accountDrain  map[string]bool
}

func buildOverrideDirectives(overrides []RouteOverride) overrideDirectives {
	d := overrideDirectives{
		excluded:      map[string]bool{},
		pinned:        map[string]bool{},
		prefer:        map[string]bool{},
		limits:        map[string]capacityLimits{},
		accountLimits: map[string]capacityLimits{},
		accountDrain:  map[string]bool{},
	}
	for _, ov := range overrides {
		target := strings.ToLower(strings.TrimSpace(ov.Target))
		if target == "" {
			continue
		}
		action := strings.ToLower(strings.TrimSpace(ov.Action))
		if ov.AccountOnly {
			if action == OverrideActionDrain {
				d.accountDrain[target] = true
			}
		} else {
			switch action {
			case OverrideActionExclude:
				d.excluded[target] = true
			case OverrideActionPin:
				d.pinned[target] = true
			case OverrideActionPrefer, OverrideActionDrain:
				d.prefer[target] = true
			}
		}
		// Every target can match an account by name. Replay both kinds in
		// creation order there, but keep presets out of provider/pool matches.
		d.accountLimits[target] = d.accountLimits[target].withOverride(ov)
		if !ov.AccountOnly {
			d.limits[target] = d.limits[target].withOverride(ov)
		}
	}
	return d
}

func (d overrideDirectives) isExcluded(keys ...string) bool {
	for _, k := range keys {
		if k != "" && d.excluded[strings.ToLower(strings.TrimSpace(k))] {
			return true
		}
	}
	return false
}

func (d overrideDirectives) isPinned(keys ...string) bool {
	for _, k := range keys {
		if k != "" && d.pinned[strings.ToLower(strings.TrimSpace(k))] {
			return true
		}
	}
	return false
}

func (d overrideDirectives) isPreferred(keys ...string) bool {
	for _, k := range keys {
		if k != "" && d.prefer[strings.ToLower(strings.TrimSpace(k))] {
			return true
		}
	}
	return false
}

type capacityLimits struct {
	ceiling, reserve *float64
}

func (l capacityLimits) withOverride(ov RouteOverride) capacityLimits {
	if ov.Ceiling != nil {
		l.ceiling = ov.Ceiling
	} else if strings.EqualFold(ov.Action, OverrideActionDrain) && l.ceiling == nil {
		l.ceiling = new(DefaultDrainOverrideCeiling)
	}
	if ov.ReservePerDay != nil {
		l.reserve = ov.ReservePerDay
	}
	return l
}

func (l *capacityLimits) fillMissing(other capacityLimits) {
	if l.ceiling == nil {
		l.ceiling = other.ceiling
	}
	if l.reserve == nil {
		l.reserve = other.reserve
	}
}

func (d overrideDirectives) prefersCandidate(account string, keys ...string) bool {
	return d.accountDrain[strings.ToLower(strings.TrimSpace(account))] || d.isPreferred(account) || d.isPreferred(keys...)
}

func (d overrideDirectives) limitsFor(account string, keys ...string) capacityLimits {
	account = strings.ToLower(strings.TrimSpace(account))
	limits := d.accountLimits[account]
	for _, k := range keys {
		limits.fillMissing(d.limits[strings.ToLower(strings.TrimSpace(k))])
	}
	return limits
}

// pinRank returns the specificity of the strongest pin matching a candidate:
// 4 = account distinct from provider, 3 = pool/instance distinct from provider,
// 2 = harness/alias distinct from provider, 1 = generic provider (or key equal
// to provider), 0 = not pinned. Keeping account==provider at rank 1 preserves
// provider-wide pins like `--pin codex` across codex and codex-2.
func (d overrideDirectives) pinRank(account, scope, provider string, harnesses ...string) int {
	normProvider := strings.ToLower(strings.TrimSpace(provider))
	best := 0
	check := func(key string, distinctRank int) {
		nk := strings.ToLower(strings.TrimSpace(key))
		if nk == "" || !d.pinned[nk] {
			return
		}
		rank := distinctRank
		if nk == normProvider {
			rank = 1
		}
		if rank > best {
			best = rank
		}
	}
	check(account, 4)
	check(scope, 3)
	for _, h := range harnesses {
		check(h, 2)
	}
	check(normProvider, 1)
	return best
}

// CandidatePinRank reports the highest pin specificity matching a candidate
// against scope-matched overrides: account (4) > pool (3) > harness distinct
// from provider (2) > generic provider (1) > unpinned (0).
func CandidatePinRank(overrides []RouteOverride, account, pool, harness, provider string, harnessAliases ...string) int {
	d := buildOverrideDirectives(overrides)
	harnesses := make([]string, 0, 1+len(harnessAliases))
	harnesses = append(harnesses, harness)
	harnesses = append(harnesses, harnessAliases...)
	return d.pinRank(account, pool, provider, harnesses...)
}

// overrideTargetKeys returns non-account override keys in target precedence
// order: pool, then harness names distinct from provider, then provider (and
// any harness name equal to provider).
func overrideTargetKeys(pool, harness, provider string, harnessAliases ...string) []string {
	normProvider := strings.ToLower(strings.TrimSpace(provider))
	out := make([]string, 0, 3+len(harnessAliases))
	add := func(k string) {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || slices.Contains(out, k) {
			return
		}
		out = append(out, k)
	}
	add(pool)
	harnesses := make([]string, 0, 1+len(harnessAliases))
	harnesses = append(harnesses, harness)
	harnesses = append(harnesses, harnessAliases...)
	for _, h := range harnesses {
		nh := strings.ToLower(strings.TrimSpace(h))
		if nh != "" && nh != normProvider {
			add(nh)
		}
	}
	for _, h := range harnesses {
		add(h)
	}
	add(normProvider)
	return out
}

// ApplyCapacityOverrides uses the same target precedence as Resolve for
// already scope-matched overrides. Reserve alone never enables explicit routing.
func ApplyCapacityOverrides(c *capacity.Candidate, pool, harness string, overrides []RouteOverride, harnessAliases ...string) {
	d := buildOverrideDirectives(overrides)
	keys := overrideTargetKeys(pool, harness, c.Provider, harnessAliases...)
	limits := d.limitsFor(c.Account, keys...)
	c.CeilingOverride, c.ReserveOverride = limits.ceiling, limits.reserve
	pinned := d.isPinned(c.Account) || d.isPinned(keys...)
	c.Preferred = !pinned && d.prefersCandidate(c.Account, keys...)
	c.AllowExplicit = c.AllowExplicit || pinned || c.Preferred
}

type scoredCandidateEntry struct {
	pool         string
	poolOrder    int
	candidate    config.CapacityCandidate
	provider     string
	t3InstanceID string
	routingMode  string
	allowExpl    bool
	limits       capacityLimits
	pinRank      int
	pinned       bool
	preferred    bool
}

type poolScoreOutcome struct {
	winner      scoredCandidateEntry
	eval        capacity.Evaluation
	choice      capacity.Choice
	entries     []scoredCandidateEntry
	hasEligible bool
	pinnedMatch bool
}

func overrideEntryRank(pinRank int, preferred bool) int {
	if pinRank > 0 {
		return 1 + pinRank
	}
	if preferred {
		return 1
	}
	return 0
}

func scorePoolSet(
	poolNames []string,
	isCloud bool,
	profile config.Profile,
	policy *config.RoutingPolicy,
	facts *capacity.Facts,
	launches []capacity.Launch,
	scoring capacity.ScoringPolicy,
	directives overrideDirectives,
	repo string,
	instanceMap map[string]string,
	t3Mode bool,
	now time.Time,
) (poolScoreOutcome, error) {
	var allEntries []scoredCandidateEntry
	seen := map[string]int{}
	var excludedT3Instances map[string]bool
	recordExcludedT3 := func(account string) {
		if !t3Mode || len(instanceMap) == 0 {
			return
		}
		if inst, ok := lookupT3Instance(account, instanceMap); ok {
			if excludedT3Instances == nil {
				excludedT3Instances = map[string]bool{}
			}
			excludedT3Instances[inst] = true
		}
	}
	pools := map[string]config.CapacityPool{}
	if profile.Capacity != nil {
		pools = profile.Capacity.Pools
	}

	for poolOrder, poolName := range poolNames {
		pool, ok := pools[poolName]
		if !ok {
			continue
		}
		if directives.isExcluded(poolName) {
			for _, cand := range pool.Candidates {
				recordExcludedT3(cand.Account)
			}
			continue
		}
		for _, cand := range pool.Candidates {
			harness := cand.Harness
			if canonical, err := launchrecipe.CanonicalHarness(harness); err == nil {
				harness = canonical
			}
			provider := capacity.EffectiveProvider(harness, cand.Account)
			targetKeys := overrideTargetKeys(poolName, harness, provider, cand.Harness)
			if directives.isExcluded(cand.Account) || directives.isExcluded(targetKeys...) {
				recordExcludedT3(cand.Account)
				continue
			}
			if isCloud && strings.TrimSpace(repo) != "" && launchrecipe.RequiresCloudEnvironment(harness) {
				envs, fallback, err := config.CandidateCloudEnvironments(profile, pool, cand)
				if err != nil {
					continue
				}
				match, err := config.ResolveCloudEnvironment(envs, fallback, repo)
				if err != nil || match.EnvironmentID == "" {
					continue
				}
			}
			t3Inst := ""
			if t3Mode {
				var ok bool
				if len(instanceMap) > 0 {
					t3Inst, ok = lookupT3Instance(cand.Account, instanceMap)
				} else {
					t3Inst, ok = accountToT3Instance(cand.Account, nil)
				}
				if !ok {
					continue
				}
			}
			pinRank := directives.pinRank(cand.Account, poolName, provider, harness, cand.Harness)
			pinned := pinRank > 0
			preferred := directives.prefersCandidate(cand.Account, targetKeys...)
			limits := directives.limitsFor(cand.Account, targetKeys...)
			routingMode := policy.AccountRoutingMode(cand.Account)
			allowExpl := pinned || preferred

			cCopy := cand
			cCopy.Harness = harness
			entry := scoredCandidateEntry{
				pool:         poolName,
				poolOrder:    poolOrder,
				candidate:    cCopy,
				provider:     provider,
				t3InstanceID: t3Inst,
				routingMode:  routingMode,
				allowExpl:    allowExpl,
				limits:       limits,
				pinRank:      pinRank,
				pinned:       pinned,
				preferred:    preferred,
			}
			dedupKey := strings.Join([]string{harness, cand.Model, cand.Effort, cand.Account}, "\x00")
			if existingIdx, dup := seen[dedupKey]; dup {
				existing := &allEntries[existingIdx]
				if overrideEntryRank(pinRank, preferred) > overrideEntryRank(existing.pinRank, existing.preferred) {
					// Preserve the pool whose candidate actually matched the stronger
					// override (e.g. an alias or pool-targeted pin) so pool-scoped
					// delegation sees the same match, while retaining any limit
					// overrides already attached to the earlier entry.
					entry.limits.fillMissing(existing.limits)
					*existing = entry
				} else {
					existing.limits.fillMissing(limits)
				}
				continue
			}
			seen[dedupKey] = len(allEntries)
			allEntries = append(allEntries, entry)
		}
	}

	// If a pin or prefer override explicitly targets an account in another
	// configured pool (e.g. pinning explicit_only "devin" for coding), pull it
	// in so the operator's prescription works without rewriting work_types.
	if len(directives.pinned) > 0 || len(directives.prefer) > 0 || len(directives.accountDrain) > 0 {
		allEntries = appendOverriddenEntries(allEntries, seen, pools, isCloud, profile, policy, directives, repo, instanceMap, t3Mode)
	}

	// In T3 mode with explicit --instances and no matching configured pools,
	// synthesize candidates directly from the provided instances so fleet-pick-account
	// fallback stays functional even on minimal configs. First scan all configured
	// local pools for candidate-level (account/harness/alias/provider) exclusions so
	// an alias exclusion defined in another local pool is never resurrected by
	// synthesis, while cloud-only harness exclusions (e.g. antigravity-cloud) never
	// exclude local T3 instances.
	if len(allEntries) == 0 && t3Mode && len(instanceMap) > 0 {
		for _, pool := range pools {
			for _, cand := range pool.Candidates {
				harness := cand.Harness
				if canonical, err := launchrecipe.CanonicalHarness(harness); err == nil {
					harness = canonical
				}
				if launchrecipe.CloudLaunch(harness) || harness == "devin-cloud" {
					continue
				}
				provider := capacity.EffectiveProvider(harness, cand.Account)
				targetKeys := overrideTargetKeys("", harness, provider, cand.Harness)
				if directives.isExcluded(cand.Account) || directives.isExcluded(targetKeys...) {
					recordExcludedT3(cand.Account)
				}
			}
		}
		allEntries = synthesizeT3Entries(instanceMap, excludedT3Instances, policy, directives)
	}

	if len(allEntries) == 0 {
		return poolScoreOutcome{}, fmt.Errorf("no matching candidates in pools %v", poolNames)
	}

	// Apply pin directive if any candidate matched a pin override, keeping the
	// strongest pin specificity (account > pool/instance > harness > provider).
	maxPinRank := 0
	for _, e := range allEntries {
		if e.pinRank > maxPinRank {
			maxPinRank = e.pinRank
		}
	}
	pinnedMatch := false
	if maxPinRank > 0 {
		allEntries = filterEntries(allEntries, func(e scoredCandidateEntry) bool { return e.pinRank == maxPinRank })
		pinnedMatch = true
	}

	// Apply prefer/drain directive: try preferred entries first; if one is eligible,
	// pick it immediately, otherwise spill over to all entries.
	if !pinnedMatch {
		preferredEntries := filterEntries(allEntries, func(e scoredCandidateEntry) bool { return e.preferred })
		if len(preferredEntries) > 0 {
			outcome := runCapacityScore(preferredEntries, profile, facts, launches, scoring, now)
			if outcome.hasEligible {
				return outcome, nil
			}
		}
	}

	// When quality_strict is true and multiple pools are present, evaluate pools
	// in declared priority order and accept the first pool with an eligible candidate.
	if scoring.QualityStrict && !pinnedMatch {
		byPool := groupEntriesByPoolOrder(allEntries)
		if len(byPool) > 1 {
			for _, group := range byPool {
				outcome := runCapacityScore(group, profile, facts, launches, scoring, now)
				if outcome.hasEligible {
					return outcome, nil
				}
			}
		}
	}

	outcome := runCapacityScore(allEntries, profile, facts, launches, scoring, now)
	outcome.pinnedMatch = pinnedMatch
	return outcome, nil
}

func appendOverriddenEntries(
	entries []scoredCandidateEntry,
	seen map[string]int,
	pools map[string]config.CapacityPool,
	isCloud bool,
	profile config.Profile,
	policy *config.RoutingPolicy,
	directives overrideDirectives,
	repo string,
	instanceMap map[string]string,
	t3Mode bool,
) []scoredCandidateEntry {
	poolNames := make([]string, 0, len(pools))
	for name := range pools {
		poolNames = append(poolNames, name)
	}
	sort.Strings(poolNames)
	for _, poolName := range poolNames {
		if directives.isExcluded(poolName) {
			continue
		}
		pool := pools[poolName]
		for _, cand := range pool.Candidates {
			harness := cand.Harness
			if canonical, err := launchrecipe.CanonicalHarness(harness); err == nil {
				harness = canonical
			}
			candIsCloud := launchrecipe.CloudLaunch(harness) || harness == "devin-cloud"
			if isCloud != candIsCloud {
				continue
			}
			provider := capacity.EffectiveProvider(harness, cand.Account)
			targetKeys := overrideTargetKeys(poolName, harness, provider, cand.Harness)
			if directives.isExcluded(cand.Account) || directives.isExcluded(targetKeys...) {
				continue
			}
			pinRank := directives.pinRank(cand.Account, poolName, provider, harness, cand.Harness)
			pinned := pinRank > 0
			preferred := directives.prefersCandidate(cand.Account, targetKeys...)
			if !pinned && !preferred {
				continue
			}
			if isCloud && strings.TrimSpace(repo) != "" && launchrecipe.RequiresCloudEnvironment(harness) {
				envs, fallback, err := config.CandidateCloudEnvironments(profile, pool, cand)
				if err != nil {
					continue
				}
				match, err := config.ResolveCloudEnvironment(envs, fallback, repo)
				if err != nil || match.EnvironmentID == "" {
					continue
				}
			}
			t3Inst := ""
			if t3Mode {
				var ok bool
				if len(instanceMap) > 0 {
					t3Inst, ok = lookupT3Instance(cand.Account, instanceMap)
				} else {
					t3Inst, ok = accountToT3Instance(cand.Account, nil)
				}
				if !ok {
					continue
				}
			}
			dedupKey := strings.Join([]string{harness, cand.Model, cand.Effort, cand.Account}, "\x00")
			cCopy := cand
			cCopy.Harness = harness
			entry := scoredCandidateEntry{
				pool:         poolName,
				poolOrder:    len(pools) + 1,
				candidate:    cCopy,
				provider:     provider,
				t3InstanceID: t3Inst,
				routingMode:  policy.AccountRoutingMode(cand.Account),
				allowExpl:    true,
				limits:       directives.limitsFor(cand.Account, targetKeys...),
				pinRank:      pinRank,
				pinned:       pinned,
				preferred:    preferred,
			}
			if existingIdx, dup := seen[dedupKey]; dup {
				existing := &entries[existingIdx]
				if overrideEntryRank(pinRank, preferred) > overrideEntryRank(existing.pinRank, existing.preferred) {
					entry.limits.fillMissing(existing.limits)
					*existing = entry
				} else {
					existing.limits.fillMissing(entry.limits)
				}
				continue
			}
			seen[dedupKey] = len(entries)
			entries = append(entries, entry)
		}
	}
	return entries
}

func synthesizeT3Entries(instanceMap map[string]string, excludedInstances map[string]bool, policy *config.RoutingPolicy, directives overrideDirectives) []scoredCandidateEntry {
	accounts := make([]string, 0, len(instanceMap))
	for acct := range instanceMap {
		accounts = append(accounts, acct)
	}
	sort.Strings(accounts)
	var out []scoredCandidateEntry
	for _, acct := range accounts {
		inst := instanceMap[acct]
		provider := capacity.EffectiveProvider("", acct)
		harnesses := t3SynthHarnesses(provider)
		targetKeys := t3SynthTargetKeys(acct, inst, provider)
		if excludedInstances[inst] || directives.isExcluded(targetKeys...) {
			continue
		}
		pinRank := directives.pinRank(acct, inst, provider, harnesses...)
		pinned := pinRank > 0
		preferred := !pinned && directives.prefersCandidate(acct, targetKeys...)
		harness := provider
		if provider == "gemini" {
			harness = "antigravity"
		}
		out = append(out, scoredCandidateEntry{
			candidate:    config.CapacityCandidate{Harness: harness, Account: acct},
			provider:     provider,
			t3InstanceID: inst,
			routingMode:  policy.AccountRoutingMode(acct),
			allowExpl:    pinned || preferred,
			limits:       directives.limitsFor(acct, targetKeys...),
			pinRank:      pinRank,
			pinned:       pinned,
			preferred:    preferred,
		})
	}
	return out
}

func runCapacityScore(
	entries []scoredCandidateEntry,
	profile config.Profile,
	facts *capacity.Facts,
	launches []capacity.Launch,
	scoring capacity.ScoringPolicy,
	now time.Time,
) poolScoreOutcome {
	settings := config.Capacity{}
	if profile.Capacity != nil {
		settings = *profile.Capacity
	}
	maxAge := time.Duration(settings.MaxAge()) * time.Second
	epsilon, expectedCost := settings.DrainBudget()
	input := capacity.Input{
		Facts:        facts,
		Launches:     launches,
		LaunchDebit:  settings.Debit(),
		Policy:       capacity.ModeDrainBeforeReset,
		Epsilon:      epsilon,
		ExpectedCost: expectedCost,
		Scoring:      &scoring,
		MaxAge:       maxAge,
		Now:          now,
	}
	for _, entry := range entries {
		input.Candidates = append(input.Candidates, capacity.Candidate{
			Account:         entry.candidate.Account,
			Provider:        entry.provider,
			Windows:         entry.candidate.Windows,
			Threshold:       settings.Threshold(entry.candidate),
			Exempt:          entry.candidate.CutoffExempt,
			RoutingMode:     entry.routingMode,
			AllowExplicit:   entry.allowExpl,
			CeilingOverride: entry.limits.ceiling,
			ReservePerDay:   profile.RoutingPolicy.AccountReservePerDay(entry.candidate.Account),
			ReserveOverride: entry.limits.reserve,
		})
	}
	choice := capacity.Select(input)
	winnerEval := choice.Evaluations[choice.Index]
	return poolScoreOutcome{
		winner:      entries[choice.Index],
		eval:        winnerEval,
		choice:      choice,
		entries:     entries,
		hasEligible: winnerEval.Eligible,
	}
}

func applyPoolScore(res *ResolveResult, outcome poolScoreOutcome, instanceMap map[string]string, t3Mode bool) {
	res.Pool = outcome.winner.pool
	res.Harness = outcome.winner.candidate.Harness
	res.Model = outcome.winner.candidate.Model
	res.Effort = outcome.winner.candidate.Effort
	res.Account = outcome.winner.candidate.Account
	res.Provider = outcome.winner.provider
	res.EffectiveCeiling = outcome.eval.EffectiveCeiling
	res.BankedResetUnlocked = outcome.eval.BankedResetUnlocked
	res.SelectionMode = outcome.choice.Mode
	res.SelectionReason = outcome.choice.Reason
	if t3Mode {
		if outcome.winner.t3InstanceID != "" {
			res.T3ProviderInstanceID = outcome.winner.t3InstanceID
		} else {
			res.T3ProviderInstanceID = AccountToT3Instance(outcome.winner.candidate.Account, instanceMap)
		}
	}
	res.Considered = make([]ResolveCandidate, len(outcome.choice.Evaluations))
	for i, ev := range outcome.choice.Evaluations {
		entry := outcome.entries[i]
		rc := ResolveCandidate{
			Pool:                entry.pool,
			Harness:             entry.candidate.Harness,
			Model:               entry.candidate.Model,
			Account:             ev.Account,
			Provider:            ev.Provider,
			Window:              ev.Window,
			EffectiveCeiling:    ev.EffectiveCeiling,
			ReservePerDay:       ev.ReservePerDay,
			HoursToReset:        ev.HoursToReset,
			Eligible:            ev.Eligible,
			ExplicitOnly:        ev.ExplicitOnly,
			BankedResetUnlocked: ev.BankedResetUnlocked,
			StrandedRate:        ev.StrandedRate,
		}
		if t3Mode {
			if entry.t3InstanceID != "" {
				rc.T3ProviderInstanceID = entry.t3InstanceID
			} else {
				rc.T3ProviderInstanceID = AccountToT3Instance(ev.Account, instanceMap)
			}
		}
		if ev.UsageKnown {
			used := ev.UsedRatio
			rc.UsedRatio = &used
		}
		res.Considered[i] = rc
	}
}

func matchingHostsForTier(
	tier string,
	requires []string,
	hostCaps map[string][]string,
	profile config.Profile,
	thisHost string,
	explicitHost string,
	directives overrideDirectives,
	requireRoutable bool,
	mode string,
) []string {
	var hosts []string
	for host, caps := range hostCaps {
		if directives.isExcluded(host) {
			continue
		}
		if explicitHost != "" && !strings.EqualFold(host, explicitHost) {
			continue
		}
		if !hostSatisfies(caps, tier, requires) {
			continue
		}
		if requireRoutable && !hostIsRoutable(host, thisHost, profile) {
			continue
		}
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)

	// Apply host pin/prefer overrides.
	pinned := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if directives.isPinned(h) {
			pinned = append(pinned, h)
		}
	}
	if len(pinned) > 0 {
		return pinned
	}
	preferred := make([]string, 0, len(hosts))
	rest := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if directives.isPreferred(h) {
			preferred = append(preferred, h)
		} else {
			rest = append(rest, h)
		}
	}
	ordered := append(preferred, rest...)
	// In CLI mode, if thisHost itself satisfies the tier and no host override
	// chose otherwise, keep it first to avoid unnecessary SSH hops.
	if mode == ResolveModeCLI && len(preferred) == 0 && thisHost != "" {
		idx := -1
		for i, h := range ordered {
			if h == thisHost {
				idx = i
				break
			}
			if idx < 0 && strings.EqualFold(h, thisHost) {
				idx = i
			}
		}
		if idx > 0 {
			h := ordered[idx]
			ordered = append([]string{h}, append(ordered[:idx], ordered[idx+1:]...)...)
		}
	}
	return ordered
}

func hostSatisfies(caps []string, tier string, requires []string) bool {
	have := make(map[string]bool, len(caps))
	for _, c := range caps {
		have[normalizeCap(c)] = true
	}
	if tier != "" && tier != "local" && tier != "cloud" {
		if !have[normalizeCap(tier)] {
			return false
		}
	}
	for _, req := range requires {
		if normalizeCap(req) == "local" {
			continue
		}
		if !have[normalizeCap(req)] {
			return false
		}
	}
	return true
}

func hostIsRoutable(host, thisHost string, profile config.Profile) bool {
	if thisHost != "" && strings.EqualFold(host, thisHost) {
		return true
	}
	if profile.Route == nil {
		return false
	}
	if _, ok := profile.Route.SSHHosts[host]; ok {
		return true
	}
	for alias, id := range profile.Route.Hosts {
		if strings.EqualFold(id, host) || strings.EqualFold(alias, host) {
			return true
		}
	}
	return false
}

func normalizeCap(v string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(v)), "_", "-")
}

func multicaRequiresFor(requires []string, tier string) []string {
	out := make([]string, 0, len(requires)+1)
	for _, r := range requires {
		if s := strings.TrimSpace(r); s != "" {
			out = appendUnique(out, s)
		}
	}
	if len(out) == 0 && tier != "" && tier != "cloud" && tier != "local" {
		out = append(out, tier)
	}
	return out
}

func buildResolveReason(res ResolveResult) string {
	parts := []string{fmt.Sprintf("work=%s state=%s placement=%s", res.Work, res.State, res.Placement)}
	if res.Host != "" {
		parts = append(parts, "host="+res.Host)
	}
	if res.SpillReason != "" {
		parts = append(parts, "spill="+res.SpillReason)
	}
	if res.CloudUnavailable {
		parts = append(parts, "cloud_unavailable=true")
	}
	if res.Pool != "" {
		parts = append(parts, "pool="+res.Pool)
	}
	if res.Account != "" {
		parts = append(parts, "account="+res.Account)
	}
	if res.SelectionReason != "" {
		parts = append(parts, "selection="+res.SelectionReason)
	}
	if res.BankedResetUnlocked {
		parts = append(parts, "banked_reset_unlocked=true")
	}
	if len(res.ActiveOverrides) > 0 {
		ids := make([]string, len(res.ActiveOverrides))
		for i, ov := range res.ActiveOverrides {
			ids[i] = ov.Action + ":" + ov.Target
		}
		parts = append(parts, "overrides="+strings.Join(ids, ","))
	}
	return strings.Join(parts, " ")
}

func filterEntries(entries []scoredCandidateEntry, keep func(scoredCandidateEntry) bool) []scoredCandidateEntry {
	var out []scoredCandidateEntry
	for _, e := range entries {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

func t3SynthHarnesses(provider string) []string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "cursor":
		return []string{"cursor-agent"}
	case "claude":
		return []string{"claude-code"}
	case "antigravity", "gemini":
		return []string{"antigravity", "agy"}
	default:
		return nil
	}
}

// t3SynthTargetKeys returns override lookup keys for a synthesized local T3
// instance in precedence order: account, instance ID distinct from provider,
// local harness names/aliases distinct from provider, then provider (and any
// instance ID equal to provider). Cloud/remote harnesses (e.g. antigravity-cloud)
// are never included so cloud overrides do not target local T3 instances.
func t3SynthTargetKeys(acct, inst, provider string) []string {
	normProvider := strings.ToLower(strings.TrimSpace(provider))
	out := make([]string, 0, 5)
	add := func(k string) {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || slices.Contains(out, k) {
			return
		}
		out = append(out, k)
	}
	add(acct)
	if normInst := strings.ToLower(strings.TrimSpace(inst)); normInst != "" && normInst != normProvider {
		add(normInst)
	}
	for _, h := range t3SynthHarnesses(normProvider) {
		if h != normProvider {
			add(h)
		}
	}
	add(inst)
	add(normProvider)
	return out
}

func groupEntriesByPoolOrder(entries []scoredCandidateEntry) [][]scoredCandidateEntry {
	byOrder := map[int][]scoredCandidateEntry{}
	var orders []int
	for _, e := range entries {
		if _, ok := byOrder[e.poolOrder]; !ok {
			orders = append(orders, e.poolOrder)
		}
		byOrder[e.poolOrder] = append(byOrder[e.poolOrder], e)
	}
	sort.Ints(orders)
	groups := make([][]scoredCandidateEntry, 0, len(orders))
	for _, order := range orders {
		groups = append(groups, byOrder[order])
	}
	return groups
}

// MapT3Instances maps a list of T3 providerInstanceIds (e.g. claudeAgent,
// claudeAgent_2, codex, codex_2, cursor, antigravity) to plan account IDs.
func MapT3Instances(instanceIDs []string) map[string]string {
	if len(instanceIDs) == 0 {
		return nil
	}
	out := make(map[string]string, len(instanceIDs))
	for _, raw := range instanceIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		acct := T3InstanceToAccount(id)
		if acct != "" {
			if _, exists := out[acct]; !exists {
				out[acct] = id
			}
		}
	}
	return out
}

// T3InstanceToAccount translates a T3 providerInstanceId into a capacity facts
// account ID using the same rule as fleet-pick-account / omi-pick-account.
func T3InstanceToAccount(instanceID string) string {
	id := strings.TrimSpace(instanceID)
	lower := strings.ToLower(id)
	var family string
	switch {
	case strings.HasPrefix(lower, "claudeagent") || strings.HasPrefix(lower, "claude"):
		family = "claude"
	case strings.HasPrefix(lower, "codex"):
		family = "codex"
	case strings.HasPrefix(lower, "cursor"):
		family = "cursor"
	case strings.HasPrefix(lower, "antigravity"):
		return "antigravity"
	case strings.HasPrefix(lower, "devin"):
		return "devin"
	default:
		return ""
	}
	num := trailingDigits(id)
	if num == "" {
		num = "1"
	}
	n, err := strconv.Atoi(num)
	if err != nil || n < 1 {
		n = 1
	}
	plan := fmt.Sprintf("%s-%d", family, n)
	if plan == "codex-1" {
		return "codex"
	}
	return plan
}

// AccountToT3Instance maps a capacity account ID to a T3 providerInstanceId,
// preferring an explicit instanceMap from --instances when present. Returns ""
// when the account has no known T3 provider instance mapping.
func AccountToT3Instance(account string, instanceMap map[string]string) string {
	inst, _ := accountToT3Instance(account, instanceMap)
	return inst
}

func accountToT3Instance(account string, instanceMap map[string]string) (string, bool) {
	if inst, ok := lookupT3Instance(account, instanceMap); ok {
		return inst, true
	}
	acct := strings.ToLower(strings.TrimSpace(account))
	switch acct {
	case "claude-1":
		return "claudeAgent", true
	case "claude-2":
		return "claudeAgent_2", true
	case "codex":
		return "codex", true
	case "codex-2":
		return "codex_2", true
	case "cursor-1", "cursor-2":
		return "cursor", true
	case "antigravity":
		return "antigravity", true
	case "devin":
		return "devin", true
	default:
		if suffix, ok := strings.CutPrefix(acct, "claude-"); ok && suffix != "" {
			return "claudeAgent_" + suffix, true
		}
		if suffix, ok := strings.CutPrefix(acct, "codex-"); ok && suffix != "" {
			return "codex_" + suffix, true
		}
		if suffix, ok := strings.CutPrefix(acct, "cursor-"); ok && suffix != "" {
			return "cursor_" + suffix, true
		}
		return "", false
	}
}

func lookupT3Instance(account string, instanceMap map[string]string) (string, bool) {
	if len(instanceMap) == 0 {
		return "", false
	}
	acct := strings.ToLower(strings.TrimSpace(account))
	if inst, ok := instanceMap[acct]; ok {
		return inst, true
	}
	// Cursor hosts often register a single "cursor" instance backed by cursor-2.
	if acct == "cursor-2" {
		if inst, ok := instanceMap["cursor-1"]; ok {
			return inst, true
		}
	}
	return "", false
}

func trailingDigits(s string) string {
	end := len(s)
	start := end
	for start > 0 && s[start-1] >= '0' && s[start-1] <= '9' {
		start--
	}
	return s[start:end]
}
