package launchrecipe

func buildAntigravity(executable, model, speed, effort, access string, grant bool) (Recipe, error) {
	exe, err := resolveExecutable("antigravity", executable)
	if err != nil {
		return Recipe{}, err
	}
	if speed != "" {
		return Recipe{}, fail("speed_unavailable", "antigravity cannot guarantee explicit service speed in launch recipes")
	}
	if effort == "ultra" {
		return Recipe{}, fail("effort_unavailable", "antigravity --effort supports low, medium, high, xhigh, and max")
	}
	argv := []string{exe, "--input-format", "stream-json", "--output-format", "stream-json", "--model", model}
	if effort != "" {
		argv = append(argv, "--effort", effort)
	}
	if access == AccessReadOnly {
		// Plan mode prepends a slash command and needs expansion enabled.
		argv = append(argv, "--mode", "plan")
	} else {
		argv = append(argv, "--disable-slash-commands")
		if applyCodingPermissions(access, grant) {
			argv = append(argv, "--dangerously-skip-permissions")
		}
	}
	return Recipe{Argv: argv, PromptDelivery: PromptDeliveryStream}, nil
}
