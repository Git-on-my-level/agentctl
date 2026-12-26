package cloudauth

import (
	"context"
	"slices"
	"sort"
	"time"
)

// Report statuses.
const (
	ReportOK          = "ok"
	ReportDegraded    = "degraded"
	ReportUnavailable = "unavailable"
)

// Target scopes.
const (
	ScopeAdapter = "adapter"
	ScopePool    = "pool"
)

// Target is one configured cloud launcher: a standalone adapter or a pool
// candidate.
type Target struct {
	Harness         string
	Scope           string
	Pool            string
	Account         string
	Executable      string
	PoolHasNonCloud bool
}

// Entry is one target's probe outcome and its scoped refresh guidance.
type Entry struct {
	Harness        string     `json:"harness"`
	Scope          string     `json:"scope"`
	Pool           string     `json:"pool,omitempty"`
	Account        string     `json:"account,omitempty"`
	Executable     string     `json:"executable"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	AuthMethod     string     `json:"auth_method,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	RefreshCommand string     `json:"refresh_command"`
	RefreshArgv    []string   `json:"refresh_argv"`
	Guardrail      string     `json:"guardrail"`
	IsolatedTarget string     `json:"isolated_target,omitempty"`
}

// Report is the cloud login readiness of every configured cloud launcher.
//
// Status is unavailable when a cloud pool has no candidate that is ok,
// expiring_soon or unverified (every candidate needs sign-in), or when a
// standalone cloud adapter needs sign-in and no pool of its harness has a
// healthy (ok or expiring_soon) candidate. Otherwise any target that is not
// ok makes it degraded.
type Report struct {
	Status              string    `json:"status"`
	CheckedAt           time.Time `json:"checked_at"`
	Targets             []Entry   `json:"targets"`
	UnavailablePools    []string  `json:"unavailable_pools,omitempty"`
	UnavailableAdapters []string  `json:"unavailable_adapters,omitempty"`
}

// ProbeFunc probes one launcher; Probe is the production implementation.
type ProbeFunc func(ctx context.Context, harness, executable string, now time.Time) Check

// Healthy reports whether status can still launch: ok or expiring_soon.
func Healthy(status string) bool { return status == StatusOK || status == StatusExpiringSoon }

// Evaluate probes each distinct (harness, executable) once, in target order,
// and folds the outcomes into a Report.
func Evaluate(ctx context.Context, targets []Target, now time.Time, probe ProbeFunc) Report {
	if probe == nil {
		probe = Probe
	}
	report := Report{Status: ReportOK, CheckedAt: now.UTC(), Targets: []Entry{}}
	type key struct{ harness, executable string }
	checks := map[key]Check{}
	for _, target := range targets {
		k := key{target.Harness, target.Executable}
		check, ok := checks[k]
		if !ok {
			check = probe(ctx, target.Harness, target.Executable, now)
			checks[k] = check
		}
		guidance := RefreshGuidance(target.Harness, target.Executable)
		account := target.Account
		if account == "" {
			account = Account(target.Harness, target.Executable)
		}
		report.Targets = append(report.Targets, Entry{Harness: target.Harness, Scope: target.Scope, Pool: target.Pool, Account: account, Executable: target.Executable,
			Status: check.Status, Reason: check.Reason, AuthMethod: check.AuthMethod, ExpiresAt: check.ExpiresAt,
			RefreshCommand: guidance.Command, RefreshArgv: guidance.Argv, Guardrail: guidance.Guardrail, IsolatedTarget: guidance.IsolatedTarget})
	}
	pools := map[string][]Entry{}
	poolHasNonCloud := map[string]bool{}
	healthyHarness := map[string]bool{}
	for i, entry := range report.Targets {
		if entry.Scope == ScopePool {
			pools[entry.Pool] = append(pools[entry.Pool], entry)
			if targets[i].PoolHasNonCloud {
				poolHasNonCloud[entry.Pool] = true
			}
			if Healthy(entry.Status) {
				healthyHarness[entry.Harness] = true
			}
		}
	}
	for name, entries := range pools {
		if poolHasNonCloud[name] {
			continue
		}
		required := 0
		for _, entry := range entries {
			if entry.Status == StatusAuthRequired {
				required++
			}
		}
		if required == len(entries) {
			report.UnavailablePools = append(report.UnavailablePools, name)
		}
	}
	sort.Strings(report.UnavailablePools)
	for _, entry := range report.Targets {
		if entry.Scope == ScopeAdapter && entry.Status == StatusAuthRequired && !healthyHarness[entry.Harness] && !slices.Contains(report.UnavailableAdapters, entry.Harness) {
			report.UnavailableAdapters = append(report.UnavailableAdapters, entry.Harness)
		}
	}
	sort.Strings(report.UnavailableAdapters)
	switch {
	case len(report.UnavailablePools) > 0 || len(report.UnavailableAdapters) > 0:
		report.Status = ReportUnavailable
	default:
		for _, entry := range report.Targets {
			if entry.Status != StatusOK {
				report.Status = ReportDegraded
				break
			}
		}
	}
	return report
}
