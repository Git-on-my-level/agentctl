package main

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

func resolveCloudTarget(ctx context.Context, cwd, harness, branch string) (*model.CloudTarget, *output.Error) {
	var remote, head string
	if harness == "cursor-cloud" {
		remote, head = localCloudGit(cwd)
	} else {
		remote, _ = gitRead(ctx, cwd, "remote", "get-url", "origin")
		head, _ = gitRead(ctx, cwd, "symbolic-ref", "--quiet", "HEAD")
	}
	repo, ok := githubRepository(remote)
	if !ok || strings.Contains("/"+repo+"/", "/../") || strings.Contains("/"+repo+"/", "/./") {
		return nil, delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_repository_unavailable", "cloud delegation requires a GitHub origin with the target branch already pushed")
	}
	if branch == "" {
		var attached bool
		branch, attached = strings.CutPrefix(head, "refs/heads/")
		if !attached {
			branch = ""
		}
	}
	if !launchrecipe.ValidCloudBranch(branch) {
		return nil, delegateError(output.CodeUsage, "delegate_cloud_branch_unavailable", "cloud delegation requires a valid git branch")
	}
	return &model.CloudTarget{Repo: repo, Branch: branch}, nil
}

// localCloudGit reads the checkout's own origin and HEAD without starting Git.
// Worktrees share the origin configuration but have their own HEAD.
func localCloudGit(cwd string) (remote, head string) {
	dir := cwd
	for {
		gitDir := filepath.Join(dir, ".git")
		info, err := os.Stat(gitDir)
		switch {
		case err == nil:
			if !info.IsDir() {
				gitDir = gitMetadataPath(dir, gitDir, "gitdir: ")
			}
			if gitDir == "" {
				return "", ""
			}
			common := gitDir
			if shared := gitMetadataPath(gitDir, filepath.Join(gitDir, "commondir"), ""); shared != "" {
				common = shared
			}
			ref, _ := os.ReadFile(filepath.Join(gitDir, "HEAD"))
			return localOrigin(filepath.Join(common, "config")), strings.TrimPrefix(strings.TrimSpace(string(ref)), "ref: ")
		case !os.IsNotExist(err):
			return "", ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func gitMetadataPath(base, file, prefix string) string {
	data, err := os.ReadFile(file)
	value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), prefix)
	if err != nil || !ok || value == "" {
		return ""
	}
	if filepath.IsAbs(value) {
		return value
	}
	return filepath.Join(base, value)
}

func localOrigin(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	inOrigin := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if section, ok := strings.CutPrefix(line, "["); ok {
			section, _, _ = strings.Cut(section, "]")
			kind, subsection, _ := strings.Cut(strings.ReplaceAll(strings.TrimSpace(section), "\t", " "), " ")
			inOrigin = strings.EqualFold(kind, "remote") && strings.TrimSpace(subsection) == `"origin"` || section == "remote.origin"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if inOrigin && ok && strings.EqualFold(strings.TrimSpace(key), "url") {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

type cursorCloudHandoff struct {
	model.CloudTarget
	HostTool    string `json:"host_tool"`
	Model       string `json:"model"`
	PromptPath  string `json:"prompt_path,omitempty"`
	PromptStdin bool   `json:"prompt_stdin,omitempty"`
}

func writeCursorCloudHandoff(renderer output.Renderer, binding model.DelegationBinding, target model.CloudTarget, prompt *promptPayload, opts delegateOptions) *output.Error {
	handoff := cursorCloudHandoff{CloudTarget: target, HostTool: "CloudAgent", Model: binding.Resolved.Model, PromptPath: prompt.Path, PromptStdin: opts.promptStdin}
	result := map[string]any{
		"plan": opts.plan, "requested": binding.Requested, "resolved": binding.Resolved, "launch_status": "handoff", "handoff": handoff,
		"provenance":     map[string]any{"configuration_sha256": binding.ConfigurationSHA256, "defaulted": binding.Defaulted},
		"request_sha256": binding.RequestSHA256, "side_effect_class": output.ReadOnly, "reused": false,
	}
	if binding.Capacity != nil {
		result["capacity"] = binding.Capacity
	}
	action := output.NextAction{Label: "Invoke Grok Bot's native CloudAgent tool with the handoff model, repo, branch and original prompt", Argv: []string{}, Mutates: true, SideEffectClass: output.ExternalSideEffect,
		Preconditions: []string{"caller intends to launch the task", "reuse the original prompt bytes and deduplicate CloudAgent calls by request key"}}
	if err := renderer.Success(output.Success{Result: result, NextActions: []output.NextAction{action}, Lines: []output.Line{{Lead: "delegate.handoff", Fields: []output.Field{
		{Name: "host_tool", Value: handoff.HostTool}, {Name: "model", Value: handoff.Model}, {Name: "repo", Value: handoff.Repo}, {Name: "branch", Value: handoff.Branch}, {Name: "next", Value: action.Label},
	}}}}); err != nil {
		return output.Wrap(output.CodeInternal, "write cloud handoff", false, err)
	}
	return nil
}

func cloudPromptValid(prompt []byte) bool {
	return utf8.Valid(prompt) && bytes.IndexByte(prompt, 0) < 0
}

func cloudActions(binding *model.DelegationBinding, receipt *model.CloudReceipt) []output.NextAction {
	if binding.Resolved.Harness != "codex-cloud" || binding.NativePlan == nil {
		return nil
	}
	id := "<task-id>"
	if receipt != nil {
		id = receipt.SessionID
	}
	exe := binding.NativePlan.Argv[0]
	return []output.NextAction{
		{Label: "Check Codex Cloud task status", Argv: []string{exe, "cloud", "status", id}, SideEffectClass: output.ReadOnly},
		{Label: "Inspect Codex Cloud task diff", Argv: []string{exe, "cloud", "diff", id}, SideEffectClass: output.ReadOnly},
		{Label: "Apply the reviewed Codex Cloud diff in the target checkout", Argv: []string{exe, "cloud", "apply", id}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"task completed and diff reviewed"}},
	}
}

func cloudAdapterEnvironment(profile config.Profile, harness string) (string, *output.Error) {
	var environment string
	for name, item := range profile.Adapters {
		canonical, _ := launchrecipe.CanonicalHarness(name)
		if canonical != harness || item.Environment == "" {
			continue
		}
		if environment != "" && environment != item.Environment {
			return "", delegateError(output.CodeAmbiguousReference, "delegate_ambiguous_environment", "harness entries configure different cloud environments")
		}
		environment = item.Environment
	}
	return environment, nil
}
