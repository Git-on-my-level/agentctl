package launchrecipe

import (
	"regexp"
	"strings"
)

// Codex 0.175+ saved environment IDs look like "<owner-uuid>~asenvcfg_<hex>".
var cloudEnvironmentPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:~-]{0,255}$`)

func SupportsCloudEnvironment(harness string) bool {
	return harness == "codex-cloud"
}

func ValidCloudEnvironment(environment string) bool {
	return cloudEnvironmentPattern.MatchString(environment)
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

func buildCloud(in Input, harness, model, speed, effort string) (Recipe, error) {
	if speed != "" || effort != "" {
		return Recipe{}, fail("cloud_settings_unavailable", "cloud harnesses have no reviewed speed or effort override")
	}
	if harness == "cursor-cloud" {
		if in.Executable != "" {
			return Recipe{}, fail("cloud_executable_unavailable", "cursor-cloud uses the host CloudAgent tool")
		}
		return Recipe{}, nil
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
