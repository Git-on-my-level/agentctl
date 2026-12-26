// Package config loads explicit agentctl profiles without probing or mutating
// external systems. Live capability and authentication checks belong to doctor
// and adapter probes.
package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
)

const SchemaVersion = 1

var (
	ErrNotFound       = errors.New("agentctl config not found")
	ErrProfileMissing = errors.New("agentctl profile not found")
)

type Config struct {
	Journal        *Journal           `json:"journal,omitempty"`
	SchemaVersion  int                `json:"schema_version"`
	DefaultProfile string             `json:"default_profile,omitempty"`
	Profiles       map[string]Profile `json:"profiles,omitempty"`
	Skills         *Skills            `json:"skills,omitempty"`
	Bootstrap      *Bootstrap         `json:"bootstrap,omitempty"`
	Anx            *Anx               `json:"anx,omitempty"`
}

// Anx groups optional Agent Nexus integration settings. agentctl reads no ANX
// credentials; the section only configures how the reviewed `anx` CLI is
// invoked and which runs opt into run links.
type Anx struct {
	RunLinks *RunLinks `json:"run_links,omitempty"`
}

// RunLinks configures ANX run-link registration for labeled executions.
// Default "labeled" registers runs carrying an anx.card.<slug> label —
// zero-config for the documented convention. "all" also registers unlabeled
// runs; "off" disables registration entirely.
type RunLinks struct {
	AllowedOrgs      []string `json:"allowed_orgs,omitempty"`
	Default          string   `json:"default,omitempty"`
	WorkspaceAlias   string   `json:"workspace_alias,omitempty"`
	Executable       string   `json:"executable,omitempty"`
	BaseURL          string   `json:"base_url,omitempty"`
	ConfigDir        string   `json:"config_dir,omitempty"`
	SpoolDir         string   `json:"spool_dir,omitempty"`
	FlushTimeoutSecs int      `json:"flush_timeout_seconds,omitempty"`
}

// Bootstrap is host-local live-config policy. Git config bundles cannot set
// it; source materialization preserves an existing live value.
type Bootstrap struct {
	InstructionPointers string `json:"instruction_pointers,omitempty"`
}

// Skills selects a reviewed pack in a separate Git-backed Skill Hub. The
// config repository owns only this selection and update policy; the Skill Hub
// owns all skill bodies and manifests.
type Skills struct {
	Source       SkillSource `json:"source"`
	UpdatePolicy string      `json:"update_policy"`
}

type SkillSource struct {
	Remote       string `json:"remote"`
	Ref          string `json:"ref,omitempty"`
	ManifestPath string `json:"manifest_path"`
}

type Profile struct {
	Adapters         map[string]Adapter `json:"adapters,omitempty"`
	Multica          *Multica           `json:"multica,omitempty"`
	AgentPreferences *AgentPreferences  `json:"agent_preferences,omitempty"`
	Route            *Route             `json:"route,omitempty"`
	RoutingPolicy    *RoutingPolicy     `json:"routing_policy,omitempty"`
	Delegation       *DelegationPolicy  `json:"delegation,omitempty"`
	Admission        *admission.Config  `json:"admission,omitempty"`
	Capacity         *Capacity          `json:"capacity,omitempty"`
}

// DelegationPolicy is an explicit, machine-readable native permission grant.
// It never rewrites expert `run` argv. Cursor workspace trust and unattended
// coding permissions are separate grants. Neither is implied by a model alias.
type DelegationPolicy struct {
	// Nil defaults to enabled. False disables automatic child-collection turns, not warnings.
	ChildExitAutoContinue       *bool `json:"child_exit_auto_continue,omitempty"`
	OpenCodeRateLimitRetry      *bool `json:"opencode_rate_limit_retry,omitempty"`
	OpenCodeFinalAnswerFollowup *bool `json:"opencode_final_answer_followup,omitempty"`
	CursorWorkspaceTrust        bool  `json:"cursor_workspace_trust,omitempty"`
	UnattendedCodingPermissions bool  `json:"unattended_coding_permissions,omitempty"`
}

type Adapter struct {
	// Environment is the legacy single saved cloud environment. It is the
	// fallback after Environments has no repository or default match.
	Environment string `json:"environment,omitempty"`
	// Environments maps a target repository ("owner/repo", a bare repository
	// name, or "default") to a saved cloud environment for this account.
	Environments map[string]string `json:"environments,omitempty"`
	Executable   string            `json:"executable,omitempty"`
}

// AgentPreferences records human- and agent-readable delegation guidance.
// Mode stays advisory: agentctl never rewrites native run argv. Dispatch and
// route explain treat preferred[] as the reviewed adapter+model table and fail
// closed on off-policy selectors. Off-policy run argv warns and still launches.
type AgentPreferences struct {
	Mode      string            `json:"mode"`
	Preferred []AgentPreference `json:"preferred"`
	Notes     []string          `json:"notes,omitempty"`
}

type AgentPreference struct {
	Agent   string `json:"agent"`
	Model   string `json:"model"`
	Speed   string `json:"speed,omitempty"`
	UseFor  string `json:"use_for,omitempty"`
	Family  string `json:"family,omitempty"`
	Version string `json:"version,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// Multica deliberately carries the exact profile, workspace, and link origin.
// This prevents an unqualified Multica CLI invocation from selecting a stale
// or unauthenticated default profile.
type Multica struct {
	Executable  string `json:"executable"`
	Profile     string `json:"profile"`
	WorkspaceID string `json:"workspace_id"`
	ServerURL   string `json:"server_url"`
	AppURL      string `json:"app_url"`
}

// Route is optional keyword/placement data for `route explain <query>`.
// It is not required for single-machine use.
type Route struct {
	ThisHost  string            `json:"this_host,omitempty"`
	Hosts     map[string]string `json:"hosts,omitempty"`
	SSHHosts  map[string]string `json:"ssh_hosts,omitempty"`
	Placement *RoutePlacement   `json:"placement,omitempty"`
}

type RoutePlacement struct {
	Kind string `json:"kind"`
}

// DefaultPath returns the documented config location without creating it.
func DefaultPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("AGENTCTL_CONFIG")); explicit != "" {
		return filepath.Clean(explicit), nil
	}
	if root := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); root != "" {
		return filepath.Join(root, "agentctl", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "agentctl", "config.json"), nil
}

// Load is strictly read-only: it never creates, chmods, refreshes, or repairs.
func Load(path string) (Config, error) {
	clean, err := cleanSavePath(path)
	if err != nil {
		return Config{}, err
	}
	managed, exists, cfg, validationErr, err := existingConfigState(clean)
	if err != nil {
		return Config{}, err
	}
	if !exists {
		return Config{}, ErrNotFound
	}
	if validationErr != nil {
		return Config{}, fmt.Errorf("config invalid: %w", validationErr)
	}
	if !managed {
		return Config{}, fmt.Errorf("%w: config must be a regular owner-only 0600 file", ErrUnmanaged)
	}
	// The file itself is safe; now reject any symlinked parent component.
	// Its parent necessarily exists, so ensureOwnerPath performs no writes.
	if err := ensureOwnerPath(filepath.Dir(clean)); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported config schema_version %d", c.SchemaVersion)
	}
	if c.DefaultProfile != "" {
		if _, ok := c.Profiles[c.DefaultProfile]; !ok {
			return fmt.Errorf("default profile %q is not defined", c.DefaultProfile)
		}
	}
	if c.Skills != nil {
		if err := c.Skills.Validate(); err != nil {
			return fmt.Errorf("skills: %w", err)
		}
	}
	if c.Bootstrap != nil {
		if err := c.Bootstrap.Validate(); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
	}
	if c.Journal != nil {
		if err := c.Journal.Validate(); err != nil {
			return fmt.Errorf("journal: %w", err)
		}
	}
	if c.Anx != nil {
		if err := c.Anx.Validate(); err != nil {
			return fmt.Errorf("anx: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Profiles)) {
		profile := c.Profiles[name]
		if strings.TrimSpace(name) == "" {
			return errors.New("profile name cannot be empty")
		}
		for _, adapterName := range slices.Sorted(maps.Keys(profile.Adapters)) {
			adapter := profile.Adapters[adapterName]
			harness, _ := launchrecipe.CanonicalHarness(adapterName)
			cloud := launchrecipe.SupportsCloudEnvironment(harness)
			if strings.TrimSpace(adapterName) == "" || (strings.TrimSpace(adapter.Executable) == "" && (!cloud || adapter.Executable != "")) {
				return fmt.Errorf("profile %q has invalid adapter entry", name)
			}
			if launchrecipe.RequiresCloudEnvironment(harness) && adapter.Environment == "" && len(adapter.Environments) == 0 {
				return fmt.Errorf("profile %q adapter %q requires environment or environments for the saved cloud environment", name, adapterName)
			}
			if adapter.Environment != "" && (!cloud || !launchrecipe.ValidCloudEnvironment(adapter.Environment)) {
				return fmt.Errorf("profile %q adapter %q has invalid environment", name, adapterName)
			}
			if adapter.Environment != "" && harness == "claude-cloud" && !launchrecipe.ValidHarnessCloudEnvironment(harness, adapter.Environment) {
				_, diagnostic := launchrecipe.HarnessCloudEnvironmentProblem(harness, adapter.Environment)
				return fmt.Errorf("profile %q adapter %q has invalid environment: %s", name, adapterName, diagnostic)
			}
			if len(adapter.Environments) != 0 && !cloud {
				return fmt.Errorf("profile %q adapter %q has environments but is not a cloud harness", name, adapterName)
			}
			if err := validateCloudEnvironments(fmt.Sprintf("profile %q adapter %q", name, adapterName), harness, adapter.Environments); err != nil {
				return err
			}
		}
		if profile.Multica != nil {
			if err := profile.Multica.Validate(); err != nil {
				return fmt.Errorf("profile %q multica: %w", name, err)
			}
		}
		if profile.AgentPreferences != nil {
			if err := profile.AgentPreferences.Validate(); err != nil {
				return fmt.Errorf("profile %q agent_preferences: %w", name, err)
			}
		}
		if profile.Route != nil {
			if err := profile.Route.Validate(); err != nil {
				return fmt.Errorf("profile %q route: %w", name, err)
			}
		}
		if profile.RoutingPolicy != nil {
			if err := profile.RoutingPolicy.Validate(); err != nil {
				return fmt.Errorf("profile %q: %w", name, err)
			}
		}
		if err := profile.Admission.Validate(); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
		if profile.Capacity != nil {
			if err := profile.Capacity.Validate(); err != nil {
				return fmt.Errorf("profile %q: %w", name, err)
			}
		}
		if profile.Delegation != nil {
			if err := profile.Delegation.Validate(); err != nil {
				return fmt.Errorf("profile %q delegation: %w", name, err)
			}
		}
	}
	return nil
}

func (b Bootstrap) Validate() error {
	switch strings.TrimSpace(b.InstructionPointers) {
	case "", "manage", "off":
		return nil
	default:
		return errors.New("instruction_pointers must be manage or off")
	}
}

// RunLinks defaults.
const (
	RunLinksDefaultMode = "labeled"
)

func (a Anx) Validate() error {
	if a.RunLinks == nil {
		return nil
	}
	return a.RunLinks.Validate()
}

func (r RunLinks) Validate() error {
	if len(r.AllowedOrgs) > 64 {
		return errors.New("allowed_orgs exceeds limit")
	}
	for _, org := range r.AllowedOrgs {
		if org == "" || org == "." || org == ".." || !utf8.ValidString(org) || strings.ContainsAny(org, "/\\?#@:") || strings.ContainsFunc(org, unicode.IsControl) {
			return errors.New("invalid allowed_orgs")
		}
	}
	switch strings.TrimSpace(r.Default) {
	case "", "labeled", "all", "off":
	default:
		return errors.New("default must be labeled, all, or off")
	}
	for field, value := range map[string]string{
		"workspace_alias": r.WorkspaceAlias,
		"executable":      r.Executable,
		"base_url":        r.BaseURL,
		"config_dir":      r.ConfigDir,
		"spool_dir":       r.SpoolDir,
	} {
		if strings.TrimSpace(value) == "" {
			if value != "" {
				return fmt.Errorf("%s cannot be blank", field)
			}
			continue
		}
		if len(value) > 1024 || strings.ContainsAny(value, "\r\n\x00") {
			return fmt.Errorf("%s exceeds bounds", field)
		}
	}
	if r.WorkspaceAlias != "" && !runLinksTokenPattern.MatchString(r.WorkspaceAlias) {
		return errors.New("workspace_alias must match ^[a-z0-9][a-z0-9_-]{0,127}$")
	}
	if r.BaseURL != "" {
		parsed, err := url.Parse(r.BaseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return errors.New("base_url must be an absolute URL")
		}
		if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return errors.New("base_url must not contain credentials, query, or fragment")
		}
		if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname())) {
			return errors.New("base_url must use https (http is allowed only for loopback)")
		}
	}
	if r.FlushTimeoutSecs < 0 || r.FlushTimeoutSecs > 60 {
		return errors.New("flush_timeout_seconds must be between 1 and 60")
	}
	return nil
}

var runLinksTokenPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

func (s Skills) Validate() error {
	s.Source.Remote = strings.TrimSpace(s.Source.Remote)
	s.Source.Ref = strings.TrimSpace(s.Source.Ref)
	s.Source.ManifestPath = strings.TrimSpace(s.Source.ManifestPath)
	if s.Source.Remote == "" {
		return errors.New("source.remote is required")
	}
	if strings.ContainsAny(s.Source.Remote, "\r\n\x00") {
		return errors.New("source.remote contains forbidden control characters")
	}
	if err := validateSourceRemote(s.Source.Remote); err != nil {
		return fmt.Errorf("source.remote: %w", err)
	}
	if s.Source.Ref == "" {
		s.Source.Ref = "main"
	}
	if strings.ContainsAny(s.Source.Ref, "\r\n\x00 ~^:?*[\\") || strings.HasPrefix(s.Source.Ref, "-") || strings.Contains(s.Source.Ref, "..") || strings.HasSuffix(s.Source.Ref, "/") || strings.HasSuffix(s.Source.Ref, ".") {
		return errors.New("source.ref is not a safe Git ref")
	}
	manifest := filepath.ToSlash(filepath.Clean(s.Source.ManifestPath))
	if s.Source.ManifestPath == "" || filepath.IsAbs(s.Source.ManifestPath) || strings.ContainsAny(s.Source.ManifestPath, "\r\n\x00\\") || manifest == "." || manifest == ".." || strings.HasPrefix(manifest, "../") || manifest == ".git" || strings.HasPrefix(manifest, ".git/") {
		return errors.New("source.manifest_path must be a repository-relative file outside .git")
	}
	switch s.UpdatePolicy {
	case "manual", "auto-clean":
	default:
		return errors.New("update_policy must be manual or auto-clean")
	}
	return nil
}

func (p AgentPreferences) Validate() error {
	if p.Mode != "advisory" {
		return errors.New("mode must be advisory")
	}
	if len(p.Preferred) == 0 {
		return errors.New("preferred requires at least one entry")
	}
	if len(p.Preferred) > 32 {
		return errors.New("preferred exceeds 32-entry limit")
	}
	seen := make(map[string]struct{}, len(p.Preferred))
	for i, preference := range p.Preferred {
		fields := map[string]string{"agent": preference.Agent, "model": preference.Model}
		for field, value := range fields {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("preferred[%d].%s is required", i, field)
			}
			if len(value) > 128 {
				return fmt.Errorf("preferred[%d].%s exceeds 128-byte limit", i, field)
			}
		}
		if len(preference.UseFor) > 128 {
			return fmt.Errorf("preferred[%d].use_for exceeds 128-byte limit", i)
		}
		for _, field := range []struct {
			name  string
			value string
		}{
			{"speed", preference.Speed},
			{"family", preference.Family},
			{"version", preference.Version},
			{"effort", preference.Effort},
		} {
			if err := validateOptionalPreferenceField(i, field.name, field.value); err != nil {
				return err
			}
		}
		key := preference.Agent + "\x00" + preference.Model + "\x00" + preference.Speed + "\x00" + preference.UseFor + "\x00" + preference.Family + "\x00" + preference.Version + "\x00" + preference.Effort
		if _, ok := seen[key]; ok {
			return fmt.Errorf("preferred[%d] duplicates an earlier entry", i)
		}
		seen[key] = struct{}{}
	}
	if len(p.Notes) > 16 {
		return errors.New("notes exceeds 16-entry limit")
	}
	for i, note := range p.Notes {
		if strings.TrimSpace(note) == "" {
			return fmt.Errorf("notes[%d] cannot be empty", i)
		}
		if len(note) > 1024 {
			return fmt.Errorf("notes[%d] exceeds 1024-byte limit", i)
		}
	}
	return nil
}

func validateOptionalPreferenceField(i int, field, value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("preferred[%d].%s cannot be empty", i, field)
	}
	if len(value) > 128 {
		return fmt.Errorf("preferred[%d].%s exceeds 128-byte limit", i, field)
	}
	return nil
}

func (DelegationPolicy) Validate() error {
	return nil
}

func (r Route) Validate() error {
	if len(r.ThisHost) > 128 {
		return errors.New("this_host exceeds 128-byte limit")
	}
	if len(r.Hosts) > 64 {
		return errors.New("hosts exceeds 64-entry limit")
	}
	for _, alias := range slices.Sorted(maps.Keys(r.Hosts)) {
		id := r.Hosts[alias]
		if strings.TrimSpace(alias) == "" || len(alias) > 128 {
			return errors.New("hosts contains an invalid alias")
		}
		if strings.TrimSpace(id) == "" || len(id) > 128 {
			return fmt.Errorf("hosts[%q] has an invalid id", alias)
		}
	}
	if len(r.SSHHosts) > 64 {
		return errors.New("ssh_hosts exceeds 64-entry limit")
	}
	for _, id := range slices.Sorted(maps.Keys(r.SSHHosts)) {
		destination := r.SSHHosts[id]
		if strings.TrimSpace(id) == "" || len(id) > 128 || strings.ContainsAny(id, "\x00\r\n") {
			return errors.New("ssh_hosts contains an invalid id")
		}
		if strings.TrimSpace(destination) == "" || len(destination) > 128 || strings.ContainsAny(destination, "\x00\r\n") {
			return fmt.Errorf("ssh_hosts[%q] has an invalid destination", id)
		}
	}
	if r.Placement != nil {
		kind := strings.TrimSpace(r.Placement.Kind)
		if kind == "" || len(kind) > 64 {
			return errors.New("placement.kind must be 1-64 characters")
		}
	}
	return nil
}

func (m Multica) Validate() error {
	for _, item := range []struct{ field, value string }{
		{"executable", m.Executable},
		{"profile", m.Profile},
		{"workspace_id", m.WorkspaceID},
		{"server_url", m.ServerURL},
		{"app_url", m.AppURL},
	} {
		if strings.TrimSpace(item.value) == "" {
			return fmt.Errorf("%s is required", item.field)
		}
	}
	for _, item := range []struct{ field, raw string }{
		{"server_url", m.ServerURL},
		{"app_url", m.AppURL},
	} {
		parsed, err := url.Parse(item.raw)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("%s must be an absolute URL", item.field)
		}
		if parsed.User != nil {
			return fmt.Errorf("%s must not contain credentials", item.field)
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("%s must not contain a query or fragment", item.field)
		}
		if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname())) {
			return fmt.Errorf("%s must use https (http is allowed only for loopback)", item.field)
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c Config) ResolveProfile(name string) (string, Profile, error) {
	resolved := strings.TrimSpace(name)
	if resolved == "" {
		resolved = c.DefaultProfile
	}
	if resolved == "" {
		return "", Profile{}, fmt.Errorf("%w: select --profile or configure default_profile", ErrProfileMissing)
	}
	profile, ok := c.Profiles[resolved]
	if !ok {
		return "", Profile{}, fmt.Errorf("%w: %s", ErrProfileMissing, resolved)
	}
	return resolved, profile, nil
}
