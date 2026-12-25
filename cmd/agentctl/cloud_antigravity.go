package main

import (
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

// asyncCloudSession reports a harness whose completed execution is only a
// submission receipt and whose progress is read from Git pushes.
func asyncCloudSession(harness string) bool {
	return harness == "claude-cloud" || harness == "antigravity-cloud"
}

// antigravityCloudCollection describes the antigravity-cloud receipt.
const antigravityCloudCollection = model.CloudCollectionAsyncSession + ": the receipt proves the remote agent was launched, not that its work finished; watch its antigravity/... pushes with agentctl await <id> --watch-remote --until done"

// antigravityCloudHandoffFooter is the deterministic git handoff contract
// appended to an antigravity-cloud prompt. Pushes are the only external signal
// of the remote agent's progress.
func antigravityCloudHandoffFooter(tag string) string {
	return "\n\n---\nagentctl handoff contract (Agentctl-Run: " + tag + "):\n" +
		"- Work on a new feature branch named `antigravity/agentctl-" + tag + "` and push all work to it. Never push to the default branch.\n" +
		"- Within 3-5 minutes of starting, push an initial WIP/scope commit to that branch with the git trailers `Agentctl-Run: " + tag + "` and `Agentctl-Status: wip`.\n" +
		"- On completion, push final commits whose message records a summary and the test results, with the trailers `Agentctl-Run: " + tag + "` and `Agentctl-Status: done`. Open a pull request if you can.\n" +
		"- If you are blocked, push what you have with `Agentctl-Run: " + tag + "` and `Agentctl-Status: blocked`, and explain the blocker in the commit message.\n"
}

func antigravityCloudActions(executionID string) []output.NextAction {
	if executionID == "" {
		executionID = "<execution-id>"
	}
	return []output.NextAction{
		{Label: "Watch the remote agent's antigravity/... pushes for liveness and completion", Argv: []string{"agentctl", "await", executionID, "--watch-remote", "--until", "done"}, SideEffectClass: output.ReadOnly, Preconditions: []string{"read-only git ls-remote against the checkout's origin"}},
	}
}
