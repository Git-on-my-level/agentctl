package route

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/config"
)

const (
	// PlacementLinkedT3 is a T3 environment linked to this host.
	PlacementLinkedT3 = "linked_t3"

	// FanoutCloudThreshold is the worker count that sends a whole T3 fan-out
	// to cloud instead of the linked hosts.
	FanoutCloudThreshold = 4
	// BusyLoadPerCPU is the 5-minute load per CPU at which a linked host
	// takes no more fan-out work.
	BusyLoadPerCPU = 1.0

	maxFanout      = 256
	maxLinkedHosts = 32

	LinkedHostIdle     = "idle"
	LinkedHostBusy     = "busy"
	LinkedHostUnknown  = "unknown"  // No load was reported. Usable, after idle hosts.
	LinkedHostExcluded = "excluded" // By an override, or by a missing required capability.

	spillFanout         = "fanout_threshold"
	spillBusy           = "linked_hosts_busy"
	spillNoLinkedHosts  = "no_linked_hosts"
	spillNoT3Candidates = "no_t3_candidates"
)

// LinkedHost is one linked T3 host the caller offers for a fan-out. The caller
// measures LoadPerCPU: route resolve stays read-only and never probes a host.
type LinkedHost struct {
	Host       string   `json:"host"`
	LoadPerCPU *float64 `json:"load_per_cpu,omitempty"`
	Status     string   `json:"status"`
}

// ParseFanout reads a --fanout worker count.
func ParseFanout(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxFanout {
		return 0, fmt.Errorf("--fanout must be a whole number from 1 to %d (got %q)", maxFanout, raw)
	}
	return n, nil
}

// ParseLinkedHosts reads --linked-hosts entries: `host` or `host=load_per_cpu`.
func ParseLinkedHosts(entries []string) ([]LinkedHost, error) {
	if len(entries) == 0 || len(entries) > maxLinkedHosts {
		return nil, fmt.Errorf("--linked-hosts takes 1 to %d hosts", maxLinkedHosts)
	}
	out := make([]LinkedHost, 0, len(entries))
	for _, entry := range entries {
		name, rawLoad, hasLoad := strings.Cut(entry, "=")
		linked := LinkedHost{Host: strings.TrimSpace(name)}
		if linked.Host == "" {
			return nil, fmt.Errorf("--linked-hosts entry %q names no host", entry)
		}
		if hasLoad {
			load, err := strconv.ParseFloat(strings.TrimSpace(rawLoad), 64)
			if err != nil || math.IsNaN(load) || math.IsInf(load, 0) || load < 0 {
				return nil, fmt.Errorf("--linked-hosts load for %q must be a nonnegative load per CPU (got %q)", linked.Host, rawLoad)
			}
			linked.LoadPerCPU = &load
		}
		out = append(out, linked)
	}
	return out, nil
}

// rankLinkedHosts resolves aliases, drops this host and repeats, and orders
// hosts for placement: idle by load, then unknown, then busy by load, then
// excluded. A host without the state's required capabilities is excluded.
// Ties keep the caller's order.
func rankLinkedHosts(linked []LinkedHost, thisHost string, requires []string, profile config.Profile, directives overrideDirectives) ([]LinkedHost, error) {
	rank := map[string]int{LinkedHostIdle: 0, LinkedHostUnknown: 1, LinkedHostBusy: 2, LinkedHostExcluded: 3}
	seen := map[string]bool{strings.ToLower(thisHost): true}
	out := make([]LinkedHost, 0, len(linked))
	for _, entry := range linked {
		host, ok, err := knownHost(entry.Host, profile)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("unknown linked host %q (not in route.hosts or host_capabilities)", entry.Host)
		}
		if seen[strings.ToLower(host)] {
			continue
		}
		seen[strings.ToLower(host)] = true
		entry.Host = host
		caps, _, err := capabilitiesOf(host, profile)
		if err != nil {
			return nil, err
		}
		switch {
		case directives.isExcluded(host), !hostSatisfies(caps, "", requires):
			entry.Status = LinkedHostExcluded
		case entry.LoadPerCPU == nil:
			entry.Status = LinkedHostUnknown
		case *entry.LoadPerCPU >= BusyLoadPerCPU:
			entry.Status = LinkedHostBusy
		default:
			entry.Status = LinkedHostIdle
		}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := rank[out[i].Status], rank[out[j].Status]; a != b {
			return a < b
		}
		if out[i].Status == LinkedHostUnknown || out[i].Status == LinkedHostExcluded {
			return false
		}
		if out[i].LoadPerCPU == nil || out[j].LoadPerCPU == nil {
			return out[i].LoadPerCPU != nil
		}
		return *out[i].LoadPerCPU < *out[j].LoadPerCPU
	})
	return out, nil
}

// capabilitiesOf returns the configured capabilities of a host ID, and
// whether the host has an entry. Exact key matches take precedence over
// case-folded fallback, which rejects ambiguous multi-matches deterministically.
func capabilitiesOf(host string, profile config.Profile) ([]string, bool, error) {
	if profile.RoutingPolicy == nil || len(profile.RoutingPolicy.HostCapabilities) == 0 {
		return nil, false, nil
	}
	hostCaps := profile.RoutingPolicy.HostCapabilities
	if caps, ok := hostCaps[host]; ok {
		return caps, true, nil
	}
	var matches []string
	for id := range hostCaps {
		if strings.EqualFold(id, host) {
			matches = append(matches, id)
		}
	}
	// Local routing canonicalizes the host before this lookup. If the ID has
	// no declaration, check its aliases with the same ambiguity protection.
	if len(matches) == 0 && profile.Route != nil && host != "" && strings.EqualFold(host, profile.Route.ThisHost) {
		aliases := map[string]bool{"local": true}
		for alias, id := range profile.Route.Hosts {
			if strings.EqualFold(id, host) {
				aliases[strings.ToLower(alias)] = true
			}
		}
		for id := range hostCaps {
			if aliases[strings.ToLower(id)] {
				matches = append(matches, id)
			}
		}
	}
	switch len(matches) {
	case 0:
		return nil, false, nil
	case 1:
		return hostCaps[matches[0]], true, nil
	default:
		sort.Strings(matches)
		return nil, false, fmt.Errorf("ambiguous host_capabilities entries for host %q: %s", host, strings.Join(matches, ", "))
	}
}

// hasPinnedLinkedHost reports whether a usable linked host is pinned.
func hasPinnedLinkedHost(ranked []LinkedHost, directives overrideDirectives) bool {
	for _, linked := range ranked {
		if linked.Status != LinkedHostExcluded && directives.isPinned(linked.Host) {
			return true
		}
	}
	return false
}

// knownHost returns the canonical host ID for a configured host or alias.
// Exact matches take precedence over case-folded fallback, which rejects
// ambiguous multi-matches deterministically.
func knownHost(name string, profile config.Profile) (string, bool, error) {
	if profile.Route != nil {
		if profile.Route.ThisHost != "" && profile.Route.ThisHost == name {
			return profile.Route.ThisHost, true, nil
		}
		if id, ok := profile.Route.Hosts[name]; ok && id != "" {
			return id, true, nil
		}
		for _, id := range profile.Route.Hosts {
			if id != "" && id == name {
				return id, true, nil
			}
		}
	}
	if profile.RoutingPolicy != nil && len(profile.RoutingPolicy.HostCapabilities) > 0 {
		if _, ok := profile.RoutingPolicy.HostCapabilities[name]; ok {
			return name, true, nil
		}
	}
	if profile.Route != nil {
		if profile.Route.ThisHost != "" && strings.EqualFold(profile.Route.ThisHost, name) {
			return profile.Route.ThisHost, true, nil
		}
		var foldedIDs []string
		seenFolded := map[string]bool{}
		for alias, id := range profile.Route.Hosts {
			if id == "" {
				continue
			}
			if strings.EqualFold(alias, name) || strings.EqualFold(id, name) {
				if !seenFolded[id] {
					seenFolded[id] = true
					foldedIDs = append(foldedIDs, id)
				}
			}
		}
		if len(foldedIDs) == 1 {
			return foldedIDs[0], true, nil
		}
		if len(foldedIDs) > 1 {
			sort.Strings(foldedIDs)
			return "", false, fmt.Errorf("ambiguous route.hosts entries for host %q: %s", name, strings.Join(foldedIDs, ", "))
		}
	}
	if profile.RoutingPolicy != nil && len(profile.RoutingPolicy.HostCapabilities) > 0 {
		var matches []string
		for host := range profile.RoutingPolicy.HostCapabilities {
			if strings.EqualFold(host, name) {
				matches = append(matches, host)
			}
		}
		if len(matches) == 1 {
			return matches[0], true, nil
		}
		if len(matches) > 1 {
			sort.Strings(matches)
			return "", false, fmt.Errorf("ambiguous host_capabilities entries for host %q: %s", name, strings.Join(matches, ", "))
		}
	}
	return "", false, nil
}

// linkedPlacement picks the linked host, if any, and the reason to spill to
// cloud. When spill is set, a non-empty host is the fallback for unavailable
// cloud; only then may it be a busy host.
func linkedPlacement(ranked []LinkedHost, fanout int, directives overrideDirectives) (host, spill string) {
	best := LinkedHostExcluded
	for _, linked := range ranked {
		if linked.Status == LinkedHostExcluded {
			continue
		}
		if directives.isPinned(linked.Host) {
			return linked.Host, ""
		}
		if host == "" {
			host, best = linked.Host, linked.Status
		}
	}
	switch {
	case host == "":
		return "", spillNoLinkedHosts
	case fanout >= FanoutCloudThreshold:
		return host, spillFanout
	case best == LinkedHostBusy:
		return host, spillBusy
	}
	return host, ""
}
