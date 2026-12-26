package main

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

// claudeCloudRunTag is the Agentctl-Run trailer value of one claude-cloud
// delegation: the first 8 hex characters of sha256("claude-cloud:" + profile +
// ":" + request_key). --plan and the live launch derive the same tag, and a
// retry with the same key keeps it.
func claudeCloudRunTag(profile, requestKey string) string {
	return cloudRunTag("claude-cloud", profile, requestKey)
}

// cloudRunTag applies the same derivation to any asynchronous cloud harness.
func cloudRunTag(harness, profile, requestKey string) string {
	sum := sha256.Sum256([]byte(harness + ":" + profile + ":" + strings.TrimSpace(requestKey)))
	return hex.EncodeToString(sum[:])[:8]
}

// claudeCloudHandoffFooter is the deterministic git handoff contract appended
// to a claude-cloud prompt. The session's pushes are the only external signal
// of its progress, so the footer asks for an early WIP push and a final push,
// both tagged with the run tag await --watch-remote correlates on.
func claudeCloudHandoffFooter(tag string) string {
	return "\n\n---\nagentctl handoff contract (Agentctl-Run: " + tag + "):\n" +
		"- Push all work only to the claude/... branch this session was assigned. Never push feat/... branches and do not depend on gh pr create.\n" +
		"- Within 3-5 minutes of starting, push an initial WIP/scope commit to that branch with the git trailers `Agentctl-Run: " + tag + "` and `Agentctl-Status: wip`.\n" +
		"- On completion, push final commits whose message records a summary and the test results, with the trailers `Agentctl-Run: " + tag + "` and `Agentctl-Status: done`.\n" +
		"- If you are blocked, push what you have with `Agentctl-Run: " + tag + "` and `Agentctl-Status: blocked`, and explain the blocker in the commit message.\n"
}

func claudeCloudFollowUpReminder(tag string) string {
	return "\n\n---\nagentctl follow-up contract (Agentctl-Run: " + tag + "): push to your assigned claude/... branch and end your final commit with trailers `Agentctl-Run: " + tag + "` and `Agentctl-Status: done` (or `blocked`).\n"
}

// resolveClaudeCloudCheckout reads the checkout an asynchronous cloud session
// (claude-cloud or antigravity-cloud) starts from, by its GitHub origin. A repository named in selector.settings.repo must be that
// same repository, so Claude never starts a session against the wrong one.
func resolveClaudeCloudCheckout(cwd, requested string) (string, *output.Error) {
	remote, _ := localCloudGit(cwd)
	repo, ok := githubRepository(remote)
	if !ok || strings.Contains("/"+repo+"/", "/../") || strings.Contains("/"+repo+"/", "/./") {
		return "", delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_repository_unavailable", "claude-cloud starts from the local checkout: run from a Git checkout whose origin is a GitHub repository, with the base branch already pushed")
	}
	if requested != "" && !sameCloudRepo(repo, requested) {
		return "", delegateError(output.CodeUsage, "delegate_cloud_repo_mismatch", "selector.settings.repo names a different repository than the checkout's GitHub origin; claude-cloud clones the checkout's origin, so run from a checkout of the requested repository").
			WithDetail("repo", requested).WithDetail("checkout_repo", repo)
	}
	return repo, nil
}

// sameCloudRepo matches owner/repo case-insensitively; a bare name matches
// the repository-name part.
func sameCloudRepo(checkout, requested string) bool {
	if strings.Contains(requested, "/") {
		return strings.EqualFold(checkout, requested)
	}
	_, name, _ := strings.Cut(checkout, "/")
	return strings.EqualFold(name, requested)
}

// absoluteJournalPath resolves relative --journal flags before embedding them
// in emitted await commands so the command still addresses the same journal
// from another working directory.
func absoluteJournalPath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.Abs(path); err == nil {
		return resolved
	}
	return path
}

// Remote watches require the execution ID and checkout on the launching host.
func cloudSubmissionWarning(harness string, binding *model.DelegationBinding, id, journal string) output.Warning {
	where, scope := "", ""
	if remote := binding.RemotePlan; remote != nil {
		id = remote.ExecutionID.String()
		where = " on " + remote.Host
	} else if journal != "" {
		scope = " --journal " + shellQuote(journal)
	}
	return output.Warning{
		Code:    strings.ReplaceAll(harness, "-", "_") + "_async_submission",
		Message: "COMPLETED confirms submission only. Remote work may still be running. Check progress" + where + " with agentctl await " + id + " --watch-remote --until done" + scope,
		Details: map[string]any{"collection": model.CloudCollectionAsyncSession},
	}
}

// claudeCloudActions lists, in order: watch the session's pushes, send a
// follow-up turn, and teleport the session's branch into a clean checkout.
func claudeCloudActions(binding *model.DelegationBinding, receipt *model.CloudReceipt, executionID string) []output.NextAction {
	if executionID == "" {
		executionID = "<execution-id>"
	}
	session := "<session-id>"
	if receipt != nil && receipt.SessionID != "" {
		session = receipt.SessionID
	}
	actions := []output.NextAction{
		{Label: "Watch the cloud session's claude/... pushes for liveness and completion", Argv: []string{"agentctl", "await", executionID, "--watch-remote", "--until", "done"}, SideEffectClass: output.ReadOnly, Preconditions: []string{"read-only git ls-remote against the checkout's origin"}},
		{Label: "Send a follow-up turn to the same cloud session", Argv: []string{"agentctl", "continue", executionID, "--request-key", "<key>", "--prompt-file", "<path>"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"choose a new request key for this turn"}},
	}
	if binding != nil && binding.NativePlan != nil {
		if recipe := binding.NativePlan.Recipe(); len(recipe) > 0 {
			actions = append(actions, output.NextAction{Label: "Teleport the cloud session's branch into the local checkout", Argv: []string{recipe[0], "--teleport", session}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"clean local checkout of the session's repository", "interactive terminal"}})
		}
	}
	return actions
}
