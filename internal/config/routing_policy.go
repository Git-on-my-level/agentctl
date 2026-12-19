package config

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
)

const (
	// RoutingPolicySchemaVersion is the current declarative routing policy schema version.
	RoutingPolicySchemaVersion = 1

	maxRoutingAccounts         = 128
	maxRoutingWorkTypes        = 64
	maxRoutingStatePools       = 32
	maxRoutingHostCapabilities = 128
	maxRoutingListEntries      = 32
)

// RoutingPolicy is the declarative routing-policy-v1 table attached to a
// profile. It replaces ad-hoc host/account selection prose with validated work
// types, state placement priorities, host capabilities, account routing modes,
// and dynamic scoring parameters.
type RoutingPolicy struct {
	SchemaVersion    int                        `json:"schema_version,omitempty"`
	Scoring          *RoutingScoring            `json:"scoring,omitempty"`
	Accounts         map[string]AccountPolicy   `json:"accounts,omitempty"`
	WorkTypes        map[string]WorkTypePolicy  `json:"work_types,omitempty"`
	StatePools       map[string]StatePoolPolicy `json:"state_pools,omitempty"`
	HostCapabilities map[string][]string        `json:"host_capabilities,omitempty"`
}

// RoutingScoring overrides the dynamic ceiling and banked-reset parameters in
// internal/capacity. Omitted fields fall back to capacity.DefaultScoringPolicy.
type RoutingScoring struct {
	BaseCeilingLong       *float64 `json:"base_ceiling_long,omitempty"`
	BaseCeilingShort      *float64 `json:"base_ceiling_short,omitempty"`
	ShortWindowCeiling    *float64 `json:"short_window_ceiling,omitempty"`
	FinalDrainHours       *float64 `json:"final_drain_hours,omitempty"`
	FinalDrainCeiling     *float64 `json:"final_drain_ceiling,omitempty"`
	BankedResetUnlockDays *float64 `json:"banked_reset_unlock_days,omitempty"`
}

// AccountPolicy controls whether an account may participate in automatic pool
// selection ("auto", the default) or requires an explicit caller/override
// selection ("explicit_only", e.g. devin).
type AccountPolicy struct {
	RoutingMode string   `json:"routing_mode,omitempty"`
	ReservedFor []string `json:"reserved_for,omitempty"`
}

// WorkTypePolicy maps a semantic work type (e.g. "coding", "hard_coding",
// "review") to its candidate pools, cloud pools, quality strictness, and task
// length ("long" or "short").
type WorkTypePolicy struct {
	Pools         []string `json:"pools,omitempty"`
	CloudPools    []string `json:"cloud_pools,omitempty"`
	QualityStrict bool     `json:"quality_strict,omitempty"`
	TaskLength    string   `json:"task_length,omitempty"`
}

// StatePoolPolicy defines placement tier priority (e.g. cloud -> worker_vm ->
// idle_mac -> local) and required host capabilities for one state class.
type StatePoolPolicy struct {
	Priority []string `json:"priority,omitempty"`
	Requires []string `json:"requires,omitempty"`
}

// EffectiveScoring materializes a capacity.ScoringPolicy from this policy's
// scoring block, filling omitted values with defaults.
func (p *RoutingPolicy) EffectiveScoring(taskLength string, qualityStrict bool) capacity.ScoringPolicy {
	out := capacity.DefaultScoringPolicy()
	if p != nil && p.Scoring != nil {
		s := p.Scoring
		if s.BaseCeilingLong != nil {
			out.BaseCeilingLong = *s.BaseCeilingLong
		}
		if s.BaseCeilingShort != nil {
			out.BaseCeilingShort = *s.BaseCeilingShort
		}
		if s.ShortWindowCeiling != nil {
			out.ShortWindowCeiling = *s.ShortWindowCeiling
		}
		if s.FinalDrainHours != nil {
			out.FinalDrainHours = *s.FinalDrainHours
		}
		if s.FinalDrainCeiling != nil {
			out.FinalDrainCeiling = *s.FinalDrainCeiling
		}
		if s.BankedResetUnlockDays != nil {
			out.BankedResetUnlockDays = *s.BankedResetUnlockDays
		}
	}
	if strings.EqualFold(strings.TrimSpace(taskLength), capacity.TaskLengthShort) {
		out.TaskLength = capacity.TaskLengthShort
	} else {
		out.TaskLength = capacity.TaskLengthLong
	}
	out.QualityStrict = qualityStrict
	return out
}

// AccountRoutingMode returns the configured routing mode for an account, or
// "auto" when omitted.
func (p *RoutingPolicy) AccountRoutingMode(account string) string {
	if p == nil {
		return capacity.RoutingModeAuto
	}
	acct, ok := p.Accounts[strings.ToLower(strings.TrimSpace(account))]
	if !ok || strings.TrimSpace(acct.RoutingMode) == "" {
		return capacity.RoutingModeAuto
	}
	return strings.ToLower(strings.TrimSpace(acct.RoutingMode))
}

// Validate checks shape and bounds for routing_policy.
func (p RoutingPolicy) Validate() error {
	if p.SchemaVersion != 0 && p.SchemaVersion != RoutingPolicySchemaVersion {
		return fmt.Errorf("routing_policy.schema_version must be %d", RoutingPolicySchemaVersion)
	}
	if p.Scoring != nil {
		if err := p.Scoring.Validate(); err != nil {
			return fmt.Errorf("routing_policy.scoring: %w", err)
		}
	}
	if len(p.Accounts) > maxRoutingAccounts {
		return fmt.Errorf("routing_policy.accounts allows at most %d entries", maxRoutingAccounts)
	}
	for name, acct := range p.Accounts {
		if !capacityNamePattern.MatchString(name) {
			return fmt.Errorf("routing_policy.accounts[%q]: invalid account name", name)
		}
		switch strings.TrimSpace(acct.RoutingMode) {
		case "", capacity.RoutingModeAuto, capacity.RoutingModeExplicitOnly:
		default:
			return fmt.Errorf("routing_policy.accounts[%q].routing_mode must be auto or explicit_only", name)
		}
		if len(acct.ReservedFor) > maxRoutingListEntries {
			return fmt.Errorf("routing_policy.accounts[%q].reserved_for exceeds %d entries", name, maxRoutingListEntries)
		}
		for _, tag := range acct.ReservedFor {
			if !validRoutingToken(tag) {
				return fmt.Errorf("routing_policy.accounts[%q].reserved_for contains invalid entry %q", name, tag)
			}
		}
	}
	if len(p.WorkTypes) > maxRoutingWorkTypes {
		return fmt.Errorf("routing_policy.work_types allows at most %d entries", maxRoutingWorkTypes)
	}
	for name, wt := range p.WorkTypes {
		if !capacityNamePattern.MatchString(name) {
			return fmt.Errorf("routing_policy.work_types[%q]: invalid work type name", name)
		}
		if len(wt.Pools) == 0 && len(wt.CloudPools) == 0 {
			return fmt.Errorf("routing_policy.work_types[%q]: requires at least one pool or cloud_pool", name)
		}
		if len(wt.Pools) > maxRoutingListEntries {
			return fmt.Errorf("routing_policy.work_types[%q].pools exceeds %d entries", name, maxRoutingListEntries)
		}
		for _, pool := range wt.Pools {
			if !capacityNamePattern.MatchString(pool) {
				return fmt.Errorf("routing_policy.work_types[%q].pools contains invalid pool %q", name, pool)
			}
		}
		if len(wt.CloudPools) > maxRoutingListEntries {
			return fmt.Errorf("routing_policy.work_types[%q].cloud_pools exceeds %d entries", name, maxRoutingListEntries)
		}
		for _, pool := range wt.CloudPools {
			if !capacityNamePattern.MatchString(pool) {
				return fmt.Errorf("routing_policy.work_types[%q].cloud_pools contains invalid pool %q", name, pool)
			}
		}
		switch strings.TrimSpace(wt.TaskLength) {
		case "", capacity.TaskLengthLong, capacity.TaskLengthShort:
		default:
			return fmt.Errorf("routing_policy.work_types[%q].task_length must be long or short", name)
		}
	}
	if len(p.StatePools) > maxRoutingStatePools {
		return fmt.Errorf("routing_policy.state_pools allows at most %d entries", maxRoutingStatePools)
	}
	for name, sp := range p.StatePools {
		if !capacityNamePattern.MatchString(name) {
			return fmt.Errorf("routing_policy.state_pools[%q]: invalid state name", name)
		}
		if len(sp.Priority) == 0 || len(sp.Priority) > maxRoutingListEntries {
			return fmt.Errorf("routing_policy.state_pools[%q].priority requires 1 to %d entries", name, maxRoutingListEntries)
		}
		for _, tier := range sp.Priority {
			if !capacityNamePattern.MatchString(tier) {
				return fmt.Errorf("routing_policy.state_pools[%q].priority contains invalid tier %q", name, tier)
			}
		}
		if len(sp.Requires) > maxRoutingListEntries {
			return fmt.Errorf("routing_policy.state_pools[%q].requires exceeds %d entries", name, maxRoutingListEntries)
		}
		for _, req := range sp.Requires {
			if !capacityNamePattern.MatchString(req) {
				return fmt.Errorf("routing_policy.state_pools[%q].requires contains invalid capability %q", name, req)
			}
		}
	}
	if len(p.HostCapabilities) > maxRoutingHostCapabilities {
		return fmt.Errorf("routing_policy.host_capabilities allows at most %d entries", maxRoutingHostCapabilities)
	}
	for host, caps := range p.HostCapabilities {
		if strings.TrimSpace(host) == "" || len(host) > 128 || strings.IndexFunc(host, unicode.IsControl) >= 0 {
			return fmt.Errorf("routing_policy.host_capabilities contains invalid host %q", host)
		}
		if len(caps) > maxRoutingListEntries {
			return fmt.Errorf("routing_policy.host_capabilities[%q] exceeds %d entries", host, maxRoutingListEntries)
		}
		for _, capName := range caps {
			if !validRoutingToken(capName) {
				return fmt.Errorf("routing_policy.host_capabilities[%q] contains invalid capability %q", host, capName)
			}
		}
	}
	return nil
}

func (s RoutingScoring) Validate() error {
	for _, item := range []struct {
		name string
		val  *float64
	}{
		{"base_ceiling_long", s.BaseCeilingLong},
		{"base_ceiling_short", s.BaseCeilingShort},
		{"short_window_ceiling", s.ShortWindowCeiling},
		{"final_drain_ceiling", s.FinalDrainCeiling},
	} {
		if item.val != nil && (math.IsNaN(*item.val) || math.IsInf(*item.val, 0) || !validThreshold(*item.val)) {
			return fmt.Errorf("%s must be above 0 and at most 1", item.name)
		}
	}
	if s.FinalDrainHours != nil && (math.IsNaN(*s.FinalDrainHours) || math.IsInf(*s.FinalDrainHours, 0) || *s.FinalDrainHours < 0 || *s.FinalDrainHours > 720) {
		return errors.New("final_drain_hours must be between 0 and 720")
	}
	if s.BankedResetUnlockDays != nil && (math.IsNaN(*s.BankedResetUnlockDays) || math.IsInf(*s.BankedResetUnlockDays, 0) || *s.BankedResetUnlockDays < 0 || *s.BankedResetUnlockDays > 365) {
		return errors.New("banked_reset_unlock_days must be between 0 and 365")
	}
	return nil
}

func validRoutingToken(v string) bool {
	trimmed := strings.TrimSpace(v)
	return trimmed != "" && trimmed == v && len(v) <= 64 && strings.IndexFunc(v, unicode.IsControl) < 0
}

func cloneRoutingPolicy(in *RoutingPolicy) *RoutingPolicy {
	if in == nil {
		return nil
	}
	out := RoutingPolicy{SchemaVersion: in.SchemaVersion}
	if in.Scoring != nil {
		out.Scoring = &RoutingScoring{
			BaseCeilingLong:       cloneFloat(in.Scoring.BaseCeilingLong),
			BaseCeilingShort:      cloneFloat(in.Scoring.BaseCeilingShort),
			ShortWindowCeiling:    cloneFloat(in.Scoring.ShortWindowCeiling),
			FinalDrainHours:       cloneFloat(in.Scoring.FinalDrainHours),
			FinalDrainCeiling:     cloneFloat(in.Scoring.FinalDrainCeiling),
			BankedResetUnlockDays: cloneFloat(in.Scoring.BankedResetUnlockDays),
		}
	}
	if in.Accounts != nil {
		out.Accounts = make(map[string]AccountPolicy, len(in.Accounts))
		for k, v := range in.Accounts {
			v.ReservedFor = append([]string(nil), v.ReservedFor...)
			out.Accounts[k] = v
		}
	}
	if in.WorkTypes != nil {
		out.WorkTypes = make(map[string]WorkTypePolicy, len(in.WorkTypes))
		for k, v := range in.WorkTypes {
			v.Pools = append([]string(nil), v.Pools...)
			v.CloudPools = append([]string(nil), v.CloudPools...)
			out.WorkTypes[k] = v
		}
	}
	if in.StatePools != nil {
		out.StatePools = make(map[string]StatePoolPolicy, len(in.StatePools))
		for k, v := range in.StatePools {
			v.Priority = append([]string(nil), v.Priority...)
			v.Requires = append([]string(nil), v.Requires...)
			out.StatePools[k] = v
		}
	}
	if in.HostCapabilities != nil {
		out.HostCapabilities = make(map[string][]string, len(in.HostCapabilities))
		for k, v := range in.HostCapabilities {
			out.HostCapabilities[k] = append([]string(nil), v...)
		}
	}
	return &out
}
