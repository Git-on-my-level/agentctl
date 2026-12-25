package launchrecipe

import (
	"encoding/json"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"regexp"
	"strings"
)

// Codex 0.175+ saved environment IDs look like "<owner-uuid>~asenvcfg_<hex>".
var cloudEnvironmentPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:~-]{0,255}$`)

// claudeCloudEnvironmentPattern is an Anthropic-hosted Claude Code cloud
// environment ID, such as env_01BkbAZnKzKaF9LfbTfkczuJ.
var claudeCloudEnvironmentPattern = regexp.MustCompile(`^env_[A-Za-z0-9]{8,64}$`)

// SupportsCloudEnvironment reports a cloud CLI harness that launches into a
// configured environment: codex-cloud, claude-cloud and antigravity-cloud
// (where it is an Antigravity Remote Project name or ID).
func SupportsCloudEnvironment(harness string) bool {
	return RequiresCloudEnvironment(harness) || harness == "antigravity-cloud"
}

// RequiresCloudEnvironment reports a harness that cannot launch without one.
// antigravity-cloud may omit it and let agy choose the project.
func RequiresCloudEnvironment(harness string) bool {
	return harness == "codex-cloud" || harness == "claude-cloud"
}

// CloudLaunch reports a harness whose launcher starts remote cloud work and
// records a cloud receipt: codex-cloud, claude-cloud, antigravity-cloud and
// cursor-cloud. The
// remote work can outlive or hold state beyond the local process, so a
// failed launch is never retried under a new request key automatically.
func CloudLaunch(harness string) bool {
	return SupportsCloudEnvironment(harness) || harness == "cursor-cloud"
}

// ValidCloudEnvironment is the harness-neutral shape check of a stored
// environment ID. ValidHarnessCloudEnvironment applies the harness's own rule.
func ValidCloudEnvironment(environment string) bool {
	return cloudEnvironmentPattern.MatchString(environment)
}

// HarnessCloudEnvironmentProblem reports why id cannot launch harness, as a
// stable diagnostic code and message, or "" when it can. codex-cloud keeps
// the shape check and refuses ccarenv_ runtime IDs at launch. claude-cloud
// takes only Anthropic-hosted env_ IDs: ccpool_ self-hosted pools and
// ccarenv_ runtime IDs are refused.
func HarnessCloudEnvironmentProblem(harness, id string) (string, string) {
	switch harness {
	case "claude-cloud":
		switch {
		case strings.HasPrefix(id, "ccpool_"):
			return "cloud_self_hosted_environment", "ccpool_ IDs name a self-hosted Claude Code pool; claude-cloud takes an Anthropic-hosted environment ID env_<id>"
		case strings.HasPrefix(id, "ccarenv_"):
			return "cloud_runtime_environment", "ccarenv_ IDs name a cloud task's runtime; claude-cloud takes an Anthropic-hosted environment ID env_<id>"
		case !claudeCloudEnvironmentPattern.MatchString(id):
			return "invalid_cloud_environment", "claude-cloud requires an Anthropic-hosted environment ID matching env_[A-Za-z0-9]{8,64}"
		}
		return "", ""
	case "codex-cloud":
		if !ValidCloudEnvironment(id) {
			return "invalid_cloud_environment", "codex-cloud requires a valid saved environment ID"
		}
		return "", ""
	case "antigravity-cloud":
		if !ValidCloudEnvironment(id) {
			return "invalid_cloud_environment", "antigravity-cloud takes an Antigravity Remote Project name or ID without spaces"
		}
		return "", ""
	}
	return "invalid_cloud_environment", "environment requires codex-cloud, claude-cloud or antigravity-cloud"
}

// ValidHarnessCloudEnvironment reports whether id has the stored shape the
// harness accepts. ccarenv_ IDs keep loading for codex-cloud so
// set-profile --replace can migrate them; launch refuses them.
func ValidHarnessCloudEnvironment(harness, id string) bool {
	code, _ := HarnessCloudEnvironmentProblem(harness, id)
	return code == ""
}

// RuntimeEnvironmentID reports a ccarenv_ ID: it names a task's runtime
// instance, and thread/start refuses it with gRPC INVALID_ARGUMENT. Stored
// single environments keep loading so set-profile --replace can migrate them.
func RuntimeEnvironmentID(environment string) bool {
	return strings.HasPrefix(environment, "ccarenv_")
}

// cloudRepoPattern is a GitHub "owner/repo" or a bare repository name.
var cloudRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}(?:/[A-Za-z0-9_.-]{1,100})?$`)

// ValidCloudRepo accepts "owner/repo" or a bare "repo" GitHub name. It is the
// shape of selector.settings.repo and of cloud environments map keys.
func ValidCloudRepo(repo string) bool {
	if !cloudRepoPattern.MatchString(repo) {
		return false
	}
	for part := range strings.SplitSeq(repo, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// ValidCloudBranch accepts Git branch names that can be passed as option values.
func ValidCloudBranch(branch string) bool {
	if branch == "" || len(branch) > 256 || branch == "HEAD" || branch == "@" ||
		strings.HasPrefix(branch, "-") || strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, " ~^:?*[\\") {
		return false
	}
	for _, char := range branch {
		if char < 32 || char == 127 {
			return false
		}
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// CloudSettingsProblem can run before catalog matching, where an unsupported
// setting would otherwise look like a missing model.
func CloudSettingsProblem(harness, speed, effort string) *Error {
	if speed == "" && effort == "" {
		return nil
	}
	const hint = " Omit selector.settings.effort and selector.settings.speed."
	switch harness {
	case "antigravity-cloud":
		if speed != "" {
			return fail("cloud_settings_unavailable", "agentctl does not support speed overrides for antigravity-cloud. Omit selector.settings.speed.")
		}
	case "codex-cloud":
		return fail("cloud_settings_unavailable", "codex exec --cloud does not accept reasoning-effort or speed overrides."+hint)
	case "claude-cloud", "cursor-cloud":
		return fail("cloud_settings_unavailable", "agentctl does not support effort or speed overrides for "+harness+"."+hint)
	}
	return nil
}

func buildCloud(in Input, harness, model, speed, effort string) (Recipe, error) {
	if problem := CloudSettingsProblem(harness, speed, effort); problem != nil {
		return Recipe{}, problem
	}
	if harness == "claude-cloud" {
		return buildClaudeCloud(in, model)
	}
	if harness == "cursor-cloud" {
		return buildCursorCloud(in, model)
	}
	if harness == "antigravity-cloud" {
		return buildAntigravityCloud(in, model, effort)
	}
	if RuntimeEnvironmentID(in.Environment) {
		return Recipe{}, fail("cloud_runtime_environment", "ccarenv_ IDs name a cloud task's runtime; use the saved environment ID <owner>~asenvcfg_<hex>")
	}
	exe, err := resolveExecutable(harness, in.Executable)
	if err != nil {
		return Recipe{}, err
	}
	// Codex 0.175 removed `codex cloud`; `exec --cloud` streams JSONL until the cloud turn ends.
	// The saved environment picks the repository, so the local cwd need not be a Git checkout.
	// The prompt arrives on stdin ("-"), the same delivery `exec resume --cloud` uses
	// for follow-up turns, and stays out of the process argv.
	argv := []string{exe, "exec", "--cloud", "--env", in.Environment, "--skip-git-repo-check", "--json", "-m", model, "-"}
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryStdin}, nil
}

// buildClaudeCloud starts a Claude Code cloud session from the local checkout:
// `claude --settings '{"remote":{"defaultEnvironmentId":"env_..."}}' --model M
// --cloud <prompt>`. The prompt is the final argv argument. The interactive
// launcher needs a terminal; the adapter runs it in a PTY and returns once
// the CLI names the created session.
func buildClaudeCloud(in Input, model string) (Recipe, error) {
	if code, diagnostic := HarnessCloudEnvironmentProblem("claude-cloud", in.Environment); code != "" {
		return Recipe{}, fail(code, diagnostic)
	}
	exe, err := resolveExecutable("claude-cloud", in.Executable)
	if err != nil {
		return Recipe{}, err
	}
	argv := []string{exe, "--settings", ClaudeCloudSettings(in.Environment), "--model", model, "--cloud"}
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryArgv}, nil
}

// ClaudeCloudSettings is the --settings document that pins the session's
// hosted environment for one launch without editing the profile's settings.
func ClaudeCloudSettings(environment string) string {
	body, _ := json.Marshal(map[string]any{"remote": map[string]string{"defaultEnvironmentId": environment}})
	return string(body)
}

// buildCursorCloud runs agentctl's Cloud Agents API helper, directly or
// through the account launcher that exports CURSOR_API_KEY:
// `<launcher> --agentctl-cursor-cloud launch --repo https://github.com/OWNER/REPO
// --ref BRANCH --model MODEL -`. The prompt arrives on stdin, as for a
// follow-up run.
func buildCursorCloud(in Input, model string) (Recipe, error) {
	if !ValidCloudRepo(in.Repo) || !strings.Contains(in.Repo, "/") {
		return Recipe{}, fail("cloud_repository_unavailable", "cursor-cloud requires the GitHub owner/repo of the target checkout")
	}
	if !ValidCloudBranch(in.Branch) {
		return Recipe{}, fail("invalid_cloud_branch", "cursor-cloud requires a valid starting branch")
	}
	if _, err := cursorcloud.ParseModel(model); err != nil {
		return Recipe{}, fail("invalid_model", err.Error())
	}
	exe, err := resolveExecutable("cursor-cloud", in.Executable)
	if err != nil {
		return Recipe{}, err
	}
	argv := []string{exe, cursorcloud.HelperFlag, cursorcloud.OpLaunch, "--repo", cursorcloud.RepoURL(in.Repo), "--ref", in.Branch, "--model", model, "-"}
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryStdin}, nil
}

// antigravityEffortSuffixes are the reasoning levels agy model slugs encode.
var antigravityEffortSuffixes = []string{"-low", "-medium", "-high", "-xhigh", "-max"}

// antigravityCloudModel composes <model>-<effort>, the slug form `agy models`
// lists. A slug that already names an effort, or an orchestrator slug, is
// passed verbatim.
func antigravityCloudModel(model, effort string) string {
	if effort == "" || strings.Contains(model, "orchestrator") {
		return model
	}
	for _, suffix := range antigravityEffortSuffixes {
		if strings.HasSuffix(model, suffix) {
			return model
		}
	}
	return model + "-" + effort
}

// buildAntigravityCloud submits an Antigravity Remote Agent from the local
// checkout: `agy --remote-agent --model SLUG [--project P] -i <prompt>`. The
// adapter adds --log-file at launch. agy refuses --print with --remote-agent.
func buildAntigravityCloud(in Input, model, effort string) (Recipe, error) {
	if effort == "ultra" {
		return Recipe{}, fail("effort_unavailable", "antigravity-cloud model slugs support low, medium, high, xhigh, and max")
	}
	if in.Environment != "" {
		if code, diagnostic := HarnessCloudEnvironmentProblem("antigravity-cloud", in.Environment); code != "" {
			return Recipe{}, fail(code, diagnostic)
		}
	}
	exe, err := resolveExecutable("antigravity-cloud", in.Executable)
	if err != nil {
		return Recipe{}, err
	}
	argv := []string{exe, "--remote-agent", "--model", antigravityCloudModel(model, effort)}
	if in.Environment != "" {
		argv = append(argv, "--project", in.Environment)
	}
	argv = append(argv, "-i")
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryArgv}, nil
}

// MaxCloudArgvPromptBytes keeps an argv-delivered antigravity-cloud prompt
// argument under Linux's 128 KiB single-argument limit (MAX_ARG_STRLEN).
const MaxCloudArgvPromptBytes = 100 << 10

// CloudArgvPromptProblem checks the argument antigravity-cloud will pass: the
// composed prompt, handoff footer included, plus "-i=" when a leading '-'
// binds it to the flag.
func CloudArgvPromptProblem(harness string, prompt []byte) *Error {
	if harness != "antigravity-cloud" {
		return nil
	}
	size := len(prompt)
	if size != 0 && prompt[0] == '-' {
		size += len("-i=")
	}
	if size > MaxCloudArgvPromptBytes {
		return fail("cloud_prompt_too_large", "antigravity-cloud takes its prompt, handoff footer included, as one command-line argument limited to 100 KiB")
	}
	return nil
}
