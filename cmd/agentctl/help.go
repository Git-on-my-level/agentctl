package main

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/portableasset"
)

type commandHelp struct {
	Name            string                 `json:"name"`
	Summary         string                 `json:"summary"`
	Usage           string                 `json:"usage"`
	SideEffectClass output.SideEffectClass `json:"side_effect_class"`
	Defaults        []string               `json:"defaults"`
	Examples        [][]string             `json:"examples"`
	Related         []string               `json:"related_topics,omitempty"`
	// Text replaces the generated plain-text body when a topic needs its own.
	Text string `json:"-"`
}

func helpTopics() map[string]commandHelp {
	return map[string]commandHelp{
		"doctor": {
			Name: "doctor", Summary: "Answer whether detected agents can launch, be observed, and return results.", Usage: "agentctl doctor [--adapter name] [--static] [--full] [--verbose]",
			SideEffectClass: output.ReadOnly, Defaults: []string{"checks bootstrap, journal, configuration, supervisor, and detected adapters", "a non-release installed version reports update_check skipped_dev_build", "live capability probes are enabled", "--verbose adds agent_preferences, which config show also reports"},
			Examples: [][]string{{"agentctl", "doctor"}, {"agentctl", "doctor", "--adapter", "cursor"}}, Related: []string{"bootstrap", "capabilities", "run"},
		},
		"bootstrap": {
			Name: "bootstrap", Summary: "Inspect or reconcile agentctl across detected local harnesses.", Usage: "agentctl bootstrap status|update|adopt [flags]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"status is read-only and reports instruction pointer path, state, digest, and revision per harness", "update detects supported harnesses and canonical roots", "update heals, appends, or creates documented user-global instruction pointers unless config sets bootstrap.instruction_pointers=off", "update refuses drifted user-edited pointer bodies and duplicate unmanaged skill collisions"},
			Examples: [][]string{{"agentctl", "bootstrap", "status"}, {"agentctl", "bootstrap", "update", "--dry-run"}, {"agentctl", "bootstrap", "update"}}, Related: []string{"bootstrap update", "doctor"},
		},
		"bootstrap adopt": {
			Name: "bootstrap adopt", Summary: "Plan explicit adoption of an exact published legacy skill.", Usage: "agentctl bootstrap adopt --harness name [--home path] [--target-dir path] [--apply --expected-digest sha256:...]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"read-only plan unless --apply", "one exact local harness root", "only bundled published hashes", "apply requires the complete plan digest and keeps a backup", "custom files, symlinks, and modified content are conflicts", "does not edit instruction pointers or Multica workspace state"},
			Examples: [][]string{{"agentctl", "bootstrap", "adopt", "--harness", "hermes"}}, Related: []string{"bootstrap update", "bootstrap"},
		},
		"bootstrap update": {
			Name: "bootstrap update", Summary: "Reconcile the embedded portable skill and delegation pointers for detected harnesses.", Usage: "agentctl bootstrap update [--dry-run] [--no-instruction-pointers] [--harness names] [--home path] [--target-dir path]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"all detected harnesses", "canonical skill roots", "managed skill upgrades, missing installs, and digest-matching unmarked copies", "instruction pointers append to existing unmarked files, create missing documented files except OMP, repair a truncated marker, and upgrade exact shipped revisions", "duplicate and user-edited pointer blocks remain conflicts", "opt out with bootstrap.instruction_pointers=off or --no-instruction-pointers", "no legacy-copy deletion", "no new supervisor service"},
			Examples: [][]string{{"agentctl", "bootstrap", "update", "--dry-run"}, {"agentctl", "bootstrap", "update"}, {"agentctl", "bootstrap", "update", "--harness", "cursor"}, {"agentctl", "bootstrap", "update", "--no-instruction-pointers"}}, Related: []string{"bootstrap", "doctor"},
		},
		"capabilities": {
			Name: "capabilities", Summary: "Return a concise live viability projection for one adapter.", Usage: "agentctl capabilities <adapter> [--require names] [--full] [--static] [--executable path]",
			SideEffectClass: output.ReadOnly, Defaults: []string{"concise summary", "live probe", "all capabilities when --require is omitted"},
			Examples: [][]string{{"agentctl", "capabilities", "codex"}, {"agentctl", "capabilities", "cursor", "--require", "launch,result_content"}}, Related: []string{"doctor", "run"},
		},
		"orient": {
			Name: "orient", Summary: "Describe the current worktree, configured authorities, static adapter health, and workspace-scoped executions in one read-only snapshot.", Usage: "agentctl orient [--limit n]",
			SideEffectClass: output.ReadOnly, Defaults: []string{"current working directory", "at most 10 workspace-matched execution records total", "newest active executions first, then newest terminal executions within the remaining limit", "no Git fetch", "no adapter launch or remote authentication probe", "journal opens read-only and an absent journal is reported as unconfigured", "raw prompts, transcripts, results, and per-execution paths omitted", "static adapter health proves only local executable availability"},
			Examples: [][]string{{"agentctl", "orient"}, {"agentctl", "orient", "--limit", "25"}}, Related: []string{"doctor", "recent", "route"},
		},
		"delegate": {
			Name: "delegate", Summary: "Default way to start a native agent: resolve a selector and apply reviewed permission defaults.",
			Usage:           "agentctl delegate (--request-file path|--request-json json) (--prompt-file path|--prompt-stdin) [--cwd path] [--work name] [--state name] [--keep-local reason] [--plan] [--detach] [--wait [--content] [--require-result-source source] [--min-result-bytes n]] [--timeout duration] [--label name ...] [--anx-card card:<slug>] [--authority auto|native|multica]",
			SideEffectClass: output.ExternalSideEffect,
			Defaults: []string{
				"the same profile, request key, and inputs recover the original work and never relaunch it; changed inputs conflict",
				"the selector needs a family, model, or pool; selector.settings.access defaults to coding",
				"at load5 >= 1 per CPU portable work prefers its cloud pool, other native launches queue. status shows admission.host_load and the release threshold. --keep-local records the reason and bypasses load only",
				"Codex coding delegates in linked Git worktrees grant --add-dir for shared and worktree Git metadata. read_only never adds writable paths",
				"foreground ownership and no execution timeout by default; --detach survives parent exit and excludes --wait",
				"OpenCode with selector.pool review or explicit selector.model and label review or *-review defaults to 15m, logs private debug diagnostics and retries an unknown failure once on the same model",
				"local plans never write state; remote native delegation uses SSH and always detaches",
				"capacity pools, permissions, provider, cloud, and SSH contracts: agentctl help portable structured-delegation",
			},
			Examples: [][]string{{"agentctl", "delegate", "--request-json", `{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}`, "--prompt-file", "task.md", "--wait", "--content"}},
			Related:  []string{"portable structured-delegation", "await", "result", "continue", "steer"},
			Text:     delegateHelp,
		},
		"admission": {
			Name: "admission", Summary: "Inspect or share host-local provider slots with native launchers.",
			Usage: "agentctl admission match|status|acquire|release|observe [flags]", SideEffectClass: output.LocalOperationalWrite,
			Defaults: []string{"status and match are read-only", "all launchers must use the same journal directory and bucket", "set AGENTCTL_ADMISSION_PRIORITY=interactive for a native invocation"},
			Examples: [][]string{{"agentctl", "admission", "status"}, {"agentctl", "admission", "status", "--format", "prom"}},
			Related:  []string{"admission status", "admission match", "admission acquire", "admission release", "admission observe", "delegate"},
		},
		"admission status": {
			Name: "admission status", Summary: "Read active slots, queue depth, and controller measurements.",
			Usage: "agentctl admission status [--bucket name] [--format prom]", SideEffectClass: output.ReadOnly,
			Defaults: []string{"in_use includes counted native leases granted at max_wait; JSON and text report over_window"},
		},
		"admission match": {
			Name: "admission match", Summary: "Resolve the configured bucket and enabled flag for an exact native model ID.",
			Usage: "agentctl admission match --harness name --model id", SideEffectClass: output.ReadOnly,
		},
		"admission acquire": {
			Name: "admission acquire", Summary: "Reserve a slot before an external launcher claims work.",
			Usage:           "agentctl admission acquire --bucket name --holder id [--priority interactive|background] [--wait duration|--no-wait] [--pid owner-pid]",
			SideEffectClass: output.LocalOperationalWrite,
			Defaults:        []string{"background priority", "owner PID defaults to the immediate parent", "waits up to the configured max_wait; denied is a successful reply with granted=false", "repeat with the same holder and owner generation to recover the grant"},
		},
		"admission release": {
			Name: "admission release", Summary: "Release an external slot after the task or claim ends.",
			Usage: "agentctl admission release --bucket name --holder id", SideEffectClass: output.LocalOperationalWrite,
		},
		"admission observe": {
			Name: "admission observe", Summary: "Record external successful step starts plus structured HTTP 429 attempts.",
			Usage: "agentctl admission observe --bucket name --attempts N --throttled M [--at RFC3339] [--idempotency-key id]", SideEffectClass: output.LocalOperationalWrite,
			Defaults: []string{"time defaults to now", "reuse a key and the same inputs within one hour to get duplicate=true without recording the counts again", "each unkeyed call adds its counts"},
		},
		"children": {
			Name: "children", Summary: "Find this caller's uncollected children and active children without known collectors.", Usage: childrenUsage,
			SideEffectClass: output.ReadOnly,
			Defaults:        []string{"current identity scope; --execution selects one parent, --provider plus --native-session-id selects one native session", "attributed retained rows only; no historical backfill", "1.5 second scan budget, 50ms read-lock attempts, bounded pages; incomplete scans fail closed with children_query_incomplete", "never takes a write lock, reads results, acknowledges, contacts SSH, or runs maintenance", "macOS/Linux live await and delegate/continue --wait hold kernel waiter locks through delivery; process death releases them; await-any and old/external waiters remain unknown", "live awaits cover local remote-forwarding IDs; subscriptions cover only local execution events; attention always remains actionable and conflicted evidence is not covered by a live await; registration is best effort and never refuses primary work", "--summary preserves counts and omits executions"},
			Examples:        [][]string{{"agentctl", "children"}, {"agentctl", "children", "--provider", "claude", "--native-session-id", "example-session", "--summary"}}, Related: []string{"identity", "await", "subscribe", "recent"},
		},
		"identity": {
			Name: "identity", Summary: "Read provider, native-conversation correlation, and capability evidence without probes or writes.", Usage: identityUsage,
			SideEffectClass: output.ReadOnly,
			Defaults:        []string{"JSON result schema agentctl.identity.v1", "unknown identity is null; environment and explicit hints are self-reported", "managed execution evidence suppresses inherited native conversation environment", "native session IDs are provider-scoped hashes, never resume handles or agent principals", "consumers add their independently enrolled host namespace", "executable presence is inventory, not active identity or capability", "expert run does not gain continuation without a frozen delegation recipe"},
			Examples:        [][]string{{"agentctl", "identity", "--json"}, {"agentctl", "identity", "--provider", "custom-agent", "--native-session-id", "example-session"}}, Related: []string{"doctor", "capabilities", "continue", "schema"},
		},

		"run": {
			Name: "run", Summary: "Expert path: launch an exact native argv and persist its normalized execution and terminal result. Does not apply delegate permission defaults.", Usage: "agentctl run [--state name] [--work name] [--keep-local reason] [--execution-id exec-...] [--label name ...] [--anx-card card:<slug>] [--task-contract json-file] [--adapter name] [--timeout duration|--no-timeout] [--prompt-file path|--prompt-stdin] [--prompt-delivery argv|stdin|stream] [flags] -- <native argv>",
			SideEffectClass: output.ExternalSideEffect, Defaults: []string{"at load5 >= 1 per CPU, --state code_only uses a cloud recipe for the separate prompt (--work defaults to coding). Other local work queues. --keep-local records a load bypass", "prompt-root errors provide a structured stdin-source repair without changing native delivery", "plans expose foreground ownership, cancellation limits, and result collection semantics", "adapter inferred from configured exact/resolved executable paths, then configured basenames, then known executable names; equal-strength cross-harness matches require --adapter", "OpenClaw requires agent --local --json -m <nonempty prompt>; dash-leading prompts remain message values, nonblank payload whitespace is preserved, and launch adds a fresh local session key unless explicitly selected", "execution ID generated unless preallocated", "foreground ownership; --background is rejected", "use delegate --detach for parent-independent structured native work, or dispatch for Multica-owned durable work", "up to 16 exact metadata labels",
				"--anx-card card:<slug> is sugar for adding the anx.card.<slug> label; labeled runs register with Agent Nexus best-effort and never block or fail the run", "task contracts are bounded strict JSON metadata retained by status and result", "native completion never implies external acceptance", "Multica issues remain authoritative for Multica task contracts", "no wall-clock timeout", "prompt delivery argv when a prompt source is selected", "prompt delivery stream holds native stdin open for live steering and requires the adapter's live input argv", "steering needs an agentctl-managed prompt source; a prompt embedded in native argv cannot be steered", "prompt files are regular non-symlinks within --cwd and at most 8 MiB", "invocation-scoped launch and result_content preflight", "bounded final result storage", "OpenCode buffers at most a 1 MiB UTF-8 answer prefix and requires run --format json, completed final-step text or a verified answer after </think> in a completed reasoning part, and step_finish with part.reason stop plus exit 0; the recovered source is assistant_reasoning_fallback; structured 429 retries and numeric step token usage are metadata-only", "OpenCode expert reasoning fallback requires a Morph DeepSeek V4.1 Flash model selected by --model or -m and --thinking before the native -- prompt separator", "Cursor plan mode rejected because its one-shot completion is unreliable", "off-policy argv against agent_preferences warns and still launches", "a missing prompt file returns not_found with the absolute path tried and a --prompt-stdin repair whose stdin_from names the file; a literal leading ~ is reported as an unexpanded shell path"},
			Examples: [][]string{{"agentctl", "run", "--", "codex", "exec", "--json", "review this change"}, {"agentctl", "run", "--task-contract", "task-contract.json", "--", "codex", "exec", "--json", "perform the bounded task"}, {"agentctl", "run", "--label", "review", "--prompt-file", "task.md", "--prompt-delivery", "argv", "--", "cursor-agent", "--print", "--output-format", "stream-json", "--trust"}, {"agentctl", "run", "--prompt-file", "task.md", "--prompt-delivery", "argv", "--", "opencode", "run", "--format", "json", "--"}, {"agentctl", "run", "--prompt-stdin", "--prompt-delivery", "stdin", "--", "codex", "exec", "--json", "-"}}, Related: []string{"recent", "fanout", "capabilities", "await", "result", "dispatch"},
		},
		"dispatch": {
			Name: "dispatch", Summary: "Create or recover routed Multica work and persist a tracked execution handle.", Usage: "agentctl dispatch --route selector --title title (--prompt-file path|--prompt-stdin) --idempotency-key key [--project ID] [--status status] [--label name ...] [--plan]",
			SideEffectClass: output.RemoteCoordinationWrite, Defaults: []string{"status retains bounded last_operation_failure; retry the original key and inputs after resolving its category", "live agent and runtime resolution from the configured Multica workspace", "exact routed host, adapter, and concrete model required", "off-policy adapter+model against agent_preferences fails closed", "unarchived idle or working agent and online runtime required", "exact assignee and runtime reserved in a local starting execution before the remote call", "replay recovers the prepared target without mutable fleet resolution", "assigned backlog creation is bound locally before todo activation unless --status is explicit", "status must be one of Multica's seven lifecycle statuses", "caller idempotency key required", "prompt delivered only on Multica stdin and never journaled", "returns a Multica-authority exec ID", "native parent-independent work uses delegate --detach; dispatch does not accept native delegate selectors", "no local fallback", "--plan performs live read-only resolution without creating an issue or journal record"},
			Examples: [][]string{{"agentctl", "dispatch", "--route", "m5 sol", "--title", "Review the release", "--prompt-file", "task.md", "--idempotency-key", "release-review-v1", "--plan"}, {"agentctl", "dispatch", "--route", "m5 sol", "--title", "Review the release", "--prompt-stdin", "--idempotency-key", "release-review-v1"}}, Related: []string{"route", "await", "subscribe", "recent", "promote"},
		},
		"recent":           {Name: "recent", Summary: "Discover recent host-local executions without reading prompt or result records.", Usage: "agentctl recent [--limit n] [--state state|terminal|nonterminal] [--liveness value] [--unreconciled] [--adapter name] [--label name ...] [--caller harness|unknown] [--since RFC3339] [--until RFC3339] [--cursor token|--summary]", SideEffectClass: output.ReadOnly, Defaults: []string{"newest 20 executions", "without --summary, --caller or --unreconciled, rows outside the returned page are read only for id, created_at, state, liveness, adapter and labels; every returned row is fully decoded and validated", "--since includes the creation timestamp; --until excludes it", "--cursor preserves creation cutoff and binds journal/filter scope; repeat the original filters", "states and acknowledgements are live per page, not a persisted snapshot", "progress_at is recorded task progress, not probe time; null means unknown history", "--summary aggregates the entire filtered retained set without reading results or acknowledging; token_usage_by_model and token_usage_by_account sum recorded counters, runs_without_token_usage_by_adapter counts terminals missing counters", "caller attribution is explicitly declared; absent means unknown", "preflight failures are not recorded in this export", "total reports the full filtered set while count reports the returned projection", "host-local journal only", "state and liveness are independent exact filters", "repeated exact label filters use AND semantics", "--unreconciled is terminal work whose result has never been acknowledged", "terminals that predate acknowledgement tracking are not unreconciled", "acknowledgement_source distinguishes result, await, and bulk_reconciled", "paths, prompts, transcripts, and results omitted"}, Examples: [][]string{{"agentctl", "recent"}, {"agentctl", "recent", "--state", "nonterminal", "--liveness", "alive", "--label", "review"}, {"agentctl", "recent", "--liveness", "unreachable"}, {"agentctl", "recent", "--unreconciled"}}, Related: []string{"status", "await", "result"}},
		"inbox":            {Name: "inbox", Summary: "Explain host-local executions that need collection, intervention, integrity reconciliation, or bounded stale-work review.", Usage: "agentctl inbox [--limit n] [--stale-after duration] [--adapter name] [--label name ...]", SideEffectClass: output.ReadOnly, Defaults: []string{"newest 20 actionable executions, newest first", "total reports the full actionable set while count reports the returned projection", "one hour stale-observation bound", "host-local journal only", "unacknowledged terminals carry renotify_age_tier until deliberately acknowledged", "terminal failures leave the inbox when result or terminal await acknowledges collection", "conflicted evidence remains actionable after collection", "child_exit_recheck is historical indexed coverage metadata, not present uncollected work; covered-only exits skip auto-continuation; parent-attributed live awaits can warn at exit; complete hydrated execution/ack snapshots plus bounded scoped membership/valid-expiry proof skip collected history before the separate live recheck budget; missing indexed rows retain incomplete coverage; covered children remain obligations until actual collection; inbox rechecks surface waiter loss or subscription expiry/cancellation", "work health and tool liveness are reported separately", "stale recovery guidance uses recorded capability and exact authority bindings; no inferred success or cross-process control", "no adapter probe, native status refresh, result read, or acknowledgement write", "execution paths, prompts, transcripts, and results omitted; action argv preserves explicitly supplied configuration and journal paths"}, Examples: [][]string{{"agentctl", "inbox"}, {"agentctl", "inbox", "--stale-after", "2h", "--label", "review"}}, Related: []string{"recent", "status", "await", "result", "reconcile"}},
		"reconcile":        {Name: "reconcile", Summary: "Plan or apply host-local repair for orphaned native executions and old uncollected terminals.", Usage: "agentctl reconcile [--stale-after duration] [--collect-older-than duration] [--legacy-stale-after duration] [--adapter name] [--label name ...] [--include-failures] [--include-legacy-unproven] (--plan|--apply --plan-digest sha256:...)", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"exactly one of --plan or --apply", "--plan writes nothing", "--apply requires --plan-digest from the reviewed plan and writes nothing when the recomputed candidate ids, actions, and proofs differ", "stale-after defaults to 24h and accepts 1m through 720h", "collect-older-than defaults to 168h (7d) and accepts 1m through 8760h", "a trailing d means exact 24-hour days", "recorded native owners are orphaned when the launcher-recorded PID is provably gone and the last observation is older than stale-after", "a provider queue with no recorded owner or launch can be orphaned after its recorded observation freshness window plus 10s and, for unclaimed detached reservations, the maximum journal retry budget plus bounded preflight time. Recovery records admission_owner_lease_expired and heartbeat_absent", "a numeric session id is not a PID; other rows without the launcher record are ownership_unproven unless --include-legacy-unproven", "--include-legacy-unproven is off by default", "legacy-stale-after defaults to 168h and accepts 72h through 8760h", "a legacy row must be native, match the journal host id, have no launch record, and have a last observation older than legacy-stale-after", "legacy rows are listed under legacy_orphan, included in plan_digest, and recorded with evidence heartbeat_absent", "heartbeat_absent is a multi-day gap from the runner's 10s heartbeat; it is evidence, not proof the process is gone", "the legacy outcome is orphaned with owner_unproven_legacy and is never owner_lost", "a legacy numeric PID that currently exists is left unchanged and reported legacy_pid_present, without comparing start time; one whose absence cannot be proved is left unchanged and reported legacy_pid_unproven", "an unexpired runner lease is left unchanged", "a live PID, an unexpired runner lease, a recent observation, or unproven start identity is left unchanged", "Linux absence is proved only when the recorded pid namespace matches and /proc/1 or the proving process's parent is visible; missing launch start ticks are unproven, not pid reuse", "completed and cancelled terminals older than collect-older-than are stamped bulk_reconciled without reading result content", "bulk_reconciled is shown by recent and status and makes that result eligible for data cleanup", "failed, orphaned, and integrity-conflicted terminals stay uncollected unless --include-failures", "terminals that predate acknowledgement tracking are already reconciled", "journal_host_match compares origin_host_id with the host id stored in this journal and is not a machine fingerprint", "Multica issue state is not changed; local collection stamps are written", "nonterminal Multica executions older than stale-after are reported with their issue binding; reconcile does not call Multica", "repeated --label filters use AND semantics"}, Examples: [][]string{{"agentctl", "reconcile", "--plan"}, {"agentctl", "reconcile", "--stale-after", "24h", "--collect-older-than", "7d", "--adapter", "cursor", "--plan"}, {"agentctl", "reconcile", "--apply", "--plan-digest", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}, Related: []string{"inbox", "result", "recent"}},
		"workspace":        {Name: "workspace", Summary: "Group the Git-worktree scoped views of host-local executions.", Usage: "agentctl workspace owners [--path directory]", SideEffectClass: output.ReadOnly, Defaults: []string{"owners is the only subcommand; the bare group name is not a command"}, Examples: [][]string{{"agentctl", "workspace", "owners"}}, Related: []string{"workspace owners", "recent", "status"}},
		"workspace owners": {Name: "workspace owners", Summary: "Report nonterminal executions launched from Git worktrees.", Usage: "agentctl workspace owners [--path directory]", SideEffectClass: output.ReadOnly, Defaults: []string{"host-local journal only", "all attributed nonterminal executions when --path is omitted", "exact Git worktree match when --path is supplied", "launch-time provenance, never an exclusive lock", "ZCode read_only occupancy is launch_constraints on delegate --plan, not this command", "older nonterminal rows without workspace metadata make evidence_complete false"}, Examples: [][]string{{"agentctl", "workspace", "owners"}, {"agentctl", "workspace", "owners", "--path", "/absolute/worktree"}}, Related: []string{"recent", "status", "schema"}},
		"fanout": {
			Name: "fanout", Summary: "Delegate shared or distinct tasks through explicit native argv vectors with bounded concurrency.", Usage: "agentctl fanout --manifest path [--state name] [--work name] [--keep-local reason] [--concurrency n] [--fail-fast] [--plan]",
			SideEffectClass: output.ExternalSideEffect, Defaults: []string{"work and state can be set per child. At load5 >= 1 per CPU code_only uses a cloud recipe and other work queues. --keep-local records a load bypass", "manifest v1 requires schema_version, children[].argv, and a shared or per-child prompt_file", "prompt files and relative children[].cwd resolve from the manifest directory", "a child without cwd inherits the invoking process directory", "prompt_delivery is argv or stdin globally or per child", "optional unique child names correlate results; shared and child labels are a stable union of at most 16 labels", "all children preflight before any task launch; native read-only version probes may execute", "a child whose launch env marks ZCode read_only is refused in that preflight by the same launch_constraints check as delegate --plan", "preflight is not an atomic launch reservation", "foreground same-process coordination", "concurrency 2; callbacks admitted in manifest order", "each unique prompt file read once; 64 MiB total prompt bound", "existing execution IDs fail preflight; no replay or automatic retry", "fail-fast cancels admitted siblings and skips queued children", "per-child launch_attempted, recorded, state, error, and prompt digest; no raw prompts", "no automatic synthesis, group authority, or detached ownership"},
			Examples: [][]string{{"agentctl", "schema", "list"}, {"agentctl", "fanout", "--plan", "--manifest", "fanout.json"}, {"agentctl", "fanout", "--manifest", "fanout.json"}}, Related: []string{"schema", "run", "await", "result"},
		},
		"await": {
			Name: "await", Summary: "Wait for terminal state or attention without polling native session files.", Usage: "agentctl await <execution-id> [--timeout duration|--no-timeout|--through-execution-deadline] [--ignore-attention] [--content] | agentctl await <execution-id> --watch-remote [--cwd <path>] [--poll-interval 30s] [--first-push-timeout 10m] [--stall-timeout 20m] [--until first-push|update|done]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"holds a live collector lock on macOS/Linux until delivery/exit; children recognizes it, including for remote forwarding IDs; stale files never count", "native parent exit warns with open_child_await when a live exact-ID await on a direct child carries the parent's managed execution ID; exit codes stay unchanged", "no timeout", "returns immediately when attention is required", "--content writes exact stored UTF-8 answer text on completed work, with no envelope or added newline; missing content exits 3 without collection acknowledgement", "failed, cancelled and orphaned work exits 11, 12 and 13 as structured errors, including with --content; timeout is 9 and attention is 10", "callbacks stay metadata-only; subscribe --kind terminal then deduplicate event_dedupe_key and collect with result --content", "Multica-authority executions are refreshed from the bound issue status while awaiting", "two consecutive retryable Multica refresh failures are tolerated; the third returns its diagnostic", "a terminal return acknowledges the execution so it is no longer unreconciled", "follows automatic OpenCode successors from the original ID; recovery_chain lists the physical turns and pending recovery keeps waiting", "remote-forwarded executions contact their frozen SSH destination; await collects terminal metadata and the structured result, stores the outcome locally, and acknowledges locally; --content remains exact text", "--watch-remote on cursor-cloud polls the Cloud Agents API through the execution's own launcher (no Git): done when the run is FINISHED, blocked on ERROR, CANCELLED or EXPIRED, first_push when the agent's branch appears, commit_update when the branch or PR changes (a run-status change alone is not one); while the turn runs, a terminal status counts only once the journal names this turn's run, and a turn that ended with no run of its own fails with cursor_cloud_run_unrecorded; correlation cursor_agent_api; --first-push-timeout applies only to --until first-push and --stall-timeout trips only when no snapshot succeeds for that long; --cwd is ignored", "--watch-remote on antigravity-cloud works as on claude-cloud over refs/heads/antigravity/*, with no follow-up or teleport action", "--watch-remote on claude-cloud waits for the session receipt, then polls git ls-remote origin 'refs/heads/claude/*' read-only from the execution's cwd or --cwd <path> and reads new tips' last 50 commit messages in a throwaway bare repository; it never writes the checkout, its branches, HEAD or FETCH_HEAD", "if the checkout is gone, pass --cwd <path> to another checkout with the same GitHub origin. Validation precedes polling (watch_remote_cwd_missing or watch_remote_repo_mismatch)", "--watch-remote correlates a branch by Agentctl-Run: <run_tag> in its history (correlation agentctl_run_trailer), or, with a captured launch baseline, the only new claude/* branch with no Agentctl-Run trailer (inferred_single_branch); it returns watch_state first_push, commit_update, done or blocked with branch, commit_sha and commit_subject", "--until first-push returns at the first matched push, update at the first tip differing from the watch's start, done (default) at Agentctl-Status done or blocked; no matched push within --first-push-timeout (10m) or no new commit within --stall-timeout (20m) exits 9 with diagnostic_code cloud_watch_stall_timeout and a continue next action"},
			Examples: [][]string{{"agentctl", "await", "exec-..."}, {"agentctl", "await", "exec-...", "--watch-remote", "--cwd", "<path>", "--until", "first-push"}, {"agentctl", "await", "exec-...", "--content"}, {"agentctl", "await", "exec-...", "--through-execution-deadline"}, {"agentctl", "await", "exec-...", "--no-timeout", "--ignore-attention"}}, Related: []string{"status", "events", "result", "await-any"},
		},
		"await-any": {
			Name: "await-any", Summary: "Wait for the first of many executions to finish or need attention.", Usage: "agentctl await-any (--execution ID ... | --label-prefix prefix) [--timeout duration|--no-timeout] [--kinds terminal,attention] [--since RFC3339] [--include-acknowledged] [--no-acknowledge]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"no timeout", "kinds terminal and attention; stall is reserved and returns capability_unavailable (exit 5) until stall detection ships", "--label-prefix matches existing and future executions with any label starting with the prefix; unchanged polls back off from 500ms to 4s", "--label-prefix skips terminals already acknowledged or predating acknowledgement tracking unless --include-acknowledged", "--execution is level-triggered like await: a named terminal matches until the caller drops it or passes --since", "--since skips matches whose trigger_at is not after the given time; pass the previous trigger_at to resume", "the oldest trigger_at wins, ties by execution ID; pending_matches counts the rest", "integrity conflicts use observation.observed_at as trigger_at, falling back to updated_at for older evidence", "completed exits 0; failed 11, cancelled 12, orphaned 13, attention 10, conflicted evidence 13, timeout 9", "follows automatic OpenCode recovery under the logical ID, skips pending recovery, and reports recovery_chain; label selectors match the lineage once", "acknowledges the returned terminal and its recovery chain; --no-acknowledge leaves them unreconciled", "selectors accept at most 256 executions (prefix counts all matching rows, including acknowledged rows); oversized prefixes return usage with candidate_limit before SSH; narrow the prefix or use explicit IDs", "remote forwarding rows poll SSH status outside journal locks: at most 8 concurrent probes, 3s per probe, 4s per remote status scan plus up to 2s SSH pipe cleanup; budget-limited scans resume interrupted rows before the remaining tail; oldest trigger_at and pending_matches apply to observed matches; per-host probe failures are warnings and never hide an observed winner; probes retry until a winner or the wait deadline, when remaining failures return an error with per-id await actions (no-timeout keeps retrying); only the winning remote terminal is collected; once terminal is observed, collection uses the journal-busy budget independently of --timeout and still honors parent cancellation (remote collection acknowledges remotely even with --no-acknowledge); Multica-authority executions refresh only through the supervisor or a per-execution await", "journal contention retries for the --journal-busy-budget (default 120s)"},
			Examples: [][]string{{"agentctl", "await-any", "--label-prefix", "two-lane.", "--timeout", "55m"}, {"agentctl", "await-any", "--execution", "exec-...", "--execution", "exec-...", "--kinds", "terminal"}, {"agentctl", "await-any", "--label-prefix", "two-lane.", "--since", "2026-10-25T00:00:00Z"}}, Related: []string{"await", "subscribe", "result", "inbox"},
		},
		"result": {
			Name: "result", Summary: "Dereference and optionally assert guarantees on a bounded terminal result, one execution or the whole uncollected set.", Usage: "agentctl result <execution-id> [--content|--summary] [--allow-empty] [--require-result-source source] [--min-result-bytes n] | agentctl result --unreconciled [--label name ...] [--limit n] [--before execution-id] [--summary] [--allow-empty]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"pending results provide an await next action; inspect recorded dispatch failures before waiting", "single-ID result follows automatic OpenCode recovery and reports recovery_chain in JSON", "stored content or a structured failure is required", "missing answers include unavailable_reason: native_answer_missing or multica_result_route_unavailable", "generic-process extraction failures are failed/result_extraction_failed; output_ref points to a private file beside the journal with at most 64 KiB stdout; output_truncated marks truncation and output_capture_error marks capture failure; no-store-result disables capture", "failed-output-<execution-id>.txt files are diagnostic cache entries, not verified answers; at most 128 files (8 MiB) per journal directory, evicting oldest modification times first including uncollected diagnostics; output_ref may be missing; data cleanup plans and removes eligible siblings", "--content writes exact stored UTF-8 text with no envelope and no added newline", "integrity conflicts fail closed", "a successful dereference acknowledges the execution so it is no longer unreconciled", "--unreconciled collects the newest 50 uncollected terminal results through the same single-execution contract", "--unreconciled reports total alongside count for the filtered set before the exclusive cursor", "--before takes a full execution ID in this journal; continuation preserves scope, labels, summary, and allow-empty and advances past skipped items; retry without the cursor to revisit skips", "an execution that cannot be dereferenced is reported and skipped instead of failing the batch", "acknowledgement stamps are first-write-wins, so re-running collects only what remains", "--unreconciled rejects --content, --require-result-source, and --min-result-bytes because each describes exactly one result"},
			Examples: [][]string{{"agentctl", "result", "exec-..."}, {"agentctl", "result", "exec-...", "--content"}, {"agentctl", "result", "exec-...", "--require-result-source", "assistant", "--min-result-bytes", "200"}, {"agentctl", "result", "--unreconciled"}, {"agentctl", "result", "--unreconciled", "--label", "review", "--limit", "100", "--summary"}}, Related: []string{"run", "await", "events", "recent", "inbox"},
		},
		"subscribe": {
			Name: "subscribe", Summary: "Create durable at-least-once callback delivery for execution events.", Usage: "agentctl subscribe create (--execution ID | --label-prefix prefix | --authority direct|multica) --destination file|unix|webhook|command --target target [--arg value ...] [--allow-host host ...] [--credential-ref ref] [--kind kind] [--ttl duration] [--keep-after-terminal] | list | show ID | cancel ID",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"create filters terminal, attention, and artifact events", "24 hour TTL", "an --execution subscription expires after acknowledged terminal delivery", "--label-prefix matches events appended after creation by existing and future executions with any label starting with the prefix; it never auto-expires on a terminal and ends by TTL or cancel", "--execution and --label-prefix are mutually exclusive", "--kind stall is reserved and returns capability_unavailable (exit 5) until stall detection ships", "acknowledged events stay in the journal and are delivered only when --kind lists acknowledged; --kind all does not include them"},
			Examples: [][]string{{"agentctl", "subscribe", "create", "--execution", "exec-...", "--destination", "file", "--target", "/absolute/events.ndjson"}, {"agentctl", "subscribe", "create", "--label-prefix", "two-lane.", "--kind", "terminal,attention", "--ttl", "72h", "--destination", "file", "--target", "/absolute/lead-events.ndjson"}}, Related: []string{"run", "events", "supervisor", "await-any"},
		},
		"status":  {Name: "status", Summary: "Read one normalized execution envelope.", Usage: "agentctl status <execution-id>", SideEffectClass: output.ReadOnly, Defaults: []string{"remote-forwarded executions contact their frozen SSH destination read-only and preserve the local execution id; no journal refresh or acknowledgement", "native paths, prompts, and transcripts remain redacted", "automatic OpenCode recovery reports waiting while pending, then follows the linked turns and lists recovery_chain", "a failed native turn includes a fixed diagnostic template, category and native_code when available; failure.stderr contains only an allow-listed code, a 96-bit SHA-256 prefix and selected line byte length; arbitrary stderr is never journaled or used as an answer", "acknowledgement_source distinguishes result, await, and bulk_reconciled when a collection stamp exists"}, Examples: [][]string{{"agentctl", "status", "exec-..."}}, Related: []string{"events", "await", "result"}},
		"events":  {Name: "events", Summary: "Read bounded normalized event history.", Usage: "agentctl events <execution-id> [--after-sequence n] [--limit n] [--kind kind]", SideEffectClass: output.ReadOnly, Defaults: []string{"after sequence 0", "limit 100", "all semantic event kinds"}, Examples: [][]string{{"agentctl", "events", "exec-..."}, {"agentctl", "events", "exec-...", "--kind", "terminal"}}, Related: []string{"status", "subscribe", "await"}},
		"promote": {Name: "promote", Summary: "Explicitly create or recover a Multica issue for a direct execution.", Usage: "agentctl promote <execution-id> --title title [--handoff-file path] [--plan]", SideEffectClass: output.RemoteCoordinationWrite, Defaults: []string{"performs the remote mutation", "idempotent for identical semantics"}, Examples: [][]string{{"agentctl", "promote", "exec-...", "--title", "Durable follow-up", "--plan"}}, Related: []string{"route", "config"}},
		"route":   {Name: "route", Summary: "Resolve unified routing policy, inspect route status, manage auto-expiring overrides, or explain ranked host/model matches.", Usage: "agentctl route resolve --work <work> [--state code_only] [--mode cli|t3|multica] [--repo owner/repo] [--instances csv] [--host name] [--fanout n] [--linked-hosts host[=load-per-cpu],...] | status | override set|list|clear ... | explain <selector...>", SideEffectClass: output.ReadOnly, Defaults: []string{"resolve evaluates active overrides -> state_pools priority -> work_types pools -> dynamic capacity scoring", "resolve --mode t3 uses fresh ~/.local/state/capacity/host-load.json (15 min) for code_only. --linked-hosts overrides it", "idle linked hosts rank first. Busy hosts or fanout >= 4 favor cloud. No host probes", "override set writes owner-only auto-expiring prescriptions to ~/.local/state/agentctl/route-overrides.json (overridable via AGENTCTL_ROUTE_OVERRIDES) and lazily prunes expired entries on write", "override set --preset burn-credit|protect|sprint <account> expires on credit consumption (burn-credit) or reset (protect and sprint) unless a stop is supplied", "protect defaults to --reserve-per-day 0.10. Use --reserve <target> with --reserve-per-day or --ceiling and a stop such as --expires 1d for custom limits", "explain ranks reviewed host/model aliases without launching or dispatching work"}, Examples: [][]string{{"agentctl", "route", "resolve", "--work", "coding", "--state", "code_only", "--mode", "cli"}, {"agentctl", "route", "resolve", "--work", "coding", "--mode", "t3", "--fanout", "2", "--linked-hosts", "studio=0.3,air=1.4"}, {"agentctl", "route", "status"}, {"agentctl", "route", "override", "list"}, {"agentctl", "route", "explain", "--", "studio", "omp"}}, Related: []string{"delegate", "run", "dispatch", "promote"}},
		"route resolve": {
			Name: "route resolve", Summary: "Choose a pool, account, host, or cloud placement from routing policy without launching.", Usage: "agentctl route resolve --work <work> [--state code_only] [--mode cli|t3|multica] [--repo owner/repo] [--instances csv] [--host name] [--fanout n] [--linked-hosts host[=load-per-cpu],...]",
			SideEffectClass: output.ReadOnly, Defaults: []string{"evaluates active overrides -> state_pools priority -> work_types pools -> dynamic capacity scoring", "--mode t3 uses ~/.local/state/capacity/host-load.json (age <= 15 min) for code_only. --linked-hosts overrides the file. Busy hosts or fanout >= 4 favor cloud", "routing_policy.linked_hosts can narrow configured targets. resolve never probes hosts"},
			Examples: [][]string{{"agentctl", "route", "resolve", "--work", "coding", "--state", "code_only", "--mode", "cli"}}, Related: []string{"route", "route override", "delegate"},
		},
		"route status": {
			Name: "route status", Summary: "Show capacity facts and active overrides that routing uses.", Usage: "agentctl route status",
			SideEffectClass: output.ReadOnly, Examples: [][]string{{"agentctl", "route", "status"}}, Related: []string{"route resolve", "route override"},
		},
		"route override": {
			Name: "route override", Summary: "Set, list, or clear auto-expiring routing overrides.", Usage: "agentctl route override set (--prefer|--pin|--drain|--exclude|--reserve <target> | --preset burn-credit|protect|sprint <account>) [--work csv] [--state csv] [--ceiling n] [--reserve-per-day n] [--expires 1d|--until-reset account|--until-reset-consumed account] [--reason text] | list | clear ...",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"set writes owner-only prescriptions to ~/.local/state/agentctl/route-overrides.json (AGENTCTL_ROUTE_OVERRIDES overrides it) and prunes expired entries", "burn-credit expires on credit consumption; protect and sprint expire on reset unless a stop is supplied", "protect defaults to --reserve-per-day 0.10"},
			Examples: [][]string{{"agentctl", "route", "override", "list"}}, Related: []string{"route resolve", "route status"},
		},
		"route explain": {
			Name: "route explain", Summary: "Rank reviewed host and model aliases for a short selector.", Usage: "agentctl route explain [--] <selector...>",
			SideEffectClass: output.ReadOnly, Defaults: []string{"never launches, dispatches, or verifies a runtime"}, Examples: [][]string{{"agentctl", "route", "explain", "--", "studio", "omp"}}, Related: []string{"route resolve", "dispatch"},
		},
		"supervisor":    {Name: "supervisor", Summary: "Run, inspect, or plan the host-local callback supervisor.", Usage: "agentctl supervisor run|status|plan ...", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"Unix socket only", "status includes startup PID, version, and executable digest", "one service process per state directory; socket cleanup is identity-bound", "status requests time out after five seconds", "reprobes release journal locks during adapter I/O and back off failed revisions", "new service installation remains explicit", "default-on journal retention runs every five minutes after recovery and delivery, committing bounded batches for up to ten seconds and resuming after fifteen seconds while candidates remain; each delete commit rechecks only its target's protections, so unrelated writers do not defer it; host-local journal.retention controls enabled and days; deferrals remain in last_maintenance_error"}, Examples: [][]string{{"agentctl", "supervisor", "status"}}, Related: []string{"subscribe", "bootstrap"}},
		"update":        {Name: "update", Summary: "Inspect or control invocation-triggered agentctl release updates.", Usage: "agentctl update status|now|policy auto|notify|off", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"status separates observed binary from installer records and exposes allowlisted failure stage, exit code, and rollback outcome", "auto policy", "first work-creating invocation per UTC day starts a detached short-lived worker", "read-only commands never trigger automatic maintenance", "managed packaged installations only", "status is read-only", "a non-release version such as a git-describe build reports update_check skipped_dev_build and omits a cached latest_version", "now forces a fresh release check, reconciles installed version state, and is a no-op when current", "a rate-limited release API falls back to the public same-origin latest-release redirect", "notify emits one daily update warning on eligible invocations", "off performs no release check"}, Examples: [][]string{{"agentctl", "update", "status"}, {"agentctl", "update", "policy", "notify"}, {"agentctl", "update", "now"}}, Related: []string{"bootstrap", "doctor"}},
		"config":        {Name: "config", Summary: "Manage executable provenance expectations, advisory agent preferences, optional authority, and explicit local or Git-backed configuration.", Usage: "agentctl config set-profile|show|validate|doctor [--live]|bundle|source ...", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"set-profile --environment configures Codex Cloud; executable-only replacements preserve the configured cloud environment", "config doctor --live asks installed Codex, Cursor and Devin CLIs whether each preferred model and effort is offered now, without sending a prompt; other harnesses report unverified, and an unavailable entry exits with dependency_unavailable and the report in error.details", "doctor --live adds cloud_auth: each configured claude-cloud/codex-cloud/cursor-cloud adapter and cloud pool candidate is ok, expiring_soon (<7 days), auth_required or unverified, with its launcher-scoped refresh_command and guardrail; one probe per distinct launcher; status degraded exits 0 with cloud_auth_account_required, cloud_auth_expiring_soon or cloud_auth_unverified warnings; unavailable (a pool with every candidate auth_required, or a signed-out standalone adapter with no healthy pool) exits 6 with diagnostic_code cloud_auth_unavailable; plain doctor starts no cloud probe", "agent preferences are advisory", "no implicit unauthenticated Multica profile", "Git sources are explicit and fast-forward only", "native run argv remains caller-authoritative"}, Examples: [][]string{{"agentctl", "config", "show"}, {"agentctl", "config", "set-profile", "--name", "cloud", "--environment", "env-id"}, {"agentctl", "config", "doctor", "--live"}, {"agentctl", "config", "source", "status"}, {"agentctl", "--config-bundle", "/local/config-bundle.json", "config", "bundle", "plan"}}, Related: []string{"config source", "doctor", "promote"}},
		"config source": {Name: "config source", Summary: "Materialize a reviewed Git config bundle into the owner-only live config.", Usage: "agentctl config source init --remote URL [--ref main] [--bundle config-bundle.json] [--checkout path] [--plan] | status | update [--plan] | restore [--plan]", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"status and --plan perform no fetch", "first init may add missing fields but never replace existing values", "update fetches noninteractively and accepts fast-forwards only", "restore repairs only the live config from the pinned clean checkout", "journal and bootstrap are host-local: preserved and excluded from drift; update or restore migrates legacy state", "dirty checkouts and unreviewed history fail closed", "Git and SSH own credentials"}, Examples: [][]string{{"agentctl", "config", "source", "init", "--remote", "git@github.com:owner/agentctl-config.git", "--plan"}, {"agentctl", "config", "source", "update"}, {"agentctl", "config", "source", "status"}}, Related: []string{"config", "doctor"}},
		"skills":        {Name: "skills", Summary: "Fetch a config-selected Skill Hub pack, reconcile clean managed copies, and preserve local drift for review.", Usage: "agentctl skills plan|status|doctor|update|reconcile|prune|diff|restore|propose|source rebind ...", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"plan, status, doctor, update --plan, diff, restore plan, propose plan, prune --plan, and skills source rebind --plan are read-only", "Skill Hub updates are fast-forward only", "a remote or ref conflict names its reason; skills source rebind --plan then --apply --expected-digest changes only the remote after the pinned commit is an ancestor of the configured ref; a fork that contains the commit also passes; retrying that applied digest is already_bound and does not fetch", "auto-clean replaces only unchanged marker-owned copies", "the optional manifest retired list names skills that must not stay installed; skills prune --plan lists installed copies of retired or no longer selected names as clean, drifted, or unmarked and returns a digest", "skills prune --apply --expected-digest moves only clean copies to the skill backup directory and writes a receipt; it never deletes, a digest mismatch refuses, and retrying an applied digest is already_applied", "auto-clean prunes only clean copies of explicitly retired names", "drift and unmanaged collisions are preserved", "skills doctor reports a drifted Skill Hub checkout as hub_drift beside the per-skill table; mutating commands refuse it", "every skill update records its outcome in skill-update-last.json, shown by update status and skills doctor", "agentctl-portable is bootstrap-owned and reserved", "publishing a proposal is always separate"}, Examples: [][]string{{"agentctl", "skills", "update", "--plan"}, {"agentctl", "skills", "update"}, {"agentctl", "skills", "source", "rebind", "--plan"}, {"agentctl", "skills", "prune", "--plan"}, {"agentctl", "skills", "diff", "example-skill"}, {"agentctl", "skills", "propose", "example-skill"}}, Related: []string{"config source", "bootstrap update", "update", "doctor"}},
		"data":          {Name: "data", Summary: "Inventory local journal data, explicitly plan retention cleanup, and compact the journal file.", Usage: "agentctl data inventory | agentctl data cleanup --before timestamp [--include-unreconciled] [--limit n] --plan | --apply --plan-digest digest | agentctl data compact --dry-run | --apply [--attempts n]", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"inventory and cleanup planning are read-only and release the journal between bounded pages; zero busy budget preserves the data contention allowance with cancellable short lock polls", "the running supervisor retains acknowledged, terminal, lineage-free records for 14 days by default; journal.retention.enabled=false disables it", "cleanup apply requires the reviewed plan digest; plans select eight executions by default (--limit 1 through 512) and 128 events each; has_more requires a fresh plan", "terminal results nobody collected are protected from cleanup; pre_tracking_unreconciled counts older unstamped terminals still eligible manually", "past the cutoff, request keys become refusal tombstones and source bindings are removed with the execution, automatically and manually; ANX links and unexpired paused subscriptions protect cleanup", "manual cleanup keeps compact request-key refusal tombstones: identical retries return non-retryable conflict, diagnostic_code execution_replay_expired; plans report replay_tombstones"}, Examples: [][]string{{"agentctl", "data", "inventory"}, {"agentctl", "data", "cleanup", "--before", "2026-07-01T00:00:00Z", "--plan"}}, Related: []string{"data cleanup", "data compact", "result"}},
		"data compact":  {Name: "data compact", Summary: "Rewrite the journal file in place into a dense copy that preserves its bbolt transaction ID.", Usage: "agentctl data compact --dry-run | agentctl data compact --apply [--attempts n] [--work-dir dir] [--lock-wait duration]", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"exactly one of --dry-run or --apply", "two-phase: clone the journal under the shared lock, compact and verify the clone with no lock held, then write back under the exclusive lock only if no transaction committed in between", "the bbolt transaction ID and the journal inode are preserved; clients waiting for the lock read the compacted journal", "verification runs bbolt check and compares every bucket, sequence, key and value before anything is written; the write-back is re-read and compared by SHA-256", "a commit during the offline phase refuses apply with retryable conflict journal_changed_during_compaction and leaves the journal unchanged; --attempts repeats the cycle (1 through 20)", "--dry-run writes only temporary work files and removes them; the journal is never locked exclusively", "--work-dir defaults to <journal>.compact and must be on the journal's copy-on-write filesystem; journals over 256 MiB are refused when the filesystem cannot clone", "the write-back holds the exclusive lock for seconds per GiB on a fragmented copy-on-write journal (reported as exclusive_lock_ms); run --apply in a quiet window, for example with the supervisor stopped", "apply keeps the pre-compaction backup in the work dir and reports backup_path; delete it after verifying", "--lock-wait bounds each lock wait (default 15s, 100ms through 5m)", "compaction is never automatic"}, Examples: [][]string{{"agentctl", "data", "compact", "--dry-run"}, {"agentctl", "data", "compact", "--apply", "--attempts", "20"}}, Related: []string{"data", "data cleanup"}},
		"data cleanup":  {Name: "data cleanup", Summary: "Plan or remove eligible diagnostic files and terminal execution graphs before a cutoff.", Usage: "agentctl data cleanup --before RFC3339 [--include-unreconciled] [--limit n] --plan | agentctl data cleanup --before RFC3339 [--include-unreconciled] [--limit n] --apply --plan-digest sha256:...", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"no deletion without --apply and a matching reviewed plan digest", "nonterminal and referenced graphs are protected", "terminal executions whose result was never collected are protected with reason result_unreconciled", "terminals that predate acknowledgement tracking on that journal stay eligible", "--include-unreconciled is the explicit opt-out and changes the plan digest", "protected_unreconciled counts the results retained only because nobody collected them", "a bulk_reconciled stamp is collection for this purpose and makes the execution eligible for deletion", "cleanup plans include diagnostic sibling filename, bytes and SHA-256 plus diagnostic_files and diagnostic_bytes totals in the digest; apply removes files before deleting their journal records; a removal error preserves records", "all lineage-linked records are retained; each delete commit rechecks its target's records and every record that names it inside the same write transaction, so unrelated concurrent writes do not invalidate apply", "--limit selects up to that many executions per plan (default 8, maximum 512); the digest binds the selection, so apply repeats --limit", "apply can stop after committed progress; errors report cleanup_progress; re-plan before retrying", "planning pages are read-only and release the file lock; no whole-history transaction", "physical journal compaction is not automatic; data compact reclaims file space"}, Examples: [][]string{{"agentctl", "data", "cleanup", "--before", "2026-07-01T00:00:00Z", "--plan"}, {"agentctl", "data", "cleanup", "--before", "2026-07-01T00:00:00Z", "--apply", "--plan-digest", "sha256:..."}, {"agentctl", "data", "cleanup", "--before", "2026-07-01T00:00:00Z", "--include-unreconciled", "--plan"}}, Related: []string{"data", "result"}},
		"knowledge":     {Name: "knowledge", Summary: "Validate, synchronize, compile, or verify deterministic knowledge bundles.", Usage: "agentctl knowledge validate|sync|compile|verify ...", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"validation and sync planning do not fetch Git", "credentials and harness state are forbidden"}, Examples: [][]string{{"agentctl", "knowledge", "validate", "--source", "source.json"}}, Related: []string{"context"}},
		"context":       {Name: "context", Summary: "Select deterministic task context from a verified bundle.", Usage: "agentctl context --bundle path --repository path --task-kind kind --query query [--render path]", SideEffectClass: output.LocalOperationalWrite, Defaults: []string{"read-only unless --render is supplied"}, Examples: [][]string{{"agentctl", "context", "--bundle", "/bundle", "--query", "deployment"}}, Related: []string{"knowledge"}},
		"attach":        {Name: "attach", Summary: "Resolve a portable URI through reviewed local bindings.", Usage: "agentctl attach <portable-uri>", SideEffectClass: output.ReadOnly, Defaults: []string{"foreign hosts fail closed", "authority state is never guessed"}, Related: []string{"status"}},
		"cancel":        {Name: "cancel", Summary: "Request cancellation for native execs or thin-forward Multica-authority execs to issue cancel-task.", Usage: "agentctl cancel <execution-id> [--timeout duration | --orphan-if-gone]", SideEffectClass: output.ExternalSideEffect, Defaults: []string{"a running native exec is cancelled by its owning agentctl process through an owner-only spool, including a detached owner or one in another terminal; the owner stops the child and commits the one terminal outcome, and this command waits up to --timeout (default 1m) for it", "cancelling an already cancelled native exec succeeds without another request; another terminal state, including a completion that won the race, returns invalid_state", "timeout exit 9 reports cancel_owner_not_ready (still in admission, nothing requested, retry), cancel_unclaimed (request withdrawn, retry) or cancel_pending (owner is stopping the child, await it); an owner with no spool, a stale lease, or that exited returns next_actions to --orphan-if-gone", "a pending automatic OpenCode retry can be stopped locally; after admission cancel follows the active successor", "Multica-authority execs forward to issue cancel-task using bound issue+task", "Multica success means the cancel request was accepted, not that the remote run has already stopped", "never guesses from a PID", "--orphan-if-gone skips native cancellation and repairs one native execution only after kernel proof that its recorded launch PID is gone, with no active runner lease; live, foreign-host, missing-launch and unproven cases refuse without writing", "orphan repair records orphaned/owner_lost with process identity evidence; repeating it on a terminal native execution is idempotent"}, Related: []string{"status", "capabilities", "await"}},
		"continue": {Name: "continue", Summary: "Send a native follow-up or an explicit carry-forward round to a delegated execution.", Usage: "agentctl continue <execution-id> --request-key key (--prompt-file path|--prompt-stdin) [--mode native|carry_forward] [--plan] [--detach] [--wait [--content] [--require-result-source source] [--min-result-bytes n]] [--timeout duration] [--label name ...]", SideEffectClass: output.ExternalSideEffect,
			Defaults: []string{"cloud follow-ups never append a handoff footer. codex-cloud blocks until the turn ends. Prefer --detach then agentctl await <id> --content. On claude-cloud, --wait returns a submission receipt (collection=async_cloud_session) with warning claude_cloud_async_submission. Check remote progress with agentctl await <id> --watch-remote --until done", "a codex-cloud, claude-cloud or cursor-cloud follow-up (never --plan) first checks the frozen launcher's cloud login: signed out exits 7 with codex_cloud_auth_required, claude_cloud_auth_required or cursor_cloud_auth_required, refresh_command and guardrail, and nothing is journaled", "native parent exit may automatically request one child-collection turn; delegation.child_exit_auto_continue defaults true; no recursive continuation or cancelled/timed-out parent resume", "only delegate-launched executions and their follow-up turns qualify; expert run executions lack the recorded launch plan and return continue_launch_plan_missing",
				"the follow-up is a new execution with its own result; it supersedes the execution it continues",
				"eligible native OpenCode runs admit up to three structured 429 retries with at most one hour of backoff per retry, park when unable to schedule a retry, and request one final answer after an empty stopped turn; profiles can disable either via delegation.opencode_rate_limit_retry or delegation.opencode_final_answer_followup",
				"a parked OpenCode 429 preserves the provider retry window in rate_limit.next_retry_at when known; continue --plan can inspect recovery, and continue refuses to launch before that time; the automatic recovery claim covers provider queueing and prelaunch",
				"mode defaults to native: the native CLI resumes its own session and agentctl stores no transcript",
				"--mode carry_forward explicitly starts a fresh session with a versioned JSON prompt containing the prior stored answer and new instruction; available for any eligible delegated native harness",
				"continuation reports mode, native_session_reused, and carry-forward result source/digest/bytes; carry-forward is never native resume",
				"carry-forward requires completed integrity-verified work, a nonempty complete stored answer of at most 64 KiB, and a composed prompt of at most 8 MiB; missing answer exits 3, oversized input exits 2, truncated/unverified answer exits 8; no acknowledgement or silent truncation",
				"carry-forward retains no original task or conversation; supply any additional task context in the new prompt; composed prompt bytes are never journaled",
				"Devin uses ACP session/load only when initialize advertises loadSession; absent support fails precisely without creating a new session; print mode cannot continue",
				"launches the frozen recipe of the original delegate (same harness, model, settings, and permissions) in the original working directory",
				"native mode can recover a verified failed or parked delegated turn with a recorded session and verified failed-turn persistence route; cancelled/orphaned turns remain ineligible; carry_forward still requires completed work",
				"after codex-cloud stream_disconnected or cloud_turn_incomplete, continue with a new key only with a verified thread receipt and after remote work finishes. cloud_turn_active means wait and retry from the prior execution with a new key",
				"eligible delegated Codex/ZCode/OpenCode transport or capacity failures with a known checkpoint park as attention/blocked (paused_network or paused_capacity) after child exit; same-key replay never relaunches; supply a new-key recovery instruction that reconciles prior tool effects",
				"OpenCode native continuation requires recorded and current CLI versions on the 2.2.6/2.3.2 allowlist; execution checks session existence via a bounded native export with discarded output (plans do not); run --session uses only the recorded id; a background turn can finish after client loss, so ask recovery to inspect history and return its prior final answer if complete; await does not reconnect; process-interruption steering is unavailable",
				"ZCode native continuation is verified for CLI 0.17.0 coding sessions only; disposable read_only session storage cannot be resumed; interrupted-process steering stays unavailable",
				"continue on a recovered OpenCode logical ID uses its final automatic turn as the source; other older turns report the latest execution to use",
				"one follow-up runs at a time per session; a concurrent attempt is refused without launching and does not use up its request key",
				"result shape: schemas/continue-result.schema.json",
				"--request-key makes a retry of the same prompt and mode recover the same turn instead of sending it twice; FAILED/CANCELLED replay reports replayed=true and a deliberate new-key retry action, including in --plan and --wait errors",
				"a missing --request-key or prompt source is named in the error with an example key derived from the execution id; the example is not a default",
				"labels default to the continued execution's labels",
				"native mode refuses harnesses with no verified resume route or recorded session id; carry-forward requires an explicit mode choice and never silently replaces a failed native resume",
				"use steer, not continue, to redirect an execution that is still running",
				"claude-cloud appends a one-line reminder to push Agentctl-Run and Agentctl-Status (done or blocked) trailers unless the original handoff_contract was none. A new --plan shows native.handoff_reminder. Watch new pushes with await <follow-up-id> --watch-remote [--cwd <path>]",
				"local --plan is read-only and shows the native argv with the session id redacted", "--detach uses the existing detached native owner and cannot combine with --wait; remote-forwarded continuation always detaches on the original SSH host and records a local successor; the remote host enforces continuation eligibility"},
			Examples: [][]string{{"agentctl", "continue", "exec-...", "--request-key", "review-01-round-2", "--prompt-file", "feedback.md", "--plan"}, {"agentctl", "continue", "exec-...", "--request-key", "review-01-round-2", "--prompt-file", "feedback.md", "--wait", "--content"}},
			Related:  []string{"delegate", "steer", "result", "await"}},
		"steer": {Name: "steer", Summary: "Send a new instruction to a running native execution through the agentctl process that owns it.", Usage: "agentctl steer <execution-id> (--prompt-file path|--prompt-stdin) [--allow-interrupt] [--idempotency-key key] [--timeout duration] [--plan]", SideEffectClass: output.ExternalSideEffect,
			Defaults: []string{"the route is fixed when the execution launches and is reported by --plan and by status capabilities",
				"live_input: the message is written to the native input stream and the agent takes it at its next turn boundary; the execution's final answer is the answer to the last message",
				"interrupt_resume: the native process is stopped and the same native session is resumed with the message; the in-flight turn is discarded, so --allow-interrupt is required; the refusal carries the same argv plus --allow-interrupt and the discard warning, and says when --prompt-stdin bytes were consumed and must be supplied again (stdin_from unknown); a --prompt-file source keeps its file argument",
				"interrupt_resume waits for the native session id; a failed resume fails the execution",
				"interrupt_resume can lose what the agent learned inside the interrupted turn (Codex keeps only the conversation up to the launch prompt); restate anything it must keep in the message",
				"status delivered means the native session itself took the message: it acknowledged it (live_input) or was resumed with it (interrupt_resume); it is not proof the agent acted on it",
				"status queued (live_input only) means the owner accepted the message for the native input stream and the session had not taken it before --timeout; it is not withdrawn, and a later steer_delivered or steer_rejected event settles it",
				"a queued message the session never takes is rejected as steer_unacknowledged when the execution ends",
				"result shape: schemas/steer-result.schema.json",
				"the journal records the message digest and size, never its text",
				"a request the owner did not take before --timeout (default 60s) is withdrawn and reported as not delivered",
				"--idempotency-key with the same message returns the recorded outcome instead of delivering twice; for a queued request it waits for the acknowledgement",
				"terminal, Multica-authority, and route-less executions are rejected without side effects; use continue for a finished execution",
				"--plan is read-only"},
			Examples: [][]string{{"agentctl", "steer", "exec-...", "--prompt-file", "steer.md", "--plan"}, {"agentctl", "steer", "exec-...", "--prompt-file", "steer.md"}, {"agentctl", "steer", "exec-...", "--prompt-file", "steer.md", "--allow-interrupt"}},
			Related:  []string{"status", "capabilities", "await", "delegate", "continue"}},
		"id": {Name: "id", Summary: "Generate or inspect typed six-word identifiers.", Usage: "agentctl id generate <type> | agentctl id inspect <id>", SideEffectClass: output.ReadOnly, Defaults: []string{"full typed IDs are mutation targets"}, Examples: [][]string{{"agentctl", "id", "generate", "exec"}}},
		"anx": {
			Name: "anx", Summary: "Inspect, recover or flush best-effort ANX run-link registrations for labeled executions.", Usage: "agentctl anx status|flush|requeue-dead [--dry-run]",
			SideEffectClass: output.LocalOperationalWrite, Defaults: []string{
				"runs carrying an anx.card.<slug> label register with Agent Nexus automatically; registration never blocks or fails a run",
				"status is read-only and reports the effective mode, pending spool entries, and dead letters with reasons",
				"flush retries pending deliveries through the configured anx CLI with backoff, then cleans expired dead letters",
				"explicit base_url overrides all workspace aliases; otherwise a saved run alias wins over host workspace_alias, then anx config workspaces resolves the run cwd; no-cwd runs use the configured ANX default; resolved aliases persist for retries",
				"workspace aliases match ^[a-z0-9][a-z0-9_-]{0,127}$, the same grammar anx accepts",
				"each delivery passes --as from the registration adapter (claude-code maps to claude), independent of worker environment",
				"requeue-dead is local-only; --dry-run reads without writes or ANX calls; apply preserves payload, sequence and request-key hash, resets attempts/backoff and fills free pending capacity without evictions; flush separately",
				"deliveries register principal-private sessions and participation by native fingerprint and sequence, then post card messages with stable events.create request keys",
				"terminal registrations read outcomes through the journal's read-only accessor and never acknowledge collection",
				"the spool lives under <state dir>/anx-run-links and is bounded; overflow dead-letters the oldest entries",
			},
			Examples: [][]string{{"agentctl", "anx", "status"}, {"agentctl", "anx", "flush"}}, Related: []string{"run", "delegate", "config"},
		},
		"anx requeue-dead": {
			Name: "anx requeue-dead", Summary: "Requeue retained ANX dead letters locally without sending.", Usage: "agentctl anx requeue-dead [--dry-run]", SideEffectClass: output.LocalOperationalWrite,
			Defaults: []string{"--dry-run reads without files, locks, subprocesses or ANX calls", "apply preserves registration, sequence and request-key hash; resets attempts and backoff", "fills free pending capacity without evictions; pending and acknowledged phases are skipped", "repeat after an explicit anx flush if deferred_capacity is nonzero", "local errors exit 70; invalid arguments exit 2; repeating after partial progress is safe"},
			Examples: [][]string{{"agentctl", "anx", "requeue-dead", "--dry-run"}, {"agentctl", "anx", "requeue-dead"}}, Related: []string{"anx"},
		},
		"portable": {
			Name: "portable", Summary: "Read an on-demand section of the portable agentctl skill.", Usage: "agentctl help portable [<topic>]", SideEffectClass: output.ReadOnly,
			Defaults: []string{"without a topic, lists the embedded reference topics", "with a topic, prints the Markdown; --json returns it in result.body", "references are embedded in this binary and match its version; they are not installed into harness skill roots", "the topic's own agentctl help entry wins if they differ"},
			Examples: [][]string{{"agentctl", "help", "portable"}, {"agentctl", "help", "portable", "structured-delegation"}}, Related: []string{"delegate", "bootstrap update"},
		},
		"schema":  {Name: "schema", Summary: "List normative JSON schema files or show one by name.", Usage: "agentctl schema [list] | agentctl schema <name>", SideEffectClass: output.ReadOnly, Defaults: []string{"an unknown name returns not_found with the available names and a list action", "delegate-request also points to agentctl help delegate"}, Examples: [][]string{{"agentctl", "schema", "list"}, {"agentctl", "schema", "delegate-request"}}},
		"version": {Name: "version", Summary: "Print the agentctl version.", Usage: "agentctl version", SideEffectClass: output.ReadOnly, Examples: [][]string{{"agentctl", "version"}}},
		"examples": {
			Name: "examples", Summary: "Show the core delegate, await, and result loop as runnable argv.", Usage: "agentctl examples", SideEffectClass: output.ReadOnly,
			Examples: [][]string{
				{"agentctl", "orient"},
				{"agentctl", "delegate", "--request-json", `{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}`, "--prompt-file", "task.md", "--plan"},
				{"agentctl", "delegate", "--request-json", `{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}`, "--prompt-file", "task.md", "--detach"},
				{"agentctl", "await", "exec-...", "--timeout", "30m"},
				{"agentctl", "result", "exec-...", "--content"},
				{"agentctl", "continue", "exec-...", "--request-key", "review-01-round-2", "--prompt-file", "feedback.md", "--wait", "--content"},
				{"agentctl", "inbox"},
			},
			Related: []string{"delegate", "await", "result"},
		},
	}
}

// topicHelpLimit bounds the plain-text topic help ladder.
const topicHelpLimit = 1500

const rootHelp = `agentctl - start, track, and collect agent work

Usage: agentctl <command> [flags]    Help: agentctl help <command>

Core loop:
  orient     Snapshot of this worktree, authorities, and executions
  route      Choose a pool, account, or host: route resolve --work coding
  delegate   Start an agent from a request and a prompt
  await      Wait for one execution to finish or need attention
  result     Read a finished execution's answer: result <id> --content
  status     Read one execution
  doctor     Check that agents can launch and return results
  continue   Send a follow-up turn to a finished execution
  cancel     Stop a running execution
  inbox      Executions that need collection or a decision

More work:  steer await-any fanout dispatch promote run attach
Inspect:    recent children events workspace identity capabilities
Manage:     config skills bootstrap update supervisor subscribe admission
            reconcile data anx
Reference:  examples schema portable knowledge context id version

Example:
  agentctl delegate --request-json '{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}' --prompt-file task.md --detach
  agentctl await <id> --content

Global flags:
  --output json|text     Result format (default json; --json is an alias)
  --explain              Print the full error document instead of one line
  --profile, --config, --config-bundle, --context-file, --journal
  --journal-busy-budget  How long to retry a locked journal

Results go to stdout. Errors go to stderr as one JSON line whose "next" is the
command to run. Everything as JSON: agentctl help --all --json
`

const delegateHelp = `delegate - start an agent from a request and a prompt

Usage: agentctl delegate (--request-json JSON | --request-file PATH)
                         (--prompt-file PATH | --prompt-stdin) [flags]

Minimal request (family, model, or pool; optional settings go in
selector.settings):
  {"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}

Example:
  agentctl delegate --request-file request.json --prompt-file task.md --wait --content

Flags:
  --work NAME          Work type
  --state NAME         Placement (default code_only)
  --keep-local REASON  Bypass host load, record reason
  --cwd PATH           Working directory containing prompt files
  --plan               Preview launch
  --detach             Return ID for await
  --wait               Wait for outcome
  --content            With --wait, print only the answer
  --timeout DURATION   Execution limit (OpenCode reviews default to 15m)
  --label NAME         Repeatable search label
                       For explicit OpenCode models, review or *-review enables
                       private diagnostics and one same-model unknown-failure retry
  --authority auto|native|multica
  --anx-card card:SLUG
  --require-result-source SOURCE, --min-result-bytes N   With --wait

Same request_key and inputs recover the original work. New key starts new work.

Pools, permissions, providers, cloud, and SSH:
  agentctl help portable structured-delegation
Request schema: agentctl schema delegate-request
`

// helpAliases maps spellings and subcommands to the topic that documents them.
var helpAliases = map[string]string{
	"ps": "recent", "agents": "delegate",
	"list":    "recent",
	"request": "delegate", "request file": "delegate", "request-file": "delegate", "request-json": "delegate", "delegate request": "delegate",
	"selector": "delegate", "settings": "delegate",
	"bootstrap status": "bootstrap", "route override set": "route override", "route override list": "route override", "route override clear": "route override",
	"subscribe create": "subscribe", "subscribe list": "subscribe", "subscribe show": "subscribe", "subscribe cancel": "subscribe",
	"supervisor run": "supervisor", "supervisor status": "supervisor", "supervisor plan": "supervisor",
	"update status": "update", "update now": "update", "update policy": "update",
	"config set-profile": "config", "config show": "config", "config validate": "config", "config doctor": "config", "config bundle": "config", "config bundle validate": "config", "config bundle show": "config", "config bundle plan": "config", "config source init": "config source", "config source status": "config source", "config source update": "config source", "config source restore": "config source", "skills plan": "skills", "skills status": "skills", "skills doctor": "skills", "skills update": "skills", "skills reconcile": "skills", "skills prune": "skills", "skills diff": "skills", "skills restore": "skills", "skills propose": "skills", "skills source rebind": "skills",
	"data inventory":     "data",
	"knowledge validate": "knowledge", "knowledge sync": "knowledge", "knowledge compile": "knowledge", "knowledge verify": "knowledge",
}

// lookupHelp resolves the longest documented prefix, so a positional id or
// extra word after the command does not hide the command's help.
func lookupHelp(words []string) (commandHelp, bool) {
	topics := helpTopics()
	for n := len(words); n >= 1; n-- {
		candidate := strings.ToLower(strings.Join(words[:n], " "))
		if canonical, ok := helpAliases[candidate]; ok {
			candidate = canonical
		}
		if item, ok := topics[candidate]; ok {
			return item, true
		}
	}
	return commandHelp{}, false
}

// helpCommandFor names help that exists for the invoked command words.
func helpCommandFor(args []string) string {
	words := make([]string, 0, len(args))
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			break
		}
		words = append(words, arg)
	}
	if item, ok := lookupHelp(words); ok {
		return "agentctl help " + item.Name
	}
	return "agentctl help"
}

// help prints plain text. JSON is available only when explicitly requested for
// one topic, or for the whole catalog behind --all.
func (a *app) help(renderer output.Renderer, c common, args []string) int {
	all := false
	words := []string{}
	for _, arg := range args {
		switch {
		case arg == "--all":
			all = true
		case arg == "--help" || arg == "-h":
		case strings.HasPrefix(arg, "-"):
			return a.fail(renderer, unexpectedArgument("help", arg))
		default:
			words = append(words, strings.Fields(strings.ToLower(arg))...)
		}
	}
	if all {
		return a.helpAll(renderer, c)
	}
	if len(words) == 0 || words[0] == "help" {
		return a.writeHelp(renderer, rootHelp)
	}
	if words[0] == "portable" {
		return a.helpPortable(renderer, c, words[1:])
	}
	item, ok := lookupHelp(words)
	if !ok {
		problem := output.NewError(output.CodeNotFound, "help topic not found", false).WithDetail("topic", strings.Join(words, " "))
		action := output.NextAction{Label: "List commands", Argv: []string{"agentctl", "help"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}
		if suggestion, ok := suggestCommand(words[0]); ok {
			problem.WithDetail("suggestion", suggestion)
			action.Label, action.Argv = "Show help for the closest command", append(action.Argv, suggestion)
		}
		return a.fail(renderer, problem.WithActions(action))
	}
	if c.jsonRequested {
		_ = renderer.Success(output.Success{Result: item})
		return 0
	}
	return a.writeHelp(renderer, topicHelpText(item))
}

func (a *app) writeHelp(renderer output.Renderer, text string) int {
	if _, err := io.WriteString(renderer.Writer, text); err != nil {
		return a.fail(renderer, output.Wrap(output.CodeInternal, "write output", false, err))
	}
	return 0
}

// topicHelpText renders usage, one example, and the notes that fit
// topicHelpLimit. The footer names the JSON form when notes were left out.
func topicHelpText(item commandHelp) string {
	if item.Text != "" {
		return item.Text
	}
	var head, notes, tail strings.Builder
	fmt.Fprintf(&head, "%s - %s\n\nUsage: %s\n", item.Name, item.Summary, strings.TrimPrefix(item.Usage, "usage: "))
	if item.Name == "examples" {
		tail.WriteString("\nExamples:\n")
		for _, argv := range item.Examples {
			fmt.Fprintf(&tail, "  %s\n", output.ShellCommand(argv))
		}
	} else if len(item.Examples) != 0 {
		fmt.Fprintf(&tail, "\nExample:\n  %s\n", output.ShellCommand(item.Examples[0]))
	}
	if len(item.Related) != 0 {
		fmt.Fprintf(&tail, "\nSee also: %s\n", strings.Join(item.Related, ", "))
	}
	more := fmt.Sprintf("All notes: agentctl help %s --json\n", item.Name)
	budget := topicHelpLimit - head.Len() - tail.Len() - len(more) - len("\nNotes:\n")
	omitted := false
	for _, note := range item.Defaults {
		line := "  - " + note + "\n"
		if notes.Len()+len(line) > budget {
			omitted = true
			continue
		}
		notes.WriteString(line)
	}
	text := head.String()
	if notes.Len() != 0 {
		text += "\nNotes:\n" + notes.String()
	}
	text += tail.String()
	if omitted {
		text += more
	}
	return text
}

func (a *app) helpAll(renderer output.Renderer, c common) int {
	topics := helpTopics()
	names := make([]string, 0, len(topics))
	for name := range topics {
		names = append(names, name)
	}
	sort.Strings(names)
	if !c.jsonRequested {
		var text strings.Builder
		for _, name := range names {
			fmt.Fprintf(&text, "%s - %s\n", name, topics[name].Summary)
		}
		return a.writeHelp(renderer, text.String())
	}
	commands := make([]commandHelp, 0, len(names))
	for _, name := range names {
		commands = append(commands, topics[name])
	}
	result := map[string]any{"name": "agentctl", "version": version, "commands": commands, "global_flags": []string{"--output json|text (default json; --json is an alias for --output json)", "--profile <name>", "--context-file <path>", "--explain (full error document on stderr)", "--config <path>", "--config-bundle <explicit-local-path>", "--journal <path>", "--journal-busy-budget <duration> (default 120s for run, delegate, dispatch, continue, await, await-any, result, reconcile, and steer; 0 restores two attempts; env AGENTCTL_JOURNAL_BUSY_BUDGET)"}}
	_ = renderer.Success(output.Success{Result: result})
	return 0
}

// helpPortable serves one embedded portable skill reference.  The always-loaded
// SKILL.md is an index; these sections are read only when a task needs them.
func (a *app) helpPortable(renderer output.Renderer, c common, words []string) int {
	references, err := portableasset.References()
	if err != nil {
		return a.fail(renderer, output.Wrap(output.CodeInternal, "load embedded portable skill references", false, err))
	}
	if len(words) == 0 {
		item := helpTopics()["portable"]
		if c.jsonRequested {
			topics := make([]map[string]any, 0, len(references))
			for _, reference := range references {
				topics = append(topics, map[string]any{"topic": reference.Topic, "bytes": len(reference.Bytes), "digest": reference.Digest})
			}
			_ = renderer.Success(output.Success{Result: map[string]any{"name": item.Name, "summary": item.Summary, "usage": item.Usage, "defaults": item.Defaults, "references": topics}})
			return 0
		}
		var text strings.Builder
		fmt.Fprintf(&text, "%s - %s\n\nUsage: %s\n\nTopics:\n", item.Name, item.Summary, item.Usage)
		for _, reference := range references {
			fmt.Fprintf(&text, "  %-24s %d bytes\n", reference.Topic, len(reference.Bytes))
		}
		return a.writeHelp(renderer, text.String())
	}
	topic := strings.TrimSuffix(strings.Join(words, "-"), ".md")
	reference, ok, err := portableasset.LookupReference(topic)
	if err != nil {
		return a.fail(renderer, output.Wrap(output.CodeInternal, "load embedded portable skill reference", false, err))
	}
	if !ok {
		available := make([]string, 0, len(references))
		for _, reference := range references {
			available = append(available, reference.Topic)
		}
		action := output.NextAction{Label: "List portable skill references", Argv: []string{"agentctl", "help", "portable"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}
		if suggestion, ok := closestName(topic, available); ok {
			action.Label, action.Argv = "Read the closest reference", append(action.Argv, suggestion)
		}
		return a.fail(renderer, output.NewError(output.CodeNotFound, "portable skill reference not found", false).WithDetail("topic", topic).WithDetail("available", available).WithActions(action))
	}
	if c.jsonRequested {
		_ = renderer.Success(output.Success{Result: map[string]any{"topic": reference.Topic, "bytes": len(reference.Bytes), "digest": reference.Digest, "body": string(reference.Bytes)}})
		return 0
	}
	return a.writeHelp(renderer, string(reference.Bytes))
}

// fileCommands change files outside the journal, so a failure cannot rule out a
// partial write unless its code or a read-only word does.
var fileCommands = flagSet("anx", "bootstrap", "config", "context", "data", "knowledge", "route", "skills", "supervisor", "update")

var readOnlyWords = flagSet("--dry-run", "--plan", "diff", "doctor", "explain", "inventory", "list", "plan", "resolve", "show", "status", "validate", "verify")

func mayWriteFiles(args []string, code output.Code) bool {
	if len(args) < 2 || !fileCommands[args[0]] {
		return false
	}
	switch code {
	case output.CodeUsage, output.CodeUnsupportedSchema, output.CodeNotFound, output.CodeCapabilityUnavailable, output.CodeAuthenticationRequired, output.CodeAuthorizationDenied:
		return false
	}
	subcommand := true
	for _, arg := range args[1:] {
		flag := strings.HasPrefix(arg, "-")
		subcommand = subcommand && !flag
		if readOnlyWords[arg] && (flag || subcommand) {
			return false
		}
	}
	return true
}
