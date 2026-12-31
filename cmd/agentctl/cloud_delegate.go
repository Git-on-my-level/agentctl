package main

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

// resolveCloudTarget reads the cursor-cloud target: the checkout's GitHub
// origin and the branch the agent starts from (selector.settings.branch, else
// the checked-out branch), which must already be pushed. A requested
// selector.settings.repo must name that origin. Codex Cloud has no local
// target: its saved environment pins repository and ref.
func resolveCloudTarget(cwd, branch, requested string) (*model.CloudTarget, *output.Error) {
	remote, head := localCloudGit(cwd)
	repo, ok := githubRepository(remote)
	if !ok || strings.Contains("/"+repo+"/", "/../") || strings.Contains("/"+repo+"/", "/./") || !launchrecipe.ValidCloudRepo(repo) {
		return nil, delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_repository_unavailable", "cursor-cloud starts from the local checkout's GitHub origin: run from a Git checkout whose origin is a GitHub repository, with the base branch already pushed")
	}
	if requested != "" && !sameCloudRepo(repo, requested) {
		return nil, delegateError(output.CodeUsage, "delegate_cloud_repo_mismatch", "selector.settings.repo names a different repository than the checkout's GitHub origin; run from a checkout of the requested repository").
			WithDetail("repo", requested).WithDetail("checkout_repo", repo)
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

func cloudPromptValid(prompt []byte) bool {
	return utf8.Valid(prompt) && bytes.IndexByte(prompt, 0) < 0
}

const codexCloudHandoffIntro = "\n\n---\nagentctl handoff contract:\n" +
	"Codex Cloud mounts .git read-only. Do not rely on git push or gh pr create.\n"
const codexCloudHandoffSummary = "In your final assistant message, summarize changes, verification and test results, and any patch or diff guidance needed to apply the work. agentctl returns this message via result --content or --wait --content.\n"
const codexCloudHandoffFooter = codexCloudHandoffIntro +
	"Send brief progress messages between steps and avoid commands that stay silent for more than 3 minutes (openai/codex#71581).\n" +
	codexCloudHandoffSummary

// Use the frozen contract for plan replay. Older Codex launches had no footer.
func cloudHandoffFooter(harness string, cloud model.CloudTarget) string {
	if cloud.HandoffContract != delegation.HandoffContractDefault {
		return ""
	}
	switch harness {
	case "codex-cloud":
		if !cloud.ProgressReminder {
			return codexCloudHandoffIntro + codexCloudHandoffSummary
		}
		return codexCloudHandoffFooter
	case "claude-cloud":
		return claudeCloudHandoffFooter(cloud.RunTag)
	case "antigravity-cloud":
		return antigravityCloudHandoffFooter(cloud.RunTag)
	}
	return ""
}

// codexCloudCollection describes the Codex Cloud receipt: `codex exec --cloud`
// exits when the cloud turn ends, so the receipt arrives with the turn outcome
// and the turn's last agent_message is the answer.
const codexCloudCollection = "cloud receipt and final answer after the cloud turn ends; continue the thread with agentctl continue"

// cursorCloudCollection describes the cursor-cloud receipt: agentctl's API
// helper polls the run until it ends, so the receipt arrives with the run
// outcome and the run's final reply is the answer.
const cursorCloudCollection = "cloud receipt (agent, run, branch and PR) and the run's final reply after the cloud run ends; continue the agent with agentctl continue, watch it with agentctl await <id> --watch-remote"

const legacyCodexCloudCollection = "submission receipt only; use provider task status for remote completion"

// claudeCloudCollection describes the claude-cloud receipt: the launcher exits
// once the cloud session exists, so COMPLETED proves the submission only.
const claudeCloudCollection = model.CloudCollectionAsyncSession + ": the receipt proves the cloud session was created, not that its work finished; watch its claude/... pushes with agentctl await <id> --watch-remote --until done"

// codexCloudExecPlan reports whether a codex-cloud plan or receipt belongs to
// the Codex 0.175+ `exec --cloud` flow (which yields a thread ID, stores a
// final answer, and supports `agentctl continue`), as opposed to a pre-upgrade
// `codex cloud exec` task submission.
func codexCloudExecPlan(binding model.DelegationBinding, receipt *model.CloudReceipt) bool {
	if receipt != nil {
		return adapter.IsCodexCloudThreadID(receipt.SessionID)
	}
	if binding.NativePlan == nil {
		return binding.RemotePlan != nil && binding.RemotePlan.HandoffContract != ""
	}
	argv := binding.NativePlan.Argv
	return (len(argv) >= 3 && argv[1] == "exec" && argv[2] == "--cloud") ||
		(len(argv) >= 4 && argv[1] == "exec" && argv[2] == "resume" && argv[3] == "--cloud")
}

// cloudActions points at the Codex 0.175+ interactive thread command. Codex
// removed the `codex cloud status|diff|apply` task commands and has no
// read-only thread command. Follow-up turns go through agentctl continue,
// which keeps the account and records the turn. A claude-cloud session is
// watched through its Git pushes, continued with agentctl continue, and
// teleported into a clean local checkout by the account's own launcher.
func cloudActions(binding *model.DelegationBinding, receipt *model.CloudReceipt, executionID string) []output.NextAction {
	if binding.Resolved.Harness == "claude-cloud" && binding.NativePlan != nil {
		return claudeCloudActions(binding, receipt, executionID)
	}
	if binding.Resolved.Harness == "antigravity-cloud" && binding.NativePlan != nil {
		return antigravityCloudActions(executionID)
	}
	if binding.Resolved.Harness != "codex-cloud" || binding.NativePlan == nil {
		return nil
	}
	id := "<thread-id>"
	if receipt != nil {
		// A legacy `codex cloud exec` task ID names no thread these commands can open.
		if !adapter.IsCodexCloudThreadID(receipt.SessionID) {
			return nil
		}
		id = receipt.SessionID
	}
	exe := binding.NativePlan.Argv[0]
	return []output.NextAction{
		{Label: "Open the Codex Cloud thread in the interactive client", Argv: []string{exe, "resume", "--cloud", id}, SideEffectClass: output.ReadOnly, Preconditions: []string{"interactive terminal"}},
	}
}

// cloudEnvironmentRequest is what a codex-cloud or claude-cloud delegate knows before it picks
// an account: the target repository, if any, and an explicit environment.
type cloudEnvironmentRequest struct {
	// repo is selector.settings.repo, else the GitHub origin of cwd, else empty.
	repo string
	// repoSource is "selector.settings.repo", "git_origin" or empty.
	repoSource string
	// environment is selector.settings.environment.
	environment string
}

// explicitEnvironmentKey records that the caller named the environment.
const explicitEnvironmentKey = "selector.settings.environment"

// resolveCloudEnvironmentRequest reads the target repository without starting
// Git. Outside a GitHub checkout the repository is unknown, which is not an
// error: an explicit or default environment can still run.
func resolveCloudEnvironmentRequest(cwd string, settings *delegation.Settings) (cloudEnvironmentRequest, *output.Error) {
	var request cloudEnvironmentRequest
	if settings != nil {
		request.environment = settings.Environment
		if settings.Repo != "" {
			if !launchrecipe.ValidCloudRepo(settings.Repo) {
				return request, delegateError(output.CodeUsage, "delegate_invalid_cloud_repo", "selector.settings.repo must be a GitHub owner/repo or a repository name")
			}
			request.repo, request.repoSource = settings.Repo, "selector.settings.repo"
			return request, nil
		}
	}
	remote, _ := localCloudGit(cwd)
	if repo, ok := githubRepository(remote); ok && launchrecipe.ValidCloudRepo(repo) {
		request.repo, request.repoSource = repo, "git_origin"
	}
	return request, nil
}

// cloudRepoDetail reports the target repository in diagnostics.
func (r cloudEnvironmentRequest) detail() map[string]any {
	detail := map[string]any{"repo": r.repo, "repo_source": r.repoSource}
	if r.repo == "" {
		detail["repo_source"] = "unknown"
	}
	return detail
}

// filterCloudPoolCandidates keeps the pool candidates that can launch the
// target repository, before capacity chooses among them. Saved environment
// IDs belong to one account, so each cloud candidate resolves its own
// environment; a candidate with none is skipped with a warning. An explicit
// environment in a pool of several cloud accounts must belong to exactly one
// of them, so a run never lands on an account that cannot open it.
func filterCloudPoolCandidates(profile config.Profile, name string, pool config.CapacityPool, viable []viablePoolCandidate, request cloudEnvironmentRequest) ([]viablePoolCandidate, []output.Warning, *output.Error) {
	accounts := config.CloudPoolAccounts(pool)
	explicitCloudSetting := request.environment != "" || request.repoSource == "selector.settings.repo"
	hasCloudCandidate := false
	for _, item := range viable {
		if launchrecipe.SupportsCloudEnvironment(item.resolution.Resolved.Harness) {
			hasCloudCandidate = true
			break
		}
	}
	kept := make([]viablePoolCandidate, 0, len(viable))
	var warnings []output.Warning
	configured := map[string][]string{}
	matchedAccounts := map[string]bool{}
	cloudSeen := false
	for _, item := range viable {
		if !launchrecipe.SupportsCloudEnvironment(item.resolution.Resolved.Harness) {
			// When the caller explicitly supplied cloud-only repo/environment settings
			// against a mixed pool, drop non-cloud candidates before capacity ranking so
			// selection cannot pick a local candidate that launch will immediately reject.
			if hasCloudCandidate && explicitCloudSetting {
				continue
			}
			kept = append(kept, item)
			continue
		}
		cloudSeen = true
		environments, fallback, err := config.CandidateCloudEnvironments(profile, pool, item.candidate)
		if err != nil {
			return nil, nil, delegateError(output.CodeAmbiguousReference, "delegate_ambiguous_environment", err.Error()).WithDetail("pool", name).WithDetail("account", item.candidate.Account)
		}
		configured[item.candidate.Account] = config.CloudEnvironmentKeys(environments, fallback)
		if request.environment != "" {
			if len(accounts) <= 1 || cloudEnvironmentConfigured(environments, fallback, request.environment) {
				item.cloud = &config.CloudEnvironmentMatch{EnvironmentID: request.environment, Key: explicitEnvironmentKey}
				matchedAccounts[item.candidate.Account] = true
				kept = append(kept, item)
			}
			continue
		}
		match, err := config.ResolveCloudEnvironment(environments, fallback, request.repo)
		optional := !launchrecipe.RequiresCloudEnvironment(item.resolution.Resolved.Harness)
		if err != nil || (match.EnvironmentID == "" && !optional) {
			reason := "no_environment_for_repo"
			if err != nil {
				reason = "ambiguous_repo_name"
			}
			warnings = append(warnings, output.Warning{Code: "cloud_candidate_missing_environment",
				Message: "a cloud pool candidate has no saved environment for the target repository and was skipped",
				Details: map[string]any{"pool": name, "account": item.candidate.Account, "repo": request.repo, "reason": reason, "configured": configured[item.candidate.Account]}})
			continue
		}
		item.cloud = &match
		kept = append(kept, item)
	}
	if !cloudSeen {
		return kept, warnings, nil
	}
	if request.environment != "" && len(accounts) > 1 && len(matchedAccounts) != 1 {
		names := make([]string, 0, len(matchedAccounts))
		for account := range matchedAccounts {
			names = append(names, account)
		}
		sort.Strings(names)
		diagnostic, message := "delegate_cloud_environment_account_unmatched", "selector.settings.environment is not configured for any account in this multi-account cloud pool; environment IDs are account-scoped"
		if len(names) > 1 {
			diagnostic, message = "delegate_cloud_environment_account_ambiguous", "selector.settings.environment is configured for more than one account in this cloud pool"
		}
		return nil, warnings, delegateError(output.CodeUsage, diagnostic, message).WithDetail("pool", name).WithDetail("accounts", accounts).WithDetail("matching_accounts", names).
			WithActions(output.NextAction{Label: "Omit selector.settings.environment and let the pool resolve each account's environment from selector.settings.repo", Argv: []string{"agentctl", "help", "delegate"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	if len(kept) == 0 {
		problem := delegateError(output.CodeUsage, "delegate_cloud_environment_required", "no cloud pool candidate has a saved environment for the target repository; set selector.settings.repo or selector.settings.environment, or add environments to the pool candidates").
			WithDetail("pool", name).WithDetail("configured", configured)
		for key, value := range request.detail() {
			problem.WithDetail(key, value)
		}
		return nil, warnings, problem
	}
	// When a bare repository name matched owner-qualified keys across multiple
	// accounts, reject conflicting owners so capacity never silently picks the
	// repository as well as the account.
	if request.environment == "" && request.repo != "" && !strings.Contains(request.repo, "/") {
		owners := map[string]string{}
		for _, item := range kept {
			if item.cloud == nil || !strings.Contains(item.cloud.Key, "/") {
				continue
			}
			folded := strings.ToLower(item.cloud.Key)
			if _, exists := owners[folded]; !exists {
				owners[folded] = item.cloud.Key
			}
		}
		if len(owners) > 1 {
			matches := make([]string, 0, len(owners))
			for _, key := range owners {
				matches = append(matches, key)
			}
			sort.Strings(matches)
			problem := delegateError(output.CodeAmbiguousReference, "delegate_cloud_repo_ambiguous", "multiple repositories match bare name across pool accounts: "+strings.Join(matches, ", ")+"; set selector.settings.repo to owner/repo").
				WithDetail("pool", name).WithDetail("matches", matches)
			for key, value := range request.detail() {
				problem.WithDetail(key, value)
			}
			return nil, warnings, problem
		}
	}
	return kept, warnings, nil
}

func cloudEnvironmentConfigured(environments map[string]string, fallback, id string) bool {
	if fallback == id {
		return true
	}
	for _, value := range environments {
		if value == id {
			return true
		}
	}
	return false
}

// resolveDelegateCloudEnvironment settles the environment of a codex-cloud or
// claude-cloud launch that is not a pool choice: an explicit environment, else the
// adapter's environment for the target repository.
func resolveDelegateCloudEnvironment(profile config.Profile, harness string, request cloudEnvironmentRequest) (config.CloudEnvironmentMatch, *output.Error) {
	if request.environment != "" {
		return config.CloudEnvironmentMatch{EnvironmentID: request.environment, Key: explicitEnvironmentKey}, nil
	}
	environments, fallback, err := config.CloudAdapterEnvironments(profile, harness)
	if err != nil {
		return config.CloudEnvironmentMatch{}, delegateError(output.CodeAmbiguousReference, "delegate_ambiguous_environment", err.Error())
	}
	match, err := config.ResolveCloudEnvironment(environments, fallback, request.repo)
	if err != nil {
		problem := delegateError(output.CodeAmbiguousReference, "delegate_cloud_repo_ambiguous", err.Error()+"; set selector.settings.repo to owner/repo")
		for key, value := range request.detail() {
			problem.WithDetail(key, value)
		}
		return match, problem
	}
	if match.EnvironmentID == "" && launchrecipe.RequiresCloudEnvironment(harness) {
		problem := delegateError(output.CodeUsage, "delegate_cloud_environment_required", harness+" has no saved environment for the target repository. Set selector.settings.environment or selector.settings.repo, or add adapters."+harness+".environments.").
			WithDetail("configured", config.CloudEnvironmentKeys(environments, fallback))
		for key, value := range request.detail() {
			problem.WithDetail(key, value)
		}
		return match, problem
	}
	return match, nil
}

// cloudEnvironmentProblem reports a pool refusal about cloud environments,
// which must not fall back to the default account.
func cloudEnvironmentProblem(problem *output.Error) bool {
	code, _ := problem.Details["diagnostic_code"].(string)
	switch code {
	case "delegate_cloud_environment_required", "delegate_cloud_environment_account_unmatched", "delegate_cloud_environment_account_ambiguous", "delegate_ambiguous_environment", "delegate_cloud_repo_ambiguous":
		return true
	}
	return false
}

// cloneCloudTarget carries a frozen cloud target to a follow-up turn: the
// thread keeps the environment, repository and account it started with.
func cloneCloudTarget(target *model.CloudTarget) *model.CloudTarget {
	if target == nil {
		return nil
	}
	clone := *target
	return &clone
}
