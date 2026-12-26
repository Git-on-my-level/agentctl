package config

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
)

// CloudEnvironmentDefaultKey names the environment used when no repository key
// matches the target repository.
const CloudEnvironmentDefaultKey = "default"

// CloudEnvironmentFallbackKey is reported when the legacy single
// adapters.<harness>.environment value was used.
const CloudEnvironmentFallbackKey = "environment"

const maxCloudEnvironments = 64

// ErrAmbiguousCloudEnvironment reports a bare repository name that matches
// more than one owner/repo key.
var ErrAmbiguousCloudEnvironment = errors.New("repository name matches more than one owner/repo environment key")

// validateCloudEnvironments checks keys and saved environment IDs. Unlike the
// legacy single environment, a map is new, so it refuses ccarenv_ runtime IDs
// outright instead of waiting for launch. claude-cloud IDs must be
// Anthropic-hosted env_ IDs; codex-cloud IDs keep the saved-environment shape.
// antigravity-cloud values are Remote Project names or IDs.
func validateCloudEnvironments(where, harness string, environments map[string]string) error {
	if len(environments) > maxCloudEnvironments {
		return fmt.Errorf("%s: environments allows at most %d entries", where, maxCloudEnvironments)
	}
	seen := make(map[string]string, len(environments))
	keys := make([]string, 0, len(environments))
	for key := range environments {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		id := environments[key]
		if !launchrecipe.ValidCloudRepo(key) {
			return fmt.Errorf("%s: environments key %q must be owner/repo, a repository name, or default", where, key)
		}
		folded := strings.ToLower(key)
		if earlier, ok := seen[folded]; ok {
			return fmt.Errorf("%s: environments keys %q and %q differ only in case", where, earlier, key)
		}
		seen[folded] = key
		if harness == "claude-cloud" || harness == "antigravity-cloud" {
			if code, diagnostic := launchrecipe.HarnessCloudEnvironmentProblem(harness, id); code != "" {
				return fmt.Errorf("%s: environments[%q]: %s", where, key, diagnostic)
			}
			continue
		}
		if !launchrecipe.ValidCloudEnvironment(id) || launchrecipe.RuntimeEnvironmentID(id) {
			return fmt.Errorf("%s: environments[%q] must be a saved environment ID such as <owner>~asenvcfg_<hex>", where, key)
		}
	}
	return nil
}

// CloudEnvironmentMatch is the environment one account uses for one target
// repository, and which configured key chose it.
type CloudEnvironmentMatch struct {
	EnvironmentID string
	Key           string
}

// ResolveCloudEnvironment picks the saved environment for repo. The order is:
// an exact owner/repo key (case-insensitive); a bare repository-name key; the
// one owner/repo key whose name part equals a bare repo; the "default" key;
// and finally the legacy single fallback. repo may be empty when the target
// is unknown, in which case only default and fallback apply. A zero match
// with a nil error means nothing is configured for repo.
func ResolveCloudEnvironment(environments map[string]string, fallback, repo string) (CloudEnvironmentMatch, error) {
	rawRepo := strings.TrimSpace(repo)
	repo = strings.ToLower(rawRepo)
	if repo != "" {
		owner, name, qualified := strings.Cut(repo, "/")
		if !qualified {
			name, owner = owner, ""
		}
		if qualified {
			if id, ok := environments[rawRepo]; ok {
				return CloudEnvironmentMatch{EnvironmentID: id, Key: rawRepo}, nil
			}
		}
		var exact, short, full []string
		for key := range environments {
			folded := strings.ToLower(key)
			keyOwner, keyName, keyQualified := strings.Cut(folded, "/")
			switch {
			case keyQualified && qualified && keyOwner == owner && keyName == name:
				exact = append(exact, key)
			case keyQualified && !qualified && keyName == name:
				full = append(full, key)
			case !keyQualified && folded == name && folded != CloudEnvironmentDefaultKey:
				short = append(short, key)
			}
		}
		if len(exact) > 1 {
			sort.Strings(exact)
			return CloudEnvironmentMatch{}, fmt.Errorf("%w: %s", ErrAmbiguousCloudEnvironment, strings.Join(exact, ", "))
		}
		if len(exact) == 1 {
			return CloudEnvironmentMatch{EnvironmentID: environments[exact[0]], Key: exact[0]}, nil
		}
		if len(short) == 1 {
			return CloudEnvironmentMatch{EnvironmentID: environments[short[0]], Key: short[0]}, nil
		}
		if len(short) > 1 {
			if !qualified {
				if id, ok := environments[rawRepo]; ok {
					return CloudEnvironmentMatch{EnvironmentID: id, Key: rawRepo}, nil
				}
			}
			sort.Strings(short)
			return CloudEnvironmentMatch{}, fmt.Errorf("%w: %s", ErrAmbiguousCloudEnvironment, strings.Join(short, ", "))
		}
		if len(full) > 1 {
			sort.Strings(full)
			return CloudEnvironmentMatch{}, fmt.Errorf("%w: %s", ErrAmbiguousCloudEnvironment, strings.Join(full, ", "))
		}
		if len(full) == 1 {
			return CloudEnvironmentMatch{EnvironmentID: environments[full[0]], Key: full[0]}, nil
		}
	}
	if id, ok := environments[CloudEnvironmentDefaultKey]; ok {
		return CloudEnvironmentMatch{EnvironmentID: id, Key: CloudEnvironmentDefaultKey}, nil
	}
	var defaults []string
	for key := range environments {
		if strings.EqualFold(key, CloudEnvironmentDefaultKey) {
			defaults = append(defaults, key)
		}
	}
	if len(defaults) == 1 {
		return CloudEnvironmentMatch{EnvironmentID: environments[defaults[0]], Key: defaults[0]}, nil
	}
	if len(defaults) > 1 {
		sort.Strings(defaults)
		return CloudEnvironmentMatch{}, fmt.Errorf("%w: %s", ErrAmbiguousCloudEnvironment, strings.Join(defaults, ", "))
	}
	if fallback != "" {
		return CloudEnvironmentMatch{EnvironmentID: fallback, Key: CloudEnvironmentFallbackKey}, nil
	}
	return CloudEnvironmentMatch{}, nil
}

// CloudEnvironmentKeys lists configured keys in a stable order for diagnostics.
func CloudEnvironmentKeys(environments map[string]string, fallback string) []string {
	keys := make([]string, 0, len(environments)+1)
	for key := range environments {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if fallback != "" {
		keys = append(keys, CloudEnvironmentFallbackKey)
	}
	return keys
}

// CloudAdapterEnvironments merges the per-repository maps and the legacy
// single environment shared by a harness's aliases. Aliases that disagree on a
// key are ambiguous, as for the single environment.
func CloudAdapterEnvironments(profile Profile, harness string) (map[string]string, string, error) {
	fallback, err := CloudAdapterEnvironment(profile, harness)
	if err != nil {
		return nil, "", err
	}
	var merged map[string]string
	folded := map[string]string{}
	names := make([]string, 0, len(profile.Adapters))
	for name := range profile.Adapters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		adapter := profile.Adapters[name]
		canonical, err := launchrecipe.CanonicalHarness(name)
		if err != nil || canonical != harness {
			continue
		}
		keys := make([]string, 0, len(adapter.Environments))
		for key := range adapter.Environments {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			id := adapter.Environments[key]
			lower := strings.ToLower(key)
			if earlier, ok := folded[lower]; ok {
				if merged[earlier] != id {
					return nil, "", &launchrecipe.Error{Code: "ambiguous_environment", Diagnostic: "harness aliases configure different cloud environments for " + key}
				}
				continue
			}
			if merged == nil {
				merged = map[string]string{}
			}
			merged[key] = id
			folded[lower] = key
		}
	}
	return merged, fallback, nil
}

// anyCloudEnvironment picks one configured environment for a static recipe
// shape check: the legacy single value, else default, else the first key.
func anyCloudEnvironment(environments map[string]string, fallback string) string {
	if fallback != "" {
		return fallback
	}
	if match, _ := ResolveCloudEnvironment(environments, "", ""); match.EnvironmentID != "" {
		return match.EnvironmentID
	}
	keys := CloudEnvironmentKeys(environments, "")
	if len(keys) == 0 {
		return ""
	}
	return environments[keys[0]]
}

// CandidateCloudEnvironments returns the environments one pool candidate can
// launch with. The candidate's own map wins. Without one, the adapter-level
// environments apply only when every cloud candidate in the pool runs on one
// account, because saved environment IDs belong to the account that saved them.
func CandidateCloudEnvironments(profile Profile, pool CapacityPool, candidate CapacityCandidate) (map[string]string, string, error) {
	if len(candidate.Environments) != 0 {
		return candidate.Environments, "", nil
	}
	if len(CloudPoolAccounts(pool)) > 1 {
		return nil, "", nil
	}
	harness, err := launchrecipe.CanonicalHarness(candidate.Harness)
	if err != nil {
		return nil, "", err
	}
	return CloudAdapterEnvironments(profile, harness)
}

// CloudPoolAccounts lists, in order, the distinct accounts of a pool's cloud
// environment candidates.
func CloudPoolAccounts(pool CapacityPool) []string {
	var accounts []string
	seen := map[string]bool{}
	for _, candidate := range pool.Candidates {
		harness, err := launchrecipe.CanonicalHarness(candidate.Harness)
		if err != nil || !launchrecipe.SupportsCloudEnvironment(harness) || seen[candidate.Account] {
			continue
		}
		seen[candidate.Account] = true
		accounts = append(accounts, candidate.Account)
	}
	return accounts
}
