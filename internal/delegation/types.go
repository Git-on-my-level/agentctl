// Package delegation decodes structured selector requests and resolves them
// against an explicit configured catalog. Native CLIs and Multica remain the
// execution authorities; this package does not launch work or infer models.
package delegation

// Settings are optional service speed and effort constraints. They are not
// interchangeable; a request may supply either, both, or neither.
type Settings struct {
	Environment string `json:"environment,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Speed       string `json:"speed,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Access      string `json:"access,omitempty"`
	// AutoCompactWindow is a launch setting, not a catalog attribute: it never
	// selects an entry. Claude Code only; other harnesses refuse it.
	AutoCompactWindow string `json:"auto_compact_window,omitempty"`
	// Repo names the target GitHub repository ("owner/repo" or a bare name)
	// that picks a cloud harness's saved environment. Launch setting only.
	Repo string `json:"repo,omitempty"`
	// HandoffContract is "default" or "none" for codex-cloud, claude-cloud or
	// antigravity-cloud. The default
	// appends the harness-specific handoff footer to the prompt; "none" omits it.
	HandoffContract string `json:"handoff_contract,omitempty"`
}

// Values for Settings.HandoffContract.
const (
	HandoffContractDefault = "default"
	HandoffContractNone    = "none"
)

// Selector is the parent-supplied constraint set. Omitted fields stay empty
// so configured defaults can fill them. Family or an exact native Model is
// required; Host is preserved for later placement and is not catalog-matched.
type Selector struct {
	Harness string `json:"harness,omitempty"`
	Family  string `json:"family,omitempty"`
	Version string `json:"version,omitempty"`
	Model   string `json:"model,omitempty"`
	Host    string `json:"host,omitempty"`
	// Pool names a configured candidate list, as an alternative to Family or
	// Model. The delegate command may also route a family or model through
	// the one pool that runs exactly that harness and model; this package
	// never does.
	Pool string `json:"pool,omitempty"`
	// Work and State select a declarative routing_policy work type and optional
	// state pool (default "code_only"), which delegate resolves into a pool and
	// placement before pool selection.
	Work     string    `json:"work,omitempty"`
	State    string    `json:"state,omitempty"`
	Settings *Settings `json:"settings,omitempty"`
}

// Request is one bounded structured delegation document. Prompt bytes stay in
// a separate prompt channel.
type Request struct {
	SchemaVersion int      `json:"schema_version"`
	RequestKey    string   `json:"request_key"`
	Selector      Selector `json:"selector"`
}

// Entry is one reviewed harness/model/settings tuple. Aliases identify family
// only; Version must be explicit metadata. CLI adapters may copy preferred[]
// into Entry, using the UseFor alias list as Aliases.
type Entry struct {
	Harness string   `json:"harness,omitempty"`
	Family  string   `json:"family,omitempty"`
	Version string   `json:"version,omitempty"`
	Model   string   `json:"model,omitempty"`
	Speed   string   `json:"speed,omitempty"`
	Effort  string   `json:"effort,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
	Default bool     `json:"default,omitempty"`
}

// Resolution reports the exact catalog tuple that satisfied the request and
// which omitted fields were filled from that tuple or a unique default.
type Resolution struct {
	Requested Selector `json:"requested"`
	Resolved  Entry    `json:"resolved"`
	Defaulted []string `json:"defaulted,omitempty"`
}
