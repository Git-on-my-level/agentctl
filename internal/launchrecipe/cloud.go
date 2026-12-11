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

// ValidCloudEnvironment rejects ccarenv_ IDs: they name a task's runtime
// instance, and thread/start refuses them with gRPC INVALID_ARGUMENT.
func ValidCloudEnvironment(environment string) bool {
	return cloudEnvironmentPattern.MatchString(environment) && !strings.HasPrefix(environment, "ccarenv_")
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
	exe, err := resolveExecutable(harness, in.Executable)
	if err != nil {
		return Recipe{}, err
	}
	// Codex 0.175 removed `codex cloud`; `exec --cloud` streams JSONL until the cloud turn ends.
	argv := []string{exe, "exec", "--cloud", "--env", in.Environment, "--json", "-m", model, "--"}
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryArgv}, nil
}
