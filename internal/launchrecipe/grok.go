package launchrecipe

func buildGrok(in Input, model, speed, effort, access string) (Recipe, error) {
	exe, err := resolveExecutable("grok", in.Executable)
	if err != nil {
		return Recipe{}, err
	}
	if speed != "" {
		return Recipe{}, fail("speed_unavailable", "grok requires an exact model instead of a service speed")
	}
	if effort == "ultra" {
		return Recipe{}, fail("effort_unavailable", "grok --reasoning-effort does not support ultra")
	}
	argv := []string{exe, "-m", model, "--output-format", "json", "--no-memory", "--no-subagents"}
	if in.Cwd != "" {
		argv = append(argv, "--cwd", in.Cwd)
	}
	if effort != "" {
		argv = append(argv, "--reasoning-effort", effort)
	}
	if access == AccessReadOnly {
		// Plan mode alone is insufficient. Grok keeps MCP meta-tools even
		// under a built-in allowlist, so explicitly remove those as well.
		argv = append(argv, "--permission-mode", "plan", "--tools", "read_file,grep,list_dir",
			"--disallowed-tools", "CallMcpTool,GetMcpTools,FetchMcpResource,ListMcpResources")
	} else if applyCodingPermissions(access, in.UnattendedCodingPermissions) {
		argv = append(argv, "--permission-mode", "bypassPermissions")
	}
	return Recipe{Argv: append(argv, "-p"), PromptDelivery: PromptDeliveryArgv}, nil
}
