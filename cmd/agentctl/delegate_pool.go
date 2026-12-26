package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// recentLaunchScanLimit bounds the journal read a pool does before launching.
const recentLaunchScanLimit = 3 * time.Second

// poolSelection is one pool's outcome. The zero value means no pool was named
// or inferred, so a request naming a family or model takes the default account.
type poolSelection struct {
	resolution delegation.Resolution
	executable string
	capacity   *model.DelegationCapacity
	warnings   []output.Warning
	// cloud is the chosen cloud candidate's saved environment for the target
	// repository; nil for a local candidate.
	cloud *config.CloudEnvironmentMatch
}

type viablePoolCandidate struct {
	candidate  config.CapacityCandidate
	resolution delegation.Resolution
	cloud      *config.CloudEnvironmentMatch
}

// describePoolModels enriches a strict pool_conflict after decoding failed.
// Only report configured values, and never attribute local pools to an SSH host.
func (a *app) describePoolModels(c common, body []byte, problem *output.Error) {
	var req delegation.Request
	if json.Unmarshal(body, &req) != nil {
		return
	}
	_, profile, err := a.resolveProfile(c)
	if err != nil || profile.Capacity == nil {
		return
	}
	if _, local, _ := resolveDelegateHost(req.Selector.Host, profile); !local {
		return
	}
	name := strings.ToLower(strings.TrimSpace(req.Selector.Pool))
	pool, ok := profile.Capacity.Pools[name]
	if !ok {
		return
	}
	var models []string
	for _, candidate := range pool.Candidates {
		models = append(models, strings.TrimSpace(candidate.Model))
	}
	sort.Strings(models)
	models = slices.Compact(models)
	problem.WithDetail("pool", name).WithDetail("configured_models", models)
	problem.Message = fmt.Sprintf("Pool %q is configured for %s. Omit selector.model or choose a pool configured for the desired model and name only that pool.", name, strings.Join(models, ", "))
}

// selectDelegatePool picks one account from published facts. Unusable facts or
// an unreadable journal send drain selection through the legacy policy.
func (a *app) selectDelegatePool(ctx context.Context, c common, profile config.Profile, selector delegation.Selector, cloudRequest cloudEnvironmentRequest) (poolSelection, *output.Error) {
	var pools map[string]config.CapacityPool
	if profile.Capacity != nil {
		pools = profile.Capacity.Pools
	}
	pool, ok := pools[selector.Pool]
	if !ok {
		names := make([]string, 0, len(pools))
		for name := range pools {
			names = append(names, name)
		}
		sort.Strings(names)
		return poolSelection{}, delegateError(output.CodeUsage, "delegate_unknown_pool", "selector.pool names no configured pool").WithDetail("configured_pools", names)
	}
	selection := poolSelection{}
	viable := make([]viablePoolCandidate, 0, len(pool.Candidates))
	entries := delegateEntries(profile)
	for _, candidate := range pool.Candidates {
		resolution, err := resolvePoolCandidate(candidate, entries)
		if err != nil {
			selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_candidate_unresolved",
				Message: "a pool candidate has no matching agent_preferences entry and was skipped", Details: map[string]any{"pool": selector.Pool, "account": candidate.Account, "model": candidate.Model}})
			continue
		}
		viable = append(viable, viablePoolCandidate{candidate: candidate, resolution: resolution})
	}
	if len(viable) == 0 {
		return poolSelection{}, delegateError(output.CodeCapabilityUnavailable, "delegate_pool_no_candidate", "no pool candidate matches this profile's agent_preferences").WithDetail("pool", selector.Pool)
	}
	// Cloud environments are account- and repository-scoped: drop accounts that
	// cannot open the target before capacity ranks the rest.
	viable, cloudWarnings, cloudProblem := filterCloudPoolCandidates(profile, selector.Pool, pool, viable, cloudRequest)
	selection.warnings = append(selection.warnings, cloudWarnings...)
	if cloudProblem != nil {
		cloudProblem.Warnings = append(cloudProblem.Warnings, selection.warnings...)
		return poolSelection{}, cloudProblem
	}

	settings := *profile.Capacity
	policy := settings.PoolPolicy(pool)
	drain := policy != capacity.ModeSoonestReset
	now := a.now()
	maxAge := time.Duration(settings.MaxAge()) * time.Second
	facts, status := capacity.Load(settings.File, maxAge, now)
	var age *int64
	if facts != nil {
		seconds := int64(now.Sub(facts.GeneratedAt) / time.Second)
		age = &seconds
	}
	if status != capacity.StatusOK {
		facts = nil
	}
	if drain && status != capacity.StatusOK {
		selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_facts_unusable",
			Message: "capacity facts are unusable, so the pool used soonest_reset", Details: map[string]any{"pool": selector.Pool, "facts_status": status}})
	} else if status == capacity.StatusMissing || status == capacity.StatusStale || status == capacity.StatusInvalid {
		selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_facts_unusable",
			Message: "capacity facts are unusable, so the pool used its configured order", Details: map[string]any{"pool": selector.Pool, "facts_status": status}})
	}
	recent, recentProblem := a.recentPoolLaunches(ctx, c, now, maxAge)
	if recentProblem != nil {
		message := "recent launches could not be read, so the choice ignored them"
		if drain {
			policy = capacity.ModeSoonestReset
			message = "recent launches could not be read, so the pool used soonest_reset without launch debits"
		}
		selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_recent_launches_unread",
			Message: message, Details: map[string]any{"pool": selector.Pool}})
	}

	epsilon, expectedCost := settings.DrainBudget()
	input := capacity.Input{Facts: facts, Launches: recent, LaunchDebit: settings.Debit(), MaxAge: maxAge, Now: now,
		Policy: policy, Epsilon: epsilon, ExpectedCost: expectedCost}
	var activeOverrides []route.RouteOverride
	if profile.RoutingPolicy != nil {
		taskLength, qualityStrict := capacity.TaskLengthLong, true
		if workKey := strings.ToLower(strings.TrimSpace(selector.Work)); workKey != "" {
			if wt, ok := profile.RoutingPolicy.WorkTypes[workKey]; ok {
				taskLength, qualityStrict = wt.TaskLength, wt.QualityStrict
			}
		}
		scoring := profile.RoutingPolicy.EffectiveScoring(taskLength, qualityStrict)
		input.Scoring = &scoring
		if path, err := route.DefaultOverridesPath(); err == nil {
			if loaded, err := route.LoadOverrides(path); err == nil {
				state := selector.State
				if state == "" {
					state = route.DefaultResolveState
				}
				activeOverrides = route.MatchingOverrides(loaded, facts, selector.Work, state, now)
			}
		}
	}
	viable = filterPoolCandidatesByOverrides(viable, selector.Pool, activeOverrides)
	if len(viable) == 0 {
		return poolSelection{}, delegateError(output.CodeCapabilityUnavailable, "delegate_pool_excluded", "all pool candidates are excluded by active route overrides").WithDetail("pool", selector.Pool)
	}
	for _, item := range viable {
		harness, configuredHarness := poolCandidateHarnesses(item)
		cand := capacity.Candidate{
			Account:   item.candidate.Account,
			Provider:  capacity.EffectiveProvider(harness, item.candidate.Account),
			Windows:   item.candidate.Windows,
			Threshold: settings.Threshold(item.candidate),
			Exempt:    item.candidate.CutoffExempt,
		}
		if profile.RoutingPolicy != nil {
			cand.RoutingMode = profile.RoutingPolicy.AccountRoutingMode(item.candidate.Account)
			cand.ReservePerDay = profile.RoutingPolicy.AccountReservePerDay(item.candidate.Account)
		}
		route.ApplyCapacityOverrides(&cand, selector.Pool, harness, activeOverrides, configuredHarness)
		input.Candidates = append(input.Candidates, cand)
	}
	choice := capacity.Select(input)
	if choice.Reason == capacity.ReasonAllExplicitOnly || choice.Index < 0 || choice.Index >= len(viable) {
		return poolSelection{}, delegateError(output.CodeCapabilityUnavailable, "delegate_pool_explicit_only", "all pool candidates are explicit_only; pass an explicit override or name the harness directly").WithDetail("pool", selector.Pool)
	}
	if policy != capacity.ModeSoonestReset && facts != nil && choice.Mode == capacity.ModeSoonestReset {
		selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_window_unusable",
			Message: "a capacity window observation is unusable, so the pool used soonest_reset", Details: map[string]any{"pool": selector.Pool}})
	}
	chosen := viable[choice.Index]
	considered := make([]model.CapacityEvaluation, len(choice.Evaluations))
	for i, evaluation := range choice.Evaluations {
		candidate := viable[i].candidate
		if choice.Mode == capacity.ModeDrainBeforeReset {
			var fields []string
			if settings.SwitchThreshold != nil || candidate.SwitchThreshold != nil {
				fields = append(fields, "switch_threshold")
			}
			if candidate.CutoffExempt {
				fields = append(fields, "cutoff_exempt")
			}
			if len(fields) > 0 {
				selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_policy_overrides_limits",
					Message: "configured capacity limits apply only with soonest_reset", Details: map[string]any{"pool": selector.Pool, "account": candidate.Account, "fields": fields}})
			}
		}
		considered[i] = model.CapacityEvaluation{Account: evaluation.Account, Model: candidate.Model, Window: evaluation.Window, Threshold: evaluation.Threshold,
			CutoffExempt: evaluation.Exempt, Eligible: evaluation.Eligible, RecentLaunches: evaluation.RecentLaunches}
		if evaluation.UsageKnown {
			used := evaluation.UsedRatio
			considered[i].UsedRatio = &used
		}
	}
	if choice.Reason == capacity.ReasonAllOverThreshold {
		selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_all_over_threshold",
			Message: "every pool candidate is over its threshold, so the smallest overage wins", Details: map[string]any{"pool": selector.Pool, "account": chosen.candidate.Account}})
	}
	if status == capacity.StatusOK && !choice.Evaluations[choice.Index].UsageKnown {
		selection.warnings = append(selection.warnings, output.Warning{Code: "capacity_account_unobserved",
			Message: "the chosen account has no usable usage in the capacity facts", Details: map[string]any{"pool": selector.Pool, "account": chosen.candidate.Account}})
	}
	selection.resolution = chosen.resolution
	selection.executable = chosen.candidate.Executable
	selection.cloud = chosen.cloud
	selection.capacity = &model.DelegationCapacity{Pool: selector.Pool, Mode: choice.Mode, Account: chosen.candidate.Account, Reason: choice.Reason, FactsStatus: status, FactsAgeSeconds: age, Considered: considered}
	return selection, nil
}

// resolvePoolCandidate keeps agent_preferences the one allowlist, so a pool can
// only choose among models a person could already name.
func resolvePoolCandidate(candidate config.CapacityCandidate, entries []delegation.Entry) (delegation.Resolution, error) {
	harness, err := launchrecipe.CanonicalHarness(candidate.Harness)
	if err != nil {
		return delegation.Resolution{}, err
	}
	selector := delegation.Selector{Harness: harness, Model: candidate.Model}
	if candidate.Effort != "" {
		selector.Settings = &delegation.Settings{Effort: candidate.Effort}
	}
	resolution, err := delegation.Resolve(selector, entries)
	if err != nil {
		return delegation.Resolution{}, err
	}
	// The caller never named this effort. Recording it as defaulted lets a
	// follow-up turn keep it rather than reading the provider's current profile.
	if candidate.Effort != "" {
		resolution.Defaulted = append(resolution.Defaulted, "effort")
	}
	return resolution, nil
}

// recentPoolLaunches reads local pool work. Selection compares completion times
// to each window's observation, so usage already measured is not debited again.
// Running work always reserves room; long-running work is retained by completion
// time rather than creation time.
func (a *app) recentPoolLaunches(ctx context.Context, c common, now time.Time, window time.Duration) ([]capacity.Launch, error) {
	ctx, cancel := context.WithTimeout(ctx, recentLaunchScanLimit)
	defer cancel()
	path, err := a.journalPath(c)
	if err != nil {
		return nil, err
	}
	journal, err := openJournalWithBusyBudget(ctx, path, store.Options{ReadOnly: true}, true, c.journalBusyBudget)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer journal.Close()
	executions, err := journal.ListExecutions(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("list executions: %w", err)
	}
	var launches []capacity.Launch
	for _, execution := range executions {
		if execution.RemoteForwarded() || execution.Delegation == nil || execution.Delegation.Capacity == nil {
			continue
		}
		if execution.TerminalAt == nil || !execution.TerminalAt.Before(now.Add(-window)) {
			launches = append(launches, capacity.Launch{Account: execution.Delegation.Capacity.Account, TerminalAt: execution.TerminalAt})
		}
	}
	return launches, nil
}

// pooledJournalSelector stores the resolved harness and model in place of the
// pool. An older binary decodes this record strictly and would read a pool-only
// selector as corrupt. The pool stays in the capacity record, and the request
// digest still covers the original.
func pooledJournalSelector(requested delegation.Selector, selected delegation.Entry) delegation.Selector {
	journaled := delegation.Selector{Harness: selected.Harness, Model: selected.Model, Host: requested.Host}
	if requested.Settings != nil {
		settings := *requested.Settings
		journaled.Settings = &settings
	}
	return journaled
}

// poolInference is the outcome of matching a family or model request to a
// pool. An empty pool means the request keeps its catalog resolution.
type poolInference struct {
	pool     string
	from     string
	warnings []output.Warning
}

// inferDelegatePool finds the one pool whose candidates all run the harness and
// model a family or model request resolved to, so the account is chosen by
// capacity just as if selector.pool had been given. No match changes nothing.
// A match it cannot honour exactly, because several pools hold the model, the
// pool mixes models, or the request pins a setting a candidate decides
// differently, keeps the default account and warns rather than guessing.
func inferDelegatePool(profile config.Profile, selector delegation.Selector, resolution delegation.Resolution) poolInference {
	if profile.Capacity == nil || len(profile.Capacity.Pools) == 0 {
		return poolInference{}
	}
	got := resolution.Resolved
	var matched []string
	for name, pool := range profile.Capacity.Pools {
		for _, candidate := range pool.Candidates {
			if poolCandidateRuns(candidate, got) {
				matched = append(matched, name)
				break
			}
		}
	}
	if len(matched) == 0 {
		return poolInference{}
	}
	sort.Strings(matched)
	from := model.CapacityInferredFromFamily
	if strings.TrimSpace(selector.Model) != "" {
		from = model.CapacityInferredFromModel
	}
	details := map[string]any{"harness": got.Harness, "model": got.Model, "pools": matched, "inferred_from": from}
	// Pools with identical candidate lists choose the same account, so holding
	// the model in several of them (ui and council both run Opus on the same
	// two Claude accounts) is not ambiguous: the first by name stands for all.
	if len(matched) > 1 && !samePoolSelection(*profile.Capacity, matched) {
		return poolInference{warnings: []output.Warning{{Code: "capacity_pool_inference_ambiguous",
			Message: "the resolved model is in more than one capacity pool, so the default account will run; name selector.pool to choose an account by capacity", Details: details}}}
	}
	name := matched[0]
	conflict := func(reason, field string) poolInference {
		details["pool"] = name
		details["reason"] = reason
		if field != "" {
			details["field"] = field
		}
		return poolInference{warnings: []output.Warning{{Code: "capacity_pool_inference_conflict",
			Message: "the resolved model is in a capacity pool that cannot honour this request exactly, so the default account will run", Details: details}}}
	}
	var pinned delegation.Settings
	if selector.Settings != nil {
		pinned = *selector.Settings
	}
	entries := delegateEntries(profile)
	viable := 0
	for _, candidate := range profile.Capacity.Pools[name].Candidates {
		if !poolCandidateRuns(candidate, got) {
			return conflict("pool_mixes_models", "model")
		}
		candidateResolution, err := resolvePoolCandidate(candidate, entries)
		if err != nil {
			// Pool selection skips it with capacity_candidate_unresolved.
			continue
		}
		viable++
		chosen := candidateResolution.Resolved
		for _, check := range []struct{ field, want, have, gotValue string }{
			{"settings.effort", pinned.Effort, chosen.Effort, got.Effort},
			{"settings.speed", pinned.Speed, chosen.Speed, got.Speed},
			{"family", selector.Family, chosen.Family, got.Family},
			{"version", selector.Version, chosen.Version, got.Version},
		} {
			if strings.TrimSpace(check.want) != "" && !strings.EqualFold(strings.TrimSpace(check.have), strings.TrimSpace(check.gotValue)) {
				return conflict("pinned_setting", check.field)
			}
		}
	}
	if viable == 0 {
		return conflict("no_resolvable_candidate", "")
	}
	return poolInference{pool: name, from: from}
}

// samePoolSelection reports whether every named pool lists exactly the same
// candidates in the same order under the same effective policy, so selection
// among them cannot differ. An unset policy runs as drain_before_reset.
func samePoolSelection(c config.Capacity, names []string) bool {
	effective := func(pool config.CapacityPool) capacity.Policy {
		if c.PoolPolicy(pool) == capacity.ModeSoonestReset {
			return capacity.ModeSoonestReset
		}
		return capacity.ModeDrainBeforeReset
	}
	firstPool := c.Pools[names[0]]
	first, err := json.Marshal(firstPool.Candidates)
	if err != nil {
		return false
	}
	for _, name := range names[1:] {
		pool := c.Pools[name]
		other, err := json.Marshal(pool.Candidates)
		if err != nil || !bytes.Equal(first, other) || effective(pool) != effective(firstPool) {
			return false
		}
	}
	return true
}

func poolCandidateRuns(candidate config.CapacityCandidate, entry delegation.Entry) bool {
	harness, err := launchrecipe.CanonicalHarness(candidate.Harness)
	// Resolve trims catalog model IDs, so compare them the same way.
	return err == nil && harness == entry.Harness && strings.TrimSpace(candidate.Model) == strings.TrimSpace(entry.Model)
}

func poolCandidateHarnesses(item viablePoolCandidate) (canonical, configured string) {
	canonical = strings.TrimSpace(item.resolution.Resolved.Harness)
	configured = strings.TrimSpace(item.candidate.Harness)
	if canonical == "" {
		canonical = configured
	}
	return canonical, configured
}

func overrideMatchesCandidate(ov route.RouteOverride, poolName, harness, configuredHarness, account, provider string) bool {
	if ov.AccountOnly {
		return false
	}
	t := strings.ToLower(strings.TrimSpace(ov.Target))
	if t == "" {
		return false
	}
	return t == strings.ToLower(strings.TrimSpace(account)) ||
		t == strings.ToLower(strings.TrimSpace(poolName)) ||
		t == strings.ToLower(strings.TrimSpace(harness)) ||
		t == strings.ToLower(strings.TrimSpace(configuredHarness)) ||
		t == strings.ToLower(strings.TrimSpace(provider))
}

func filterPoolCandidatesByOverrides(viable []viablePoolCandidate, poolName string, overrides []route.RouteOverride) []viablePoolCandidate {
	if len(overrides) == 0 || len(viable) == 0 {
		return viable
	}
	kept := make([]viablePoolCandidate, 0, len(viable))
	for _, item := range viable {
		harness, configuredHarness := poolCandidateHarnesses(item)
		provider := capacity.EffectiveProvider(harness, item.candidate.Account)
		excluded := false
		for _, ov := range overrides {
			if strings.EqualFold(strings.TrimSpace(ov.Action), route.OverrideActionExclude) && overrideMatchesCandidate(ov, poolName, harness, configuredHarness, item.candidate.Account, provider) {
				excluded = true
				break
			}
		}
		if !excluded {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	maxPinRank := 0
	ranks := make([]int, len(kept))
	for i, item := range kept {
		harness, configuredHarness := poolCandidateHarnesses(item)
		provider := capacity.EffectiveProvider(harness, item.candidate.Account)
		rank := route.CandidatePinRank(overrides, item.candidate.Account, poolName, harness, provider, configuredHarness)
		ranks[i] = rank
		if rank > maxPinRank {
			maxPinRank = rank
		}
	}
	if maxPinRank > 0 {
		pinned := make([]viablePoolCandidate, 0, len(kept))
		for i, item := range kept {
			if ranks[i] == maxPinRank {
				pinned = append(pinned, item)
			}
		}
		return pinned
	}
	return kept
}
