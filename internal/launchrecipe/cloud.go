package launchrecipe

import (
	"regexp"
	"strconv"
	"strings"
)

var cloudEnvironmentPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:-]{0,255}$`)

func SupportsCloudEnvironment(harness string) bool {
	return harness == "codex-cloud" || harness == "claude-cloud"
}

func ValidCloudEnvironment(environment string) bool {
	return cloudEnvironmentPattern.MatchString(environment)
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
	var argv []string
	switch harness {
	case "codex-cloud":
		argv = []string{exe, "cloud", "exec"}
		if in.Environment != "" {
			argv = append(argv, "--env", in.Environment)
		}
		if in.Branch != "" {
			argv = append(argv, "--branch", in.Branch)
		}
		argv = append(argv, "-c", "model="+strconv.Quote(model), "--")
	case "claude-cloud":
		argv = []string{exe, "--cloud"}
		if in.Environment != "" {
			argv = append(argv, "--environment", in.Environment)
		}
		argv = append(argv, "--model", model)
	}
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryArgv}, nil
}
