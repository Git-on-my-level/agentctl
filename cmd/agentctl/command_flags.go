package main

import (
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/output"
)

// commandValueFlags lists the flags whose next token is a value rather than a
// command token. Parsers consume those values verbatim, so a value such as
// "--help" or "--plan" is not itself a flag. Inline help and prompt repairs use
// this grammar instead of scanning raw token shapes.
var commandValueFlags = map[string]map[string]bool{
	"admission": flagSet("--bucket", "--harness", "--model", "--priority", "--holder", "--wait", "--pid", "--attempts", "--throttled", "--at", "--idempotency-key", "--format", "--output"),
	"run": flagSet("--execution-id", "--label", "--anx-card", "--task-contract", "--adapter",
		"--timeout", "--prompt-file", "--prompt-delivery", "--cwd", "--idempotency-key",
		"--issue", "--run", "--keep-local", "--state", "--work"),
	"delegate": flagSet("--request-file", "--request-json", "--prompt-file", "--cwd", "--authority", "--timeout",
		"--label", "--anx-card", "--require-result-source", "--min-result-bytes", "--work", "--state", "--keep-local"),
	"continue": flagSet("--mode", "--request-key", "--prompt-file", "--timeout", "--label",
		"--require-result-source", "--min-result-bytes"),
	"dispatch": flagSet("--route", "--title", "--prompt-file", "--project", "--status",
		"--idempotency-key", "--label"),
	"steer":  flagSet("--prompt-file", "--idempotency-key", "--timeout"),
	"fanout": flagSet("--manifest", "--concurrency", "--keep-local", "--work", "--state"),
	"status": flagSet("--output"),
	"events": flagSet("--after-sequence", "--limit", "--kind", "--output"),
	"recent": flagSet("--limit", "--state", "--liveness", "--adapter", "--label", "--caller",
		"--since", "--until", "--cursor", "--output"),
	"inbox": flagSet("--limit", "--stale-after", "--adapter", "--label", "--output"),
	"reconcile": flagSet("--stale-after", "--collect-older-than", "--legacy-stale-after",
		"--adapter", "--label", "--plan-digest", "--output"),
	"workspace": flagSet("--path", "--output"),
	"await":     flagSet("--timeout", "--output", "--cwd", "--poll-interval", "--first-push-timeout", "--stall-timeout", "--until"),
	"await-any": flagSet("--execution", "--label-prefix", "--timeout", "--kinds", "--since", "--output"),
	"result": flagSet("--require-result-source", "--min-result-bytes", "--label", "--limit",
		"--before", "--output"),
	"promote": flagSet("--title", "--handoff-file", "--output"),
	"subscribe": flagSet("--execution", "--label-prefix", "--authority", "--destination", "--target",
		"--arg", "--allow-host", "--credential-ref", "--kind", "--ttl", "--output"),
	"supervisor":   flagSet("--output", "--socket", "--state-dir", "--interval", "--platform", "--executable"),
	"bootstrap":    flagSet("--harness", "--home", "--target-dir", "--expected-digest", "--output"),
	"config":       flagSet("--config-bundle", "--remote", "--ref", "--bundle", "--checkout", "--output", "--environment"),
	"skills":       flagSet("--expected-digest", "--output"),
	"data":         flagSet("--before", "--plan-digest", "--limit", "--output"),
	"schema":       flagSet("--output"),
	"doctor":       flagSet("--adapter", "--output"),
	"capabilities": flagSet("--require", "--executable", "--output"),
	"route": flagSet("--output", "--work", "--state", "--mode", "--repo", "--instances", "--host", "--fanout", "--linked-hosts",
		"--prefer", "--pin", "--drain", "--exclude", "--reserve", "--reserve-per-day", "--preset", "--ceiling", "--expires", "--until-reset", "--until-reset-consumed", "--reason"),
	"children": flagSet("--execution", "--provider", "--native-session-id", "--output"),
	"identity": flagSet("--execution", "--provider", "--native-session-id", "--output"),
	"orient":   flagSet("--limit", "--output"),
	"update":   flagSet("--output"),
	"anx":      flagSet("--output"),
	"help":     flagSet("--output"),
	// context and knowledge share knowledgecmd's flag grammar (Go flag package).
	"context":   flagSet("--bundle", "--checkout", "--destination", "--host", "--host-role", "--host-roles", "--issue", "--max", "--max-bytes", "--max-records", "--output", "--project", "--query", "--remote", "--remotes", "--render", "--render-max-bytes", "--render-path", "--repository", "--repository-root", "--resource", "--resources", "--run", "--side-effect", "--side-effect-boundary", "--source", "--task-kind"),
	"knowledge": flagSet("--bundle", "--checkout", "--destination", "--host", "--host-role", "--host-roles", "--issue", "--max", "--max-bytes", "--max-records", "--output", "--project", "--query", "--remote", "--remotes", "--render", "--render-max-bytes", "--render-path", "--repository", "--repository-root", "--resource", "--resources", "--run", "--side-effect", "--side-effect-boundary", "--source", "--task-kind"),
}

func flagSet(flags ...string) map[string]bool {
	set := make(map[string]bool, len(flags))
	for _, flag := range flags {
		set[flag] = true
	}
	return set
}

// goFlagCommands parse with Go's flag package, which accepts -name as well as --name.
var goFlagCommands = map[string]bool{"context": true, "knowledge": true, "admission": true}

// missingFlagValue reports a trailing token in a parser where every remaining
// flag takes a value. A token the command does not define is unknown, not short
// of a value.
func missingFlagValue(command, token string) *output.Error {
	if commandFlagTakesValue(command, token) {
		return output.NewError(output.CodeUsage, token+" requires a value", false).WithDetail("flag", token)
	}
	return unexpectedArgument(command, token)
}

func unexpectedArgument(command, token string) *output.Error {
	if strings.HasPrefix(token, "-") {
		return output.NewError(output.CodeUsage, "unknown "+command+" flag", false).WithDetail("flag", token)
	}
	return output.NewError(output.CodeUsage, "unexpected "+command+" argument", false).WithDetail("argument", token)
}

func commandFlagTakesValue(command, flag string) bool {
	if goFlagCommands[command] && strings.HasPrefix(flag, "-") && !strings.HasPrefix(flag, "--") {
		flag = "-" + flag
	}
	return commandValueFlags[command][flag]
}
