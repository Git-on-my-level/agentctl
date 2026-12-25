package launchrecipe

import (
	"fmt"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"strconv"
	"strings"
	"unicode"
)

const (
	PromptDeliveryArgv  = "argv"
	PromptDeliveryStdin = "stdin"
	// PromptDeliveryStream sends the prompt as the first message of the
	// harness's live input protocol and keeps that stream open for steering.
	PromptDeliveryStream = "stream"

	AccessCoding   = "coding"
	AccessReadOnly = "read_only"

	PermissionsFull        = "full"
	PermissionsConstrained = "constrained"
	PermissionsReadOnly    = "read_only"
	PermissionsUnsupported = "unsupported"
)

// Input carries the resolved harness tuple. Prompt text is supplied separately
// through agentctl's prompt channel; it is never embedded in Recipe.Argv.
type Input struct {
	Cwd                         string
	Harness                     string
	Model                       string
	Speed                       string
	Effort                      string
	Executable                  string
	CursorWorkspaceTrust        bool
	Access                      string
	UnattendedCodingPermissions bool
	AutoCompactWindow           string
	Environment                 string
	Branch                      string
	// Repo is the GitHub owner/repo a cursor-cloud agent works on.
	Repo string
}

// Recipe is the exact native invocation plan before prompt attachment.
type Recipe struct {
	// Env contains reviewed, non-secret model selectors for the native launcher.
	Env            []string
	Argv           []string
	PromptDelivery string
	// Permissions is full, constrained, read_only, or unsupported.
	// It describes which reviewed flags were applied. It is not provider attestation.
	Permissions string
}

// Error is a typed build failure with a stable diagnostic for callers.
type Error struct {
	Code       string
	Diagnostic string
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.Diagnostic
}

// Build returns a reviewed argv vector and prompt delivery mode for the harness.
func Build(in Input) (Recipe, error) {
	harness, err := CanonicalHarness(in.Harness)
	if err != nil {
		return Recipe{}, err
	}
	model := strings.TrimSpace(in.Model)
	if model == "" {
		return Recipe{}, fail("missing_model", "model is required")
	}
	if strings.HasPrefix(model, "-") || strings.IndexFunc(in.Model, unicode.IsControl) >= 0 || strings.IndexFunc(model, unicode.IsSpace) >= 0 {
		return Recipe{}, fail("invalid_model", "model must be one non-option argument without whitespace or control characters")
	}
	if err := validateHarnessModelBrackets(harness, model); err != nil {
		return Recipe{}, err
	}
	speed, err := normalizeSpeed(in.Speed)
	if err != nil {
		return Recipe{}, err
	}
	effort, err := normalizeEffort(in.Effort)
	if err != nil {
		if (harness == "claude-code" || harness == "antigravity") && strings.TrimSpace(in.Effort) != "" {
			return Recipe{}, fail("effort_unavailable", harness+" --effort supports low, medium, high, xhigh, and max")
		}
		return Recipe{}, err
	}
	if err := validateModelSpeed(model, speed); err != nil && harness == "cursor" {
		return Recipe{}, err
	}
	if err := rejectForbiddenArgvTokens(model); err != nil {
		return Recipe{}, err
	}

	access, err := normalizeAccess(in.Access)
	if err != nil {
		return Recipe{}, err
	}
	if err := requireReviewedAccess(harness, access); err != nil {
		return Recipe{}, err
	}
	window, err := normalizeAutoCompactWindow(harness, in.AutoCompactWindow)
	if err != nil {
		return Recipe{}, err
	}
	if RequiresCloudEnvironment(harness) && in.Environment == "" {
		return Recipe{}, fail("missing_cloud_environment", harness+" requires a saved cloud environment ID")
	}
	if in.Environment != "" && !SupportsCloudEnvironment(harness) {
		return Recipe{}, fail("invalid_cloud_environment", "environment requires codex-cloud, claude-cloud or antigravity-cloud and a valid environment ID")
	}
	if in.Environment != "" && harness == "codex-cloud" && !ValidCloudEnvironment(in.Environment) {
		return Recipe{}, fail("invalid_cloud_environment", "environment requires codex-cloud and a valid environment ID")
	}
	if in.Branch != "" && harness == "codex-cloud" {
		// Codex 0.175 removed `codex cloud exec --branch`; the saved environment pins repository and ref.
		return Recipe{}, fail("cloud_branch_unavailable", "codex exec --cloud has no --branch option. Omit selector.settings.branch or choose a saved environment with the desired repository and ref")
	}
	if in.Branch != "" && harness == "claude-cloud" {
		// claude --cloud starts from the local checkout's pushed repository; the session picks its claude/... branch.
		return Recipe{}, fail("cloud_branch_unavailable", "claude-cloud pushes its own claude/... branch on the checkout's GitHub repository. Omit selector.settings.branch")
	}
	if in.Branch != "" && harness == "antigravity-cloud" {
		return Recipe{}, fail("cloud_branch_unavailable", "agy --remote-agent has no branch option. Omit selector.settings.branch")
	}
	if in.Branch != "" && (harness != "cursor-cloud" || !ValidCloudBranch(in.Branch)) {
		return Recipe{}, fail("invalid_cloud_branch", "branch requires cursor-cloud and a valid git branch name")
	}
	var recipe Recipe
	switch harness {
	case "antigravity":
		recipe, err = buildAntigravity(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	case "cursor":
		recipe, err = buildCursor(in.Executable, model, speed, effort, in.CursorWorkspaceTrust, access, in.UnattendedCodingPermissions)
	case "codex":
		recipe, err = buildCodex(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	case "omp":
		recipe, err = buildOMP(in.Executable, model, speed, effort)
	case "openclaw":
		recipe, err = buildOpenClaw(in.Executable, model, speed, effort)
	case "hermes":
		recipe, err = buildHermes(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	case "opencode":
		recipe, err = buildOpenCode(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	case "zcode":
		recipe, err = buildZCode(in.Executable, model, speed, effort, access)
	case "devin":
		recipe, err = buildDevin(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	case "codex-cloud", "cursor-cloud", "claude-cloud", "antigravity-cloud":
		recipe, err = buildCloud(in, harness, model, speed, effort)
	case "devin-cloud":
		recipe, err = buildDevinCloud(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	case "grok":
		recipe, err = buildGrok(in, model, speed, effort, access)
	case "claude-code":
		recipe, err = buildClaudeCode(in.Executable, model, speed, effort, access, in.UnattendedCodingPermissions)
	default:
		return Recipe{}, fail("unsupported_harness", fmt.Sprintf("harness %q is not supported by launch recipes", in.Harness))
	}
	if err != nil {
		return Recipe{}, err
	}
	if window != "" {
		recipe.Env = append(recipe.Env, autoCompactWindowEnv+"="+window)
	}
	recipe.Permissions = permissionLabel(harness, access, in.UnattendedCodingPermissions)
	return recipe, nil
}

func validateHarnessModelBrackets(harness, model string) error {
	// Claude Code documents [1m] as a native context-window suffix, not a
	// Cursor key=value parameter block. Preserve it verbatim for this harness.
	// https://code.claude.com/docs/en/model-config#extended-context
	if (harness == "claude-code" || harness == "claude-cloud") && strings.HasSuffix(model, "[1m]") && strings.Count(model, "[") == 1 && strings.Count(model, "]") == 1 && len(model) > len("[1m]") {
		return nil
	}
	return validateModelBrackets(model)
}

func normalizeAccess(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", AccessCoding:
		return AccessCoding, nil
	case AccessReadOnly:
		return AccessReadOnly, nil
	default:
		return "", fail("unsupported_access", fmt.Sprintf("access %q is not coding or read_only", raw))
	}
}

func requireReviewedAccess(harness, access string) error {
	if access != AccessReadOnly {
		return nil
	}
	switch harness {
	case "cursor", "codex", "zcode", "grok":
		return nil
	case "antigravity":
		return fail("access_unavailable", "antigravity --mode plan does not enforce write restrictions; read_only access is unavailable")
	case "devin", "devin-cloud":
		return fail("access_unavailable", "devin ACP has no verified read-only enforcement mode; omit access or choose another harness")
	case "claude-code":
		return fail("access_unavailable", "claude-code has no verified mode that blocks edits and shell writes in --print; read_only access is unavailable")
	default:
		return fail("access_unavailable", fmt.Sprintf("%s cannot guarantee read-only access; omit access or choose another harness", harness))
	}
}

func permissionLabel(harness, access string, grant bool) string {
	if SupportsCloudEnvironment(harness) || harness == "cursor-cloud" {
		return PermissionsUnsupported
	}
	if access == AccessReadOnly {
		return PermissionsReadOnly
	}
	// ZCode always requests yolo, which bypasses ordinary permission prompts
	// but retains always-ask checks in the native evaluator (0.16.9). Hermes
	// yolo bypasses dangerous-command prompts, not all session policy. OpenCode
	// --auto does not approve permissions that are explicitly denied.
	if harness == "zcode" || harness == "hermes" || harness == "opencode" {
		return PermissionsConstrained
	}
	if !grant {
		return PermissionsConstrained
	}
	switch harness {
	case "cursor", "devin", "antigravity":
		return PermissionsFull
	case "codex":
		// Codex stays in its workspace sandbox and explicitly denies approvals.
		return PermissionsConstrained
	case "claude-code", "grok":
		// bypassPermissions skips prompts, unlike auto mode's classifier.
		return PermissionsFull
	default:
		return PermissionsUnsupported
	}
}

func applyCodingPermissions(access string, grant bool) bool {
	return access == AccessCoding && grant
}

func fail(code, diagnostic string) *Error {
	return &Error{Code: code, Diagnostic: diagnostic}
}

func CanonicalHarness(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	switch h {
	case "antigravity", "agy":
		return "antigravity", nil
	case "cursor", "cursor-agent":
		return "cursor", nil
	case "codex":
		return "codex", nil
	case "omp", "oh-my-pi":
		return "omp", nil
	case "openclaw":
		return "openclaw", nil
	case "hermes":
		return "hermes", nil
	case "opencode":
		return "opencode", nil
	case "grok":
		return "grok", nil
	case "zcode":
		return "zcode", nil
	case "devin":
		return "devin", nil
	case "devin-cloud", "codex-cloud", "cursor-cloud", "claude-cloud", "antigravity-cloud":
		return h, nil
	case "claude", "claude-code":
		return "claude-code", nil
	case "":
		return "", fail("missing_harness", "harness is required")
	default:
		return "", fail("unsupported_harness", fmt.Sprintf("harness %q is not supported by launch recipes", raw))
	}
}

func normalizeSpeed(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "regular", "fast":
		return s, nil
	default:
		return "", fail("unsupported_speed", fmt.Sprintf("speed %q is not a supported service-speed guarantee", raw))
	}
}

var commonEfforts = map[string]struct{}{
	"low": {}, "medium": {}, "high": {}, "xhigh": {},
}

var codexEfforts = map[string]struct{}{
	"low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {}, "ultra": {},
}

func normalizeEffort(raw string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" {
		return "", nil
	}
	if _, ok := commonEfforts[e]; ok {
		return e, nil
	}
	if _, ok := codexEfforts[e]; ok {
		return e, nil
	}
	return "", fail("unsupported_effort", fmt.Sprintf("effort %q is not a supported reasoning-effort guarantee", raw))
}

func defaultExecutable(harness string) string {
	switch harness {
	case "antigravity", "antigravity-cloud":
		return "agy"
	case "cursor":
		return "cursor-agent"
	case "codex", "codex-cloud":
		return "codex"
	case "omp":
		return "omp"
	case "openclaw":
		return "openclaw"
	case "hermes":
		return "hermes"
	case "opencode":
		return "opencode"
	case "grok":
		return "grok"
	case "zcode":
		return "zcode"
	case "devin", "devin-cloud":
		return "devin"
	case "claude-code", "claude-cloud":
		return "claude"
	case "cursor-cloud":
		// agentctl itself is the Cloud Agents API client.
		return cursorcloud.SelfExecutable
	default:
		return ""
	}
}

// DefaultExecutable names the CLI a harness runs when config sets no override.
func DefaultExecutable(harness string) string { return defaultExecutable(harness) }

func resolveExecutable(harness, override string) (string, error) {
	exe := override
	if exe == "" {
		exe = defaultExecutable(harness)
	}
	if strings.TrimSpace(exe) == "" {
		return "", fail("missing_executable", "executable is required")
	}
	return exe, nil
}

func validateModelSpeed(model, speed string) error {
	fastVariant := isFastModelVariant(model)
	switch speed {
	case "regular":
		if fastVariant {
			return fail("speed_model_mismatch", "regular service speed cannot use a fast model variant")
		}
	case "fast":
		if !fastVariant && !canExpressFastInBrackets(model) {
			return fail("speed_unavailable", "fast service speed cannot be guaranteed for this model id")
		}
	}
	return nil
}

func isFastModelVariant(model string) bool {
	base, bracket := splitModelBrackets(model)
	if strings.HasSuffix(base, "-fast") {
		return true
	}
	for _, part := range parseBracketParams(bracket) {
		if part.key == "fast" && strings.EqualFold(part.value, "true") {
			return true
		}
	}
	return false
}

func canExpressFastInBrackets(model string) bool {
	_, bracket := splitModelBrackets(model)
	if bracket == "" {
		return cursorBracketCapable(model)
	}
	for _, part := range parseBracketParams(bracket) {
		if part.key == "fast" {
			return true
		}
	}
	return cursorBracketCapable(model)
}

func rejectForbiddenArgvTokens(model string) error {
	lower := strings.ToLower(model)
	forbidden := []string{
		"--yolo", "--force", "--auto-approve", "--approve-mcps",
		"--dangerously-bypass-approvals-and-sandbox", "--no-sandbox",
		"danger-full-access",
	}
	for _, token := range forbidden {
		if strings.Contains(lower, token) {
			return fail("forbidden_permission", fmt.Sprintf("model argument cannot contain permission-broadening token %q", token))
		}
	}
	return nil
}

type bracketParam struct {
	key   string
	value string
}

func splitModelBrackets(model string) (string, string) {
	open := strings.Index(model, "[")
	if open < 0 {
		return model, ""
	}
	close := strings.LastIndex(model, "]")
	if close < open {
		return model, ""
	}
	return model[:open], model[open+1 : close]
}

func parseBracketParams(bracket string) []bracketParam {
	if strings.TrimSpace(bracket) == "" {
		return nil
	}
	var out []bracketParam
	for _, piece := range strings.Split(bracket, ",") {
		piece = strings.TrimSpace(piece)
		if piece == "" {
			continue
		}
		key, value, ok := strings.Cut(piece, "=")
		if !ok {
			continue
		}
		out = append(out, bracketParam{key: strings.TrimSpace(key), value: strings.TrimSpace(value)})
	}
	return out
}

func mergeBracketParams(bracket string, set map[string]string) (string, *Error) {
	existing := map[string]string{}
	for _, part := range parseBracketParams(bracket) {
		existing[part.key] = part.value
	}
	for key, want := range set {
		if have, ok := existing[key]; ok && !strings.EqualFold(have, want) {
			return "", fail("bracket_conflict", fmt.Sprintf("model bracket already sets %s=%s", key, have))
		}
		existing[key] = want
	}
	if len(existing) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(existing))
	for key := range existing {
		keys = append(keys, key)
	}
	sortStrings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+existing[key])
	}
	return strings.Join(parts, ","), nil
}

func applyBracketModel(base, bracket string) string {
	if bracket == "" {
		return base
	}
	return base + "[" + bracket + "]"
}

func cursorBracketCapable(model string) bool {
	base, _ := splitModelBrackets(model)
	return strings.HasPrefix(base, "claude-")
}

func codexConfigOverride(key, value string) string {
	// Codex exec -c accepts TOML assignment strings; Quote yields a safe argv element.
	return key + "=" + strconv.Quote(value)
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j-1] > values[j]; j-- {
			values[j-1], values[j] = values[j], values[j-1]
		}
	}
}

// Reject malformed parameters instead of silently dropping parts of an exact ID.
func validateModelBrackets(model string) error {
	if !strings.ContainsAny(model, "[]") {
		return nil
	}
	open := strings.IndexByte(model, '[')
	if open <= 0 || !strings.HasSuffix(model, "]") || strings.Count(model, "[") != 1 || strings.Count(model, "]") != 1 {
		return fail("invalid_model_parameters", "model parameters must be one final bracket block")
	}
	seen := map[string]bool{}
	for _, part := range strings.Split(model[open+1:len(model)-1], ",") {
		key, value, ok := strings.Cut(part, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || strings.TrimSpace(value) == "" || seen[key] {
			return fail("invalid_model_parameters", "model parameters must be nonempty unique assignments")
		}
		seen[key] = true
	}
	return nil
}
