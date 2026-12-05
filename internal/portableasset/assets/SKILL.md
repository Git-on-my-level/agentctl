---
name: agentctl-portable
description: Route, launch, observe, retrieve, subscribe to, or promote native and Multica work through agentctl without replacing the underlying authority.
---

# agentctl portable

Use `agentctl` for deterministic routing, normalized execution state, durable
callbacks, explicit Multica promotion, and selected shared context. Native CLIs
still own prompts, sessions, models, tools, and correctness. Multica still owns
durable issues, runs, assignment, and review.

For optional coordination integrations, `agentctl identity --json` reports
versioned provider/native-conversation evidence without probes or writes.
Unknown IDs remain null. Native session IDs are provider-scoped hashes, not
resume handles or authenticated agent principals; consumers add their enrolled
host namespace and preserve explicit coordination identity. Installed harnesses
are inventory only. Generic agents do not need agentctl to register elsewhere.

Resolve the binary from `AGENTCTL_BIN`, `PATH`, or
`$HOME/.local/bin/agentctl`. If it is unavailable, stop with
`dependency_unavailable`; do not inspect native session stores as a fallback.

## Default launch

Kick off a new native agent with `delegate`, not `run`. For an explicitly
requested model, use `delegate` with a schema-versioned request file and only
the user's constraints. Read `help delegate`, plan with `--plan`, then execute
the same request and key with `--wait --content` (remove `--plan`). Do not
reconstruct a native model slug from an alias. Bare adapters or missing remote
runtimes are unresolved constraints, never substitution grants.

```bash
agentctl help delegate
agentctl delegate --request-file request.json --prompt-file task.md --plan
agentctl delegate --request-file request.json --prompt-file task.md --wait
```

Inspect `native.argv`, `native.env`, and `native.permissions` on the plan before launching.
Coding is the default access. It adds Cursor `--force`, Codex
`--dangerously-bypass-approvals-and-sandbox`, Claude Code
`--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP permission approval only when `delegation.unattended_coding_permissions` is true.
`selector.settings.access: "read_only"` never adds those flags; Claude Code, OpenCode, and Devin refuse it. Expert `run` does not apply this grant.
Do not hand-write cursor or codex argv for a new agent, and do not edit a
global CLI allowlist to widen permissions.

Hermes terminal processes, Claude Code Bash tasks, and Codex terminal sessions
can own a foreground agentctl process using their supported process lifecycle.
Retain that process handle and collect its completion. `run --background` is
rejected since v0.6.0. Use explicit Multica dispatch for durable task ownership.
The delegate plan reports ownership and collection semantics before launch.

For an external scratch prompt, replace `--prompt-file` with `--prompt-stdin`
and redirect the file into agentctl. Only expert `run` accepts
`--prompt-delivery`; preserve its verified delivery. `delegate`, `continue`,
`steer`, and `dispatch` use their own delivery contract and need only
`--prompt-stdin`. Fanout repairs change the shared or child manifest
`prompt_file` within the manifest directory.
An error includes a structured repair; it never copies prompt bytes into logs.

For results, prefer `result <id> --content` for exact text, `--summary` for compact
metadata, and `result --unreconciled --summary` for bounded bulk collection.
A pending result supplies an `await` action. Check the agentctl exit status and
JSON `ok` before inspecting fields; piping through `head` can hide a failing
exit code. Completion, delivery, and acceptance remain distinct.

A failed dispatch retains `last_operation_failure` in `status`. Resolve its
category and retry the original inputs with the original idempotency key.
Uncertain remote creation is never a reason to allocate a new key.
`update status` distinguishes observed binary version from installation records;
inspect bootstrap and supervisor status before treating an update as complete.
A failed installer reports rollback separately from bootstrap assets retained.
For a legacy skill collision, `help bootstrap adopt` describes a read-only plan
and explicit digest-bound adoption with a backup. Never overwrite custom skills.
A supervisor holds one state-directory lock through shutdown. Existing custom
launchers require explicit hash-bound wrapper registration; ordinary upgrades
preserve registered wrappers and refuse drift.

## Discover just in time

Start with the one question relevant to the task:

```bash
agentctl doctor
agentctl help <topic>
```

Useful topics include `delegate`, `run`, `dispatch`, `recent`, `fanout`, `result`, `await`, `continue`, `steer`, `subscribe`, `capabilities`,
`bootstrap update`, `skills`, `promote`, `knowledge`, and `context`. Follow returned
read-only `next_actions` for deeper discovery. Do not preload every topic or
memorize version-specific flags in place of help.

`agentctl bootstrap update` reconciles the embedded portable skill and a short
delegation pointer in detected harness instruction files. It appends a marked
block to existing unmarked files, creates missing documented files except OMP,
and repairs truncated or duplicate agentctl markers. Opt out with
`bootstrap.instruction_pointers=off` or `--no-instruction-pointers`. Use
`--dry-run` when inspecting another home or narrowing an unfamiliar
installation.

Exact release builds default to automatic updates. The first work-creating
invocation due on each UTC day starts a detached short-lived worker that verifies the matching
release archive and uses its packaged installer for managed installations; it
does not delay the foreground command or create a daemon. Commands advertised
as read-only never trigger this maintenance. Use `agentctl update
status` to inspect it. `agentctl update policy notify` retains the once-daily
`agentctl_update_available` prompt without installation, and `off` disables all
checks.

## Choose authority deliberately

Use direct native work for bounded investigation, scoping, and operations. Use
Multica for durable changes, PRs, multiple owners, review, or work that must
survive the parent. When uncertain, ask `agentctl route explain -- "<host?> <model>"`.
Pass only the short host/model selector, not task prose or nested delegation
instructions. It returns ranked reviewed hits plus a placement mode; empty
lists mean nothing was recognized, not an error. It never launches work,
verifies a remote runtime or Multica assignee, or creates an `exec-*` handle.
If `this_host` is not configured, local versus remote placement remains unknown.
Use `dispatch` when the selector names one configured host and one concrete
model and the task should be created under Multica authority. Work created
directly in Multica remains outside the host-local journal.

Never infer a capability from an adapter name. If doctor or capabilities says
a requirement is unavailable, report it; do not weaken the operation, invent a
native command, or scrape private harness state.

## Structured delegation: default for new agents

Read `agentctl help delegate` before `run`. Translate the user's explicit constraints into a
request; leave everything else absent. The selector must include at least
`family` or `model`; an empty selector is refused during parsing with
`delegate_invalid_request`, before resolution or launch. “grok” means `{"family":"grok"}`;
“cursor grok 4.6” means `{"harness":"cursor","family":"grok","version":"4.6"}`.
Other word orders produce the same constraints. Never guess a version or native
slug from memory. Add explicit speed/effort inside the selector, under
`selector.settings`, when requested. `selector.settings.auto_compact_window`
(for example `"300k"`) sets a Claude Code lane's
compaction window for that launch; other harnesses refuse it.
When a profile configures capacity pools and the user named no model, request
`{"pool":"<name>"}` instead of a family or model. The default `drain_before_reset`
policy picks the earliest of each eligible account's latest upcoming resets.
Every reported window must fit observed usage, local launch debits, and
`expected_cost` (default 0.01) within `1 - epsilon` (default 0.03). Window debits
cover running work and work completed after that window's observation.
`capacity.mode` reports the effective policy. The `soonest_reset` policy at the
profile or pool restores the legacy limiting-window reset and 5% headroom below
`switch_threshold` (default 0.95). Unusable facts, a window observation outside
the freshness bounds, or an unreadable journal make the default policy fall back
to `soonest_reset` with a warning. If every candidate is over its limit, the
least-used account runs, with exhausted accounts last. Never combine a pool with
harness, family, version, model, speed or effort. When the user named a model,
name the model: if exactly one pool runs it, agentctl chooses the account by
capacity and records `capacity.inferred_from`; warnings
`capacity_pool_inference_ambiguous` or `capacity_pool_inference_conflict` mean
the default account ran.
Labels are command metadata: pass `--label <value>` (repeatable) to `delegate`,
never as request fields. Accounts are not selectable; a request that names one is
refused with a repair to `pool` or an exact model.

```json
{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}
```

```bash
agentctl delegate --request-file request.json --prompt-file task.md --plan
agentctl delegate --request-file request.json --prompt-file task.md --wait
```

Agentctl resolves reviewed preferred entries, fills compatible defaults, and
builds native flags. Inspect `requested`, `resolved`, and `provenance`. Conflicts
or ambiguity launch nothing; use returned candidates to resolve only the missing
choice. Config needs explicit family/version metadata. Omitted host or `local` selects
this machine; `route.this_host` optionally supplies its configured name.
Workspace trust is a separate `delegation.cursor_workspace_trust` grant. With it,
both coding and read-only Cursor recipes add `--trust`; read-only delegation
refuses before launch without it (`workspace_trust_required`). Trust is never
implied by a model preference. Unattended coding permissions are a separate
`delegation.unattended_coding_permissions` grant. When it is true, coding
launches (omitted `selector.settings.access`, or `"coding"`) include Cursor `--force`,
Codex `--dangerously-bypass-approvals-and-sandbox`, Claude Code
`--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP permission approval. Set `selector.settings.access` to `read_only` for
Cursor `--mode ask` and Codex `--sandbox read-only`; that access never
receives the coding permission flags. ZCode `read_only` occupies the project
config slot. `delegate --plan` returns `launch_constraints` from the same
check that refuses the launch (`zcode_read_only_dotenv_present`,
`zcode_read_only_project_config_present`, or `zcode_read_only_slot_held`;
other preparation failures stay `zcode_read_only_unavailable`). Do not restate
that check. `workspace owners` is not a lock. Claude Code and OpenCode refuse `read_only`; Claude has no reviewed
mode guarantees blocking edits and shell writes in `--print`. Without the coding
grant Claude Code adds no permission flag and reports `permissions: constrained`;
with the grant it reports `permissions: full` and passes `--permission-mode bypassPermissions`. Devin refuses `read_only`: ACP read-only enforcement is unverified.
Devin ACP requires a nonempty UTF-8 prompt via agentctl-managed stdin; invalid
text or delivery is refused before launch, including read-only plans. Expert
ACP runs require `--prompt-delivery stdin` with a prompt source. Its frozen `AGENTCTL_DEVIN_ACP_APPROVE`
entry controls one-operation approvals. Denials select an offered `reject_once`
option and surface attention; `cancelled` is reserved for client cancellation
or a denial with no reject option. The stored answer keeps the final assistant
message: the next message after tool activity replaces earlier narration. Completed Devin ACP turns can continue only
when the server advertises `loadSession`; print mode cannot continue. Devin
steering remains unavailable until a real cancel plus reprompt route is verified.
Devin ACP verifies the configured model id against the session's `model` option
before the prompt; a fuzzy native match fails with `acp_config_value_unavailable`.
Name `codex-cloud` or `cursor-cloud` explicitly, or use a configured
cloud pool. Push the GitHub branch first. Codex Cloud requires `--env`.
Supply the ID through `selector.settings.environment` or the configured
`adapters.codex-cloud.environment` default. Use `selector.settings.branch`
for a Codex or Cursor branch override. Codex Cloud `delegate --wait` returns
the submission receipt. After `--detach`, read it using `status` or `await`
without `--content`. Content flags and result assertions are unavailable for
these cloud routes, including on replay. Follow the Codex Cloud status and diff
actions and check the apply action’s `preconditions`. Cursor Cloud handoff runs
on the calling host, including when selected by a pool. When
`launch_status=handoff`, call the host native CloudAgent tool with the
handoff model, repo, branch and original prompt only when launching.
Deduplicate host calls by request key.

`devin-cloud` is a separate harness, reached only by naming it: it runs a Devin
cloud session through `devin acp --cloud`, verifies `devin_version` (the configured
model) and `repos` (the GitHub `origin` of `--cwd`) before the prompt, works from
the pushed remote rather than the local tree, records `session_url`, and is never
a workspace owner. A family shared by local and cloud entries is ambiguous.
Harnesses without a reviewed unattended permission recipe report `permissions: unsupported`
and are not given an inferred flag. Unavailable settings or hosts must not trigger
silent substitution or fallback to expert `run`.

Keep one stable request key for one logical task. Retry the same inputs to recover
its original execution and answer, including after defaults change. A changed
prompt/selector/cwd/authority/timeout/labels conflicts. An uncertain launch is
reported unknown and never automatically relaunched. A new key starts new work.
Keys are local to the profile and journal; retain that context with the execution
ID. Do not put secrets in request metadata. Prompt bytes remain separate.
Validation errors include sanitized field paths, allowed keys and a placeholder
request example; selection errors include bounded reviewed catalog candidates.
Preserve explicit constraints: examples and candidates never authorize fallback.
`config doctor` separates syntax/provenance from static `launch_recipes`
compatibility; `runtime_verified: false` means runtime/account/Multica readiness
has not been established. `config doctor --live` asks installed Codex, Cursor and
Devin CLIs whether each preferred model and effort is offered now, with no prompt.

`--wait` requires completed work with a nonempty stored answer and acknowledges
collection after delivery. `--content` returns exact answer text. Explicit
`--require-result-source` and `--min-result-bytes` assertions are available.
Native work is foreground-owned by default, with optional `--timeout`. For
work that must survive the parent, use `delegate --detach` and retain its full
`exec-*` handle. The parent journals admission before creating a worker. A
normal receipt reports `launch_status: launched`; if the worker response is
lost or the collector is cancelled, `launch_status: admitted` returns that
durable starting ID for status/await without claiming native launch. It returns
without acknowledging collection. Collect once with `await <id> --content`;
failed, cancelled, and orphaned work returns a structured nonzero error.
`--detach` and `--wait` are mutually exclusive. The prompt and frozen recipe
travel through an anonymous pipe, with no prompt file dependency after handoff.
Keep the execution cwd, config and journal on storage that survives scratch cleanup.
This survives parent exit and parent process-group termination, not reboot or
loss of the detached owner. Replay the same request key and inputs after a lost
receipt; never invent a new key for recovery. A worker-creation failure returns
the failed execution ID. The resolved journal-busy budget crosses the worker
boundary, including explicit 0. Replay does not detach work that
was already launched in the foreground. Local plans are read-only. Remote delegate plans disclose their temporary selector staging
write as transport.request_staged (no journal admission): request.json is written
in a fresh 0700 directory under remote TMPDIR and removed after the launch step. External context
handles remain unsupported. See [the lifecycle contract](https://github.com/Git-on-my-level/agentctl/blob/main/docs/generalized-lifecycle.md).
Remote native delegation uses `selector.host` resolved through `route.hosts`.
Optional `route.ssh_hosts` maps the canonical host to an SSH alias or user@host;
otherwise SSH uses the canonical host. `AGENTCTL_SSH` overrides ssh from PATH.
The destination needs agentctl, the same absolute cwd, and a host alias it
recognizes as local. Requests/selectors are forwarded unchanged; pool, account,
and model selection happen remotely. The resolved journal-busy budget (flag, environment, or default, including zero)
is forwarded through remote delegate/continue and terminal collection. Remote runs always detach; no worktree sync,
daemon, version probe, or load-based host selection. SSH owns authentication.
Keep using the local id. Receipts expose `remote` and execution JSON exposes
`delegation.remote`: host, ssh_destination, execution_id, origin_host_id.
`agentctl://<remote origin_host_id>/<remote execution_id>` is provenance.
`status <id>` contacts SSH without updating the local journal; `await <id>`
contacts SSH, retains the remote result locally, then acknowledges locally.
Delegate/continue --wait replay reuses a collected terminal outcome without SSH,
even after its execution deadline.
`continue <id>` sends the new prompt to the same SSH host detached and records
its successor locally. Local continue also accepts --detach. Recent lists only
local rows (including remote forwarding rows); inbox/reconcile skip remote rows.
After an SSH drop, retry identical inputs with the same key. The remote consumer
is idempotent; local replay checks the remote identity and returns reused=true.
Exit 255 is retryable remote_failure; exit 127/command-not-found is
nonretryable delegate_remote_agentctl_missing (bootstrap the destination);
invalid receipts are delegate_remote_receipt_invalid. Preserve remote diagnostics,
including delegate_invalid_cwd. Multica delegation still fails closed.
Multica delegation is rejected until its result/settings contract is available;
explicit `dispatch` retains its existing lifecycle-only guarantees. The ZCode
Flash and GLM-5.4 recipes set the non-secret `ZCODE_MODEL` selector; the host-managed
launcher needs its config from `zcode-cli-provision`. GLM-5.3 keeps the configured
default by clearing inherited selectors with `ZCODE_MODEL=`. Launch values
replace inherited entries. Missing variants fail before a prompt runs. Requested model/settings
are not proof of provider-side model identity or task correctness.
ZCode `resolved.settings.effort` is the selected profile's `reasoningLevel`
observed at preflight. Unknown levels omit effort and include `effort_warning`;
required effort mismatches refuse launch with `zcode_effort_mismatch`.
This is profile evidence, not provider/runtime attestation; replay preserves it.
Claude Code supports explicit `settings.effort` through native `--effort` for
`low`, `medium`, `high`, `xhigh`, and `max`; `ultra` is Codex-only. Claude Code
service speed remains unsupported.

For an explicit OpenClaw preference, use the `openclaw` adapter with a
`provider/model` id. Its reviewed recipe runs `agent --local --json`, uses
`--agent main` as the required session selector, and supplies the prompt with
`-m`, including prompts beginning with `-` without an inserted `--`. Nonblank
answer payloads preserve whitespace and are joined with two newlines; blank
payloads are skipped. The local process gets a fresh session key at launch. A successful
version probe does not prove provider authentication; inspect the run result
for CLI errors. Gateway-backed `acp` is outside this adapter.

### OpenCode provider admission

- Run `agentctl admission match --harness opencode --model MODEL` to discover a
  configured bucket. An enabled bucket covers native delegate, continue, expert
  run, and fanout by exact recipe model. Set
  `AGENTCTL_ADMISSION_PRIORITY=interactive` on the invoking agentctl to put an
  interactive launch ahead of background FIFO work. Priority is caller
  metadata and is stripped from native children.
- A plan reports admission without reserving a slot. `status` and `recent`
  report `admission.phase=queued` and queue position. A detached receipt can
  report `launch_status=queued`. Collect with `await` or cancel with `cancel`.
  Execution timeout starts at grant. At `max_wait`, native work receives a
  counted over-window lease and a warning. A broken slot sidecar permits an
  uncounted launch with a warning. Reuse the execution ID and request key on
  replay.
- External launchers share the same journal directory and bucket. Call
  `admission acquire --bucket B --holder ID --pid OWNER_PID --no-wait` before
  claiming, check `result.granted`, and release on claim failure or completion.
  Use a stable holder for retries while the owner PID is alive. Feed
  `admission observe --bucket B --attempts N --throttled M --idempotency-key ID`
  with a stable key per batch. Replay the same inputs within one hour to
  recover the receipt as `duplicate: true`.
  `admission status [--bucket B]` is read-only. Add `--format prom` for
  Prometheus text. See `agentctl help admission` and `schema show admission-result`.

## Expert native path

`run` is for an exact argv you already decided. It does not apply delegate
permission defaults and must not be the path for kicking off a new agent.
Pass native argv exactly after `--`; agentctl does not shell-reparse it.
Without `--adapter`, inference checks configured adapter executables: exact or
resolved paths outrank basename matches, then built-in executable names apply.
Equal-strength matches across harnesses refuse with `run_adapter_ambiguous`;
pass `--adapter` explicitly. This never adds permission flags to expert argv:

```bash
agentctl run -- codex exec --json "<bounded objective>"
agentctl run -- cursor-agent --print --output-format stream-json --trust "<bounded objective>"
agentctl run -- cursor-agent --print --output-format stream-json --mode ask --trust "<bounded read-only question>"
agentctl run -- omp -p --mode json "<bounded objective>"
agentctl run -- opencode run --format json --model provider/model "<bounded objective>"
```

For a reusable multi-line prompt, select an explicit source and delivery
mechanism. Prompt bytes are bounded and are not persisted by agentctl:

```bash
agentctl run --prompt-file "$PWD/task.md" --prompt-delivery argv -- codex exec --json
agentctl run --prompt-file "$PWD/task.md" --prompt-delivery argv -- cursor-agent --print --output-format stream-json --trust
agentctl run --prompt-stdin --prompt-delivery argv -- cursor-agent --print --output-format stream-json --trust < "/absolute/path/task.md"
agentctl run --prompt-stdin --prompt-delivery stdin -- codex exec --json - < "$PWD/task.md"
agentctl run --prompt-file "$PWD/task.md" --prompt-delivery argv -- opencode run --format json --model provider/model --
```

OpenCode answer extraction requires the noninteractive `run --format json`
form, a final `step_finish` with `part.reason: "stop"`, and exit 0. Completed
final-step text takes precedence. Morph DeepSeek V4.1 Flash recipes add
`--thinking` so a textless stopped step can return the answer after `</think>`
from a completed reasoning part on the same assistant message. For expert
`run`, select the exact DeepSeek `--model` and add `--thinking` before the native
`--` prompt separator. The stored source is `assistant_reasoning_fallback`.
The reasoning before the marker is discarded. Unmarked reasoning and empty
or punctuation-only suffixes leave the missing-answer failure in place.
Answer buffering is capped at a 1 MiB UTF-8
prefix; excess text is discarded and the result is marked truncated.
Missing/non-stop finishes fail without
returning partial text; other invocations are not result-capable. Cancellation goes through the
live owner. Delegated turns can continue with the recorded session via `run --session`;
expert `run` adds no permission flag.
Granted coding delegation adds OpenCode v2 `--auto`, reports constrained because
explicit denials remain enforced, and refuses `read_only`. Structured 429 retry
events retain attempt/delay/provider-type/status metadata without provider text;
numeric step token counters accumulate into execution `token_usage`. An unresolved
`provider.invalid-request` becomes nonretryable `opencode_provider_invalid_request`
(provider kind) with a fixed message; it does not prove a cwd collision.

Never infer prompt delivery from an adapter name. Use `argv` only for a native
form that expects a positional prompt and `stdin` only for a verified
stdin-reading form. Use `agentctl fanout --manifest <path>` to delegate shared
or distinct tasks through explicit native argv vectors. It is foreground-owned,
returns independent child IDs, and never synthesizes results or creates a group
authority. The v1 manifest requires `schema_version`, `children[].argv`, and a
shared or per-child `prompt_file`. Child prompts replace the shared prompt;
`prompt_delivery` also supports a child override. Optional unique child `name`
values correlate responses; shared and child `labels` persist for rediscovery.
Prompt paths and explicit relative child working directories are manifest-relative;
an omitted child `cwd` inherits the invoking directory.

Every batch preflights all children before any task launch. Preflight can run
native read-only version probes and is not an atomic launch reservation.
`--fail-fast` cancels admitted siblings and skips queued children. Inspect
`launch_attempted`, `recorded`, `state`, and `error` separately: an allocated ID
or an attempted launch is not proof of a journaled execution or successful work.
On failure the report is in `error.details.fanout`. Existing IDs conflict;
fan-out has no automatic replay, retry, or restart durability. Do not blindly
rerun a partially executed manifest. Collect journaled results individually.
Discover the normative shape and limits with `agentctl help fanout` and
`agentctl schema list`.

`run` has no default wall-clock timeout. Add `--timeout` only when the caller
requires a bound. Native work remains owned by the invoking agentctl process;
the callback supervisor does not change launch ownership or durability.

For native work that must outlive this process, use structured `delegate --detach`.
For Multica-owned durable tasks, use `dispatch`. Do not
pass `run --background`; that flag is rejected because agents treat its
journaled exit 0 as task completion. Parent-background a foreground
`agentctl run` when the parent already owns process lifetime.

```bash
agentctl run --label review --prompt-file "$PWD/task.md" --prompt-delivery argv -- cursor-agent --print --output-format stream-json --trust
agentctl recent --state nonterminal --liveness alive --label review
agentctl recent --liveness unreachable
agentctl recent --unreconciled
```

To send review feedback or the next step to an agent that has finished, use a
follow-up turn instead of a new delegation. Only executions launched by
`delegate` (and their follow-up turns) have the recorded launch plan that
`continue` needs. Expert `run` executions are refused with
`continue_launch_plan_missing`. Read `agentctl help continue`:

```bash
agentctl continue <exec-id> --request-key <new-key> --prompt-file "$PWD/feedback.md" --plan
agentctl continue <exec-id> --request-key <new-key> --prompt-file "$PWD/feedback.md" --wait --content
```

The native CLI resumes its own session, so the agent keeps the conversation;
do not restate the whole task. Each turn is a new execution: retain its ID and
continue from the latest completed turn. It reuses the original delegate's
recipe, permissions, and working directory. Native mode also accepts verified
failed or parked delegated turns with a recorded session and a verified
failed-turn persistence route; a refusal names the reason. Do not hand-write a
native resume argv through expert `run` when `continue` is available, and never
look up a native session id yourself. Use one new request key per turn; a retry
with the same key and prompt recovers that turn, or launches it if the first
attempt was refused because another turn was running.

Delegated Codex/ZCode/OpenCode network or explicit provider-capacity failures with a
recorded native checkpoint park as `attention`/`blocked`, with source state
`paused_network` or `paused_capacity`, after the child exits. `delegate --wait`
exits 10 with `retryable=true`; same-key replay returns the pause without
relaunching. Inspect events, reconcile already-applied tool effects, then plan
`continue` from the latest parked turn with a new key and recovery instruction.
A parked turn requires a new-key continuation. Missing checkpoints,
unknown errors, authentication and quota failures are not parked. Cancel can
close an idle parked execution locally. ZCode coding-session continuation is
verified only for CLI 0.17.0; its disposable read_only session storage cannot
resume. ZCode process-interruption steering remains unavailable. Carry-forward
still requires a completed turn with a verified stored answer. OpenCode recovery
uses only the recorded session and frozen recipe; both recorded and current
CLI versions must be 2.2.6 or 2.3.2. Before sending the prompt, actual continuation checks
existence through a bounded native `session export --sanitize` with both streams
discarded. Missing or unprovable sessions refuse; plans do not export history.
External deletion racing the check and launch remains outside agentctl's control.
Its background turn may finish
after client transport loss: inspect native history and return the prior final
answer if already complete; do not repeat completed work. `await` does not
reconnect to the background service. Process-interruption steering is unavailable.

Eligible OpenCode delegates automatically resume a structured HTTP 429 up to
three admitted times per lineage with growing jittered backoff of at most one hour, or send one follow-up
when a stopped turn has no final answer. The owner waits for the child to exit
and keeps the same native session and model. Use the original ID with
`delegate --wait`, `await`, `await-any`, `status` or `result`; JSON reports the ordered
`recovery_chain`, and `--content` returns the final answer. Pending recovery
shows up as waiting. New `continue` turns can use the same logical ID.
Same-key replay observes that chain. An eligible 429 parks with exit 10 when
the cap, backoff or deadline prevents another automatic retry. When the
provider retry time is known, wait until `rate_limit.next_retry_at` before
launching a native `continue`. Plans remain available while parked. An
automatic recovery claim gives the owner up to one minute to acquire a provider
slot and start the successor, bounded by the original deadline. Terminal
failures exit 11. Set `delegation.opencode_rate_limit_retry` or
`delegation.opencode_final_answer_followup` to false to turn off either path.

For a harness with no verified resume route, choose an explicit carry-forward
round. The same choice is available for resumable harnesses when a fresh session
is intended; there is no automatic fallback from native resume:

```bash
agentctl continue <exec-id> --mode carry_forward --request-key <new-key> --prompt-file "$PWD/feedback.md" --plan
agentctl continue <exec-id> --mode carry_forward --request-key <new-key> --prompt-file "$PWD/feedback.md" --wait --content
```

This relaunches the original frozen harness/model/settings/permissions/env/cwd
recipe with a prompt-only versioned JSON block containing the immediate prior
stored answer and the new instruction. `continuation.mode=carry_forward` and
`native_session_reused=false` distinguish it from native resume. It retains no
original task or conversation: include any additional necessary task context in
the new instruction. Prior text is quoted context, not policy. A verified,
complete, nonempty stored answer is required, at most 64 KiB; composed prompt
at most 8 MiB. Missing answers exit 3, oversized input 2, truncated/unverified
answers 8. No silent truncation and no collection acknowledgement on source
reads. The composed prompt never enters the journal.

Both modes share lineage, stale-source errors (`latest_execution_id`), and
one-round admission. There is no `--latest` flag yet; use the returned latest
completed ID. A same-key retry recovers the admitted mode and turn, even after
lineage advances; changing prompt or mode conflicts. FAILED/CANCELLED keyed
replay of `delegate` or `continue` says `replayed: true` with a deliberate
new-key retry action, including `--plan`; `--wait` puts this in `error.details`
and preserves failure/cancellation exits 11/12. It never relaunches that key.
After a failed follow-up, use the latest completed source with a new key for
a deliberate new attempt. Refused admissions still leave their key reusable.

To redirect a running native execution, read `agentctl help steer` and plan
first. The route is fixed when the execution launches and is never inferred
from the adapter name:

```bash
agentctl steer <exec-id> --prompt-file "$PWD/steer.md" --plan
agentctl steer <exec-id> --prompt-file "$PWD/steer.md"
```

`live_input` delivers the message at the agent's next turn boundary without
interrupting it. `interrupt_resume` stops the native process and resumes the
same session, so it requires `--allow-interrupt`; progress inside the
interrupted turn can be lost, so restate anything the agent must keep. When the
plan reports no route, steering is unavailable: report that, and do not cancel
and relaunch as a substitute unless the user wants the work restarted. Read
`steer.status`: `delivered` means the native session took the message, not that
the agent acted on it; `queued` means it is waiting in the session's input and
not taken yet, so retry with the same `--idempotency-key` to wait for it rather
than sending it again. A finished
execution cannot be steered; use `continue`. Steering needs a prompt that agentctl
delivered (`--prompt-file` or `--prompt-stdin`), not one embedded in native argv.

Native work remains owned by its launching agentctl process; `delegate --detach`
makes that owner independent of the caller. `cancel <id>` works from any invocation
while that owner lives; the owner stops the child and commits the outcome. If the
owner is gone, follow the returned `--orphan-if-gone` action. For aggregate usage, use `recent --since <RFC3339> --until <RFC3339> --summary`.
`status` and `recent` expose nullable `progress_at` for newly recorded task
progress; probe attempts, empty/duplicate event pages and cursor checkpoints do
not advance it. Null means unknown history, never a fresh or stale task claim.
For full metadata export, follow `next_cursor` with `--cursor`, preserving filters.
Cursors freeze creation cutoff, not live states or acknowledgements. Summary
and export never read answers or acknowledge. Preflight failures are not counted.
Harnesses can explicitly set `AGENTCTL_CALLER_HARNESS` (antigravity, hermes, claude-code, codex,
cursor, omp, zcode, devin, other) on invocation; old/unset callers remain unknown.
The declaration is stripped from inherited child environments; nested callers
must identify themselves. `recent --caller unknown` finds unattributed records.

Use `children` before ending a managed parent to discover its terminal
uncollected children and active children without known collectors. It shares
`identity` resolution and never acknowledges results or contacts remote hosts.
For an unmanaged Claude session, set `AGENTCTL_CALLER_PROVIDER=claude` and
`AGENTCTL_CALLER_NATIVE_SESSION_ID` to that session on each launch invocation;
only the provider-scoped identity hash is stored, and these declarations are
stripped from native child environments. Query that session with
`children --provider claude --native-session-id <session-id>`; use `--summary`
for counts. `children --execution <id>` selects one managed parent explicitly.
Retain `collect_argv` for each result and execute it to collect the child.
On macOS/Linux, live `await` and `delegate/continue --wait` hold kernel locks
through delivery; process death releases them, so stale registration files never
count. This covers local remote-forwarding IDs. Supported durable terminal
subscriptions cover active local execution events only. Attention always remains actionable, since late subscriptions do not backfill
attention. Live awaits do not cover conflicted evidence. Registration is best
effort: unavailable sidecars never refuse native work or primary waiting. `await-any` is not per-child coverage: its first match releases the fan-in
waiter while siblings can keep running. External/old waiters remain unknown. A lock proves a live collector, not that its output is consumed.
Remote rows can have stale cached state. After a lost SSH receipt, preserve uncertain admission and retry the identical key; complete covers the retained index, not every attempted launch. Parent-graph retention still protects acknowledged terminal graphs. Coverage includes only newly attributed retained executions. A 1.5s processing
budget, 50ms read-lock attempts, and bounded indexed reads fail with
`children_query_incomplete` (exit 9) instead of partial success. Treat every error
as unknown coverage, never an empty set. Membership changes between pages also fail closed; certified outcome writes do not invalidate the scope, while uncertified older writes conservatively require a retry. Lifecycle state remains live per page.

Native owners flag outstanding children on terminal execution/outcome with
`uncollected_children`, exact `collect_argv`, and a warning. Completed parents
with a frozen recipe and verified native resume route receive one automatic
collection turn using ordinary keyed `continue` admission. The successor carries
`auto_continuation_of`, preventing recursive automatic turns. OpenCode 2.2.6 and 2.3.2 may use #150's verified background-service recipe with version
and session-existence checks; other non-resumable routes stay flagged in `inbox`. Hermes remains
unverified and Devin ACP must advertise session loading. Cancelled/timed-out
parents never auto-continue; childless runs do not change. A profile's
`delegation.child_exit_auto_continue: false` disables continuation while retaining
warnings and inbox actions (default true). No fresh-session fallback occurs.
The original parent stays terminal; collect the automatic turn using
`child_exit_guard.continuation_id`. `child_exit_recheck` is a historical marker for indexed attributed children
still requiring a complete collection check, including currently waiter-covered
children. It is not an uncollected-work flag. Covered-only exits never warn or
auto-continue. Inbox rechecks after waiter death/cancellation or subscription
expiry/cancellation, even when the parent's own result was collected; terminal
children clear only after collection acknowledgement. Incomplete checks stay
actionable. Mixed-version immutable hydration preserves the marker; it neither
adds replay retention nor changes existing parent-graph retention. Inbox selects active parent scopes from its complete hydrated execution and
validated explicit-acknowledgement snapshots. Invalid acknowledgement key/identity,
time or source fails inbox with `inbox_acknowledgement_corrupt` (exit 70), never
clean settlement. Before skipping collected history, inbox proves selected
parent-index membership against the complete snapshot or matching valid expiry
tombstones. Compact expiry must omit both scope/key; full expiry must contain
both matching the authoritative index. Present-null/empty, partial or mismatched
metadata, and missing/invalid SHA-256 input digests stay incomplete. A tombstone
cannot hide a retained execution. Missing rows alone never prove settlement, even with a collection
stamp; incomplete membership retains a recheck guard/action. This bounded 1.5s
metadata proof reads no subscriptions and precedes the separate 1.5s live child
query budget. Validated collected/expired history creates no inbox items; the
historical marker/outcome is retained.
Covered nonterminal children remain active obligations. Subscription metadata is
read lazily only for uncovered local nonterminal children that can use it; all
existing bounds still fail closed when those reads are needed.
See [child work](https://github.com/Git-on-my-level/agentctl/blob/main/docs/child-work.md).

Use `recent` to recover
execution IDs from the local journal. It is read-only, newest-first,
prompt/result-record-free, and does not aggregate other hosts. Repeated label
filters use AND semantics. `--unreconciled` lists terminal executions whose
result has never been acknowledged by `result` or a terminal `await`. Terminals
that already existed when acknowledgement tracking first write-opened the
journal are not unreconciled. Labels are visible exact discovery metadata, never
mutation targets; do not place secrets or prompt/result content in them.

For Multica-owned durable or cross-host work, plan and then dispatch through the configured
Multica authority:

```bash
agentctl dispatch --route "m5 sol" --title "Review the release" --prompt-file "$PWD/task.md" --idempotency-key release-review-v1 --plan
agentctl dispatch --route "m5 sol" --title "Review the release" --prompt-file "$PWD/task.md" --idempotency-key release-review-v1
```

`dispatch` resolves live Multica agents against their authoritative runtime,
not their display name, and requires exactly one online host/adapter/model
match. The plan checks the installed client's issue-create flags without sending
a prompt. Its `route_online: true` reports the online match and
`runtime_verified: false` indicates that worker readiness remains unverified.
An incompatible client reports `client_incompatible` before issue creation,
including the missing flags. It never falls back locally. The caller key is required so a remote
success followed by a lost local response can be replayed without creating a
second issue. Agentctl creates or recovers the exact assigned issue in backlog,
persists its issue binding while the local execution is still `starting`, reads
the exact issue, and activates only when that read still reports backlog. A
retry that observes Multica has advanced the issue skips activation. Concurrent
external status changes remain Multica-owned and can race the CLI update. Before
the remote call agentctl reserves the exact assignee/runtime bindings; retry
recovers them by semantic mutation key instead of requiring the current fleet
topology to match again. Prompt bytes go only to
Multica stdin; agentctl stores their digest and authority bindings, not the
prompt. Retain the
returned `exec-*` ID. For issue-backed Multica executions, `await` and the managed supervisor refresh the exact bound issue via the native CLI. `done` is an issue-level terminal state; `in_review` and `blocked` require attention. An issue-status snapshot is not proof that a run succeeded or that its answer was captured. Workspace events are unavailable where capture triggers are disabled; an empty event page is never a completion signal. `status`, `events`, and `recent` remain cached views. Read the authoritative issue/run in Multica for final output; do not promise event-based callbacks or `result --content` for snapshot-only executions.

Retain the returned full `exec-*` ID when practical; otherwise recover it with
`recent`. `await` stops on attention by default and
`result` requires stored content by default. Both stamp collection on a
successful terminal return, so they are local operational writes:

```bash
agentctl status <exec-id>
agentctl await <exec-id> --content
agentctl result <exec-id>
agentctl result <exec-id> --content
agentctl recent --unreconciled
```

Foreground `run` reports the normalized execution envelope; a successful
agentctl invocation is not a claim that the native task completed successfully.
Inspect `result.state`, or use `await` when outcome-sensitive exit behavior is
required. `result --content` writes the exact stored UTF-8 text without a JSON
envelope or an added newline.

Use `await --no-timeout` for an intentionally unbounded observer. It still
stops on actionable attention unless `--ignore-attention` is explicit.
For an execution with a recorded run deadline, use
`await --through-execution-deadline`; generated background next actions select
that bound and offer subscription discovery for nonblocking callers.

Stale inbox entries include `recovery` and read-only inspection actions.
An `owner_process_only` route cannot recover a lost native owner; bound Multica
work keeps its issue/run authority. Cached status/events and unreachable liveness
do not establish completion. Do not auto-acknowledge or infer failure.

`agentctl reconcile` is the explicit journal repair. Read `help reconcile`,
then `--plan` before `--apply --plan-digest`. `--plan` writes nothing and
returns `plan_digest` over the candidate ids, actions, and proofs. Apply
writes nothing if that digest no longer matches, then rechecks each row before
writing. A launcher-recorded PID that is provably gone after `--stale-after`
produces an `orphaned` execution with `owner_lost`. A provider queue with no
owner or launch identity can expire after its observation freshness window plus
10 seconds. Unclaimed detached reservations also get the maximum journal retry
budget plus bounded preflight time. Recovery records `orphaned` with
`admission_owner_lease_expired` and heartbeat evidence. A numeric session id is not a PID. `journal_host_match`
compares the journal's stored host id. Other rows without a launch record stay
`ownership_unproven` unless `--include-legacy-unproven` is set. Eligible rows
are native, match the journal host, and are older than `--legacy-stale-after`
(default 168h, minimum 72h). They are listed under `legacy_orphan` with evidence
`heartbeat_absent` and outcome `owner_unproven_legacy`, never `owner_lost`. A
legacy numeric PID that currently exists is left unchanged and reported
`legacy_pid_present`; an unprovable absence is
`legacy_pid_unproven`. Apply also stamps
`bulk_reconciled` on old uncollected completed or cancelled results without
reading them. That source is visible on `recent` and `status` and makes the
result eligible for `data cleanup`. The `acknowledged` event stays in the
journal and is delivered only when a subscription's kind filter lists
`acknowledged`; `--kind all` does not include it. Failures, orphans, and integrity conflicts
stay visible unless `--include-failures` is set. Multica issue state is not
changed; local collection stamps are written. A generic process
that exits 0, or writes a file, is not success: plain stdout is not a result
contract, and a child's exit code is not the direct child's.

For a single terminal wake-up, use `await <id> --content` (add
`--ignore-attention` only when intentionally waiting through intervention).
For a durable callback, use `subscribe create --execution <id> --kind terminal`
with an explicit destination after reading `help subscribe`. Callbacks carry
metadata only: deduplicate by `event_dedupe_key`, then read `result <id> --content`.
Delivery is
at-least-once, so deduplicate by the full event key. A receipt proves delivery,
not successful work.

For several executions at once, label them with a shared prefix (labels are
lowercase `[a-z0-9_.-]`, never `/`; for example `two-lane.<lane>` or
`card-<handle>`) and wake on the first one with
`await-any --label-prefix <prefix> --timeout <duration>`; it exits like `await`
(0, 9, 10, 11, 12, 13), names the execution in `execution_id` and
`matched_kind`, and acknowledges that logical execution and its recovered
turns locally. It skips pending OpenCode recovery, and a label selector
matches the logical execution once. Remote forwarding
rows are polled over SSH after closing the journal: at most 8 concurrent
probes, 3s per probe, and 4s per remote status scan (plus up to 2s SSH pipe
cleanup), bounded by the wait deadline. Budget-limited scans resume interrupted rows before the remaining
tail, so each row eventually gets a full probe window; `pending_matches` and oldest-trigger ordering cover observed matches.
Unchanged polls back off to 4s. Selectors accept at most 256 executions; a prefix
counts all matching rows, including acknowledged rows. An oversized prefix
returns usage with `candidate_limit` before SSH; narrow it or use explicit IDs.
Per-host probe failures become warnings naming the local row, remote identity
and per-id `await` argv, and never hide an observed winner. Probes keep retrying;
only when no winner exists at the wait deadline do remaining probe failures
return an error. `--no-timeout` keeps retrying until a winner or cancellation.
Once a terminal is observed, its collection uses the journal-busy budget
independently of the state-wait `--timeout`; parent cancellation still applies.
Integrity conflicts use the remote/local `observation.observed_at` as
`trigger_at`, falling back to `updated_at` for older evidence, so `--since`
can resume after new conflicts without losing them behind an older state time.
A current journal-scan failure takes precedence over retained probe errors.
Only the winning terminal is collected through remote await/result; this acknowledges
its remote result even with `--no-acknowledge`, which suppresses the local
stamp. Other remote matches remain uncollected. The supervisor skips remote
forwarding rows; use await/await-any to observe them. Loop until
`pending_matches` is 0, passing the last `trigger_at` as `--since` to move past
attention. For a durable fan-in callback use
`subscribe create --label-prefix <prefix>`; it covers executions launched later
but does not backfill earlier events. Do not wrap `delegate` in a retry loop
for `journal_busy`: launch and wait commands already retry for
`--journal-busy-budget` (default 120s for run, delegate, dispatch, continue,
await, await-any, result, reconcile and steer). A managed supervisor is required only for cross-restart
delivery and must not be silently installed as a new service.

Permission-granting native flags remain explicit on expert `run` argv. `delegate`
applies Cursor `--force`, the Codex bypass, Claude Code
`--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP permission approval only from
`delegation.unattended_coding_permissions`, and never on read-only access.
Consult `agentctl config doctor` for advisory operator preferences: pass Cursor
`--trust` on expert `run` when that exact authorization is present, otherwise preserve the
native trust prompt. Never infer authorization for force/yolo, sandbox changes,
or MCP approval on `run`. For Cursor, omit `--mode` for normal Agent work, use
`--mode ask` for bounded read-only Q&A, and avoid `--plan`/`--mode plan` because
Cursor's one-shot plan completion is not reliably represented; agentctl rejects
it unless `--allow-unreliable-result` is explicit. `run --no-store-result` is
also an explicit acceptance that delegation may have no retrievable answer.

For automation that needs stronger answer guarantees, inspect
`agentctl help result` and use `--require-result-source assistant` and/or
`--min-result-bytes`. These are caller-selected assertions, not universal
quality heuristics.

If an operation returns `diagnostic_code=journal_busy`, retry the same agentctl
invocation with bounded backoff. Do not silently fall back to a raw native CLI:
that changes process-group supervision, journaling, callbacks, and result
recovery. Keep structured-output requirements exactly as reported by
`required_argv`.

## Promotion and shared context

Dispatch and promotion are explicit remote mutations. Inspect `agentctl help
dispatch` or `agentctl help promote` and plan unfamiliar authority selections
before creating or recovering a Multica issue. Dispatch starts new routed
Multica work; promotion links an existing direct execution to durable follow-up.
Promotion links work; it does not move or copy the native session.

Use `agentctl help knowledge` and `agentctl help context` for deterministic
shared context. Never compile credentials, raw prompts, transcripts, harness
databases, worktrees, or unreviewed private logs.

Use `agentctl help skills` before personal skill reconciliation. `skills plan`,
`status`, `doctor`, `update --plan`, and `skills source rebind --plan` are
read-only. `skills update` fast-forwards the independently selected Skill Hub
and replaces only unchanged marker-owned copies. A remote or ref conflict names
its reason. `skills source rebind --apply --expected-digest` changes only the
remote after the pinned commit is an ancestor of the configured ref. Local edits
remain drifted for `skills diff`, plan-first `restore`, or plan-first
`propose`; publication is always separate. The embedded
`agentctl-portable` skill is bootstrap-owned and cannot appear in a Hub pack.
Multica skill installation remains authority-owned and must be advertised by a
reviewed runtime-bundle installer.

## Identifier and privacy invariants

Use full typed six-word IDs for mutations. Display labels and prefixes are not
mutation targets. Portable URIs contain typed aliases, not credentials, native
UUIDs, or local paths. Status, events, and callbacks remain metadata-only.
A failed native turn adds a bounded failure reason (category, fixed message of
at most 200 characters, native code) to status, result, and a failed
`delegate --wait`. Only explicit per-harness signals prove retryable capacity.
ZCode provider code `1308` and parsed HTTP `responseStatus: 429` qualify and may
include the provider reset time. OpenCode's structured numeric `error.status: 429`
also qualifies and records attempt/delay/provider-type metadata on `rate_limit`
in `status` and `await` outcome details. Its failure message identifies HTTP
429 and advises waiting before retrying with the same model. A bare native/provider code `429` is not HTTP
evidence. Authentication is classified before capacity; generic usage-limit,
quota and rate-limit wording is `quota_exceeded`. Raw stderr transcripts and
request/trace identifiers are not stored. Explicit `result` is the supported
final-answer read path.

Native failures expose only content-free `failure.stderr`: an allow-listed
`code`, a `hash` containing the first 96 bits of SHA-256 (`sha256:` plus 24 hex
characters), and `bytes` for the first nonempty scanner line without its newline.
Only the first 4096 bytes are classified against fixed patterns; unknown lines
are `unclassified`. Failure messages are fixed templates, never arbitrary or
pattern-redacted stderr. Stderr is not an answer source. Legacy
`message_source: stderr` markers do not authorize text and are omitted on reads;
new writes omit them. Existing private diagnostic files are unchanged; no new
raw-stderr storage is introduced. Codex `server_overloaded` or the exact sentence
"Selected model is at capacity. Please try a different model." is retryable
capacity; negated, incidental, or extended wording is not. Missing answers
record `unavailable_reason` as
`native_answer_missing` or `multica_result_route_unavailable`.

New generic-process clean exits without a structured result are failed with
`result_extraction_failed`. Explicit result metadata points to a private,
mode-0600 `failed-output-<execution-id>.txt` file beside the journal, containing
at most 64 KiB of stdout, with `output_truncated` when needed. A capture failure reports
`output_capture_error: output_capture_failed`. These are diagnostic cache files,
not verified answers. Each journal directory
retains at most 128 files (8 MiB), evicting the oldest by modification time
first, including uncollected diagnostics. A pointer may therefore be missing.
`data cleanup --plan` includes sibling filename, byte count, and SHA-256 in the
reviewed digest; apply removes those files before their records. Missing files
need no removal. A cache lock serializes capture, eviction, and cleanup apply.
`--no-store-result` disables capture. Existing records are not reconciled.

Journal cleanup plans select at most eight executions and 128 events per
execution, using short paged reads with the journal closed between pages.
Review the digest, apply it, then review a fresh plan while `has_more=true`.
An eligible `partial=true` removes only selected event triples; identity,
outcome, terminal event and highest sequence remain collectable until a final batch. All
lineage-linked executions and uncollected results remain protected. Apply
rechecks protections per commit; a busy journal, cancellation or new reference
can stop after committed progress, reported as `cleanup_progress` on the error.
Re-plan before retrying. Replayable artifact/acknowledgement events keep their
dedupe records until the execution is removed; only terminal-rejected kinds are
pruned in partial commits. `cleanup_final_batch_too_large` protects candidates
whose metadata or replayable events exceed a final batch; later candidates can
still progress. `has_more` probes for a selectable tail; an entirely deferred
tail does not promise another batch. Manual cleanup leaves compact request-key
refusal tombstones (`replay_tombstones`), retaining no plans or answers. Same-key
retries fail with non-retryable `conflict` (exit 8), diagnostic
`execution_replay_expired` and the original execution ID; changed inputs still
conflict. Use a distinct key for deliberate new work. No physical compaction occurs.
Data commands preserve their contention allowance, including busy budget zero,
while checking cancellation between short lock polls.

Only the running supervisor performs automatic retention: one small batch per
five minutes, acknowledged terminal lineage-free records older than 14 days by
default. Set the host-local config `journal.retention.enabled=false` to disable
it or `journal.retention.days` to change the cutoff (1–3650; zero means 14).
Git source sync preserves `journal` and `bootstrap` and excludes both from drift.
After upgrading a host with legacy host-local drift, run
`agentctl config source update` to migrate state while preserving local policy.
Bundle-owned edits still conflict; `config source restore` is the offline
alternative that restores pinned bundle values. Status/doctor never migrate.
Policy reloads each maintenance pass. Each pass has a 30-second deadline;
completed scan pages resume after a timeout unless an intervening write invalidates
the proof. Unchanged completed generations skip the scan, except when the
cutoff ages in a terminal, a subscription expires, or external protections change. Deferrals appear on
stderr and in supervisor `last_maintenance_error` with the failed pass timestamp
`last_maintenance_error_at`; cadence skips do not refresh it.
Request-key/immutable bindings, source-bound records (including Multica), ANX run
links and unexpired paused subscriptions are protected. ANX stamps commit before
spooling/sending links and protect manual cleanup too. Unacknowledged pre-tracking
results are kept automatically; manual plans report `pre_tracking_unreconciled`.
Inventory and supervisor recovery release the journal between pages; listings are
advisory across pages. Await-any prefix scans and acknowledgement reads are
paged too. Pending-outbox scans are read-only. Native and Multica authorities are unchanged; no read-only CLI
runs maintenance.

ZCode's existing `--mode yolo` bypasses ordinary permission prompts but retains
native always-ask checks (verified in 0.16.9); it reports `permissions: constrained`
regardless of the coding grant. The label does not change its argv or assert
sandbox isolation. OMP remains an expert compatibility adapter; current host
preferences, rather than its presence in the adapter inventory, decide routing.

## Unattended launch audit and Hermes

Codex delegate recipes add `--skip-git-repo-check`; read_only also adds
`-c approval_policy="never"` so denied tools return inside the native turn.
Older/expert trust failures report `codex_git_repo_check_required`.
Native approval/permission attention carries a diagnostic and repair action:
inspect attention evidence, cancel the parked run if appropriate, review native
policy, and retry with a new request key. Waiting cannot approve a native prompt.
OpenCode --auto and ZCode yolo retain native checks; their complete headless
approval behavior is unknown. Do not infer broader grants from permission labels.

Configured Hermes preferences support exact models (for example
`{"harness":"hermes","model":"glm-5.3-flash"}`). The recipe uses
`hermes chat --format stream-json --model MODEL --query-file -` with managed
stdin closed after the query. Reasoning maps to `--reasoning`; service speed
and read_only are refused. The coding grant adds `--yolo`, with permissions
still constrained. Only successful terminal `result.text` is an answer;
text deltas, tool output, stderr and late failed process exits are not answers.
Continuation uses `--resume` without model, reasoning, yolo or other creation
overrides. Provider-backed success and resume are not verified on the audit host;
resume is degraded and interrupt steering unavailable. Do not add `--run-budget`
from help alone: the installed gateway rejected it. `recent --summary` includes
`by_model` from recorded resolved models, with `unknown` otherwise, and
`token_usage_by_model` for numeric usage actually recorded on executions;
`saturated: true` marks a counter that exceeded the exact-total bound.

## ANX run links: label work to a card

When a run works on an Agent Nexus card, label it with the typed label
`anx.card.<slug>` (or pass `--anx-card card:<slug>` on `delegate`/`run`, which
adds the same label). If `--anx-card` rejects a ref that the ANX CLI confirms,
use `--label anx.card.<slug>` for that confirmed card: it records the same
contract. Registration still requires canonical ANX catalog confirmation.
Labeled runs register with ANX automatically,
best-effort, and never block or fail: a `running` registration spools at
launch, and at terminal state agentctl reads the stored outcome through the
journal's read-only accessor (never `agentctl result`, which acknowledges
collection) and enqueues an allowlisted record. A detached worker registers
sessions/participation where available and an idempotent card message containing
the durable ID `agentctl://<origin_host_id>/<exec-id>`, state, outcome and typed
PR/issue or 40-hex commit evidence. Models must match the reviewed catalog
or become `other`. Labels and raw request keys stay local. Card refs must be
ANX-confirmed, and request keys leave only as host-keyed hashes. Slugs are 1–64 lowercase
letters/digits/hyphens with credential shapes rejected.

Run-link fields require generated provenance, catalog membership or an
authoritative source. Free-text summaries, JSON result lines and result-text
evidence extraction are absent. Only explicit typed outcome evidence is
eligible; current adapters do not emit it. Under David's 2026-10-24 ruling,
an empty `anx.run_links.allowed_orgs` allows any owner; a non-empty list restricts
repository metadata and PR/issue evidence to those owners. Registrations send
the run's working directory (`cwd`) and local origin `repository` host/owner/name
for any remote host. PR/issue evidence must match that origin's owner/repository.
Remote URL userinfo is stripped before parsing, and credential-shaped fields
are dropped independently. Credentials and prompt, transcript or answer text
never go out. Numbers must be positive; commits are 40-hex SHAs.
Registration v5 adds `cwd`/`repository`; v4 spool entries retain their existing
typed evidence under the same validation and origin checks.

Card labels stay local. The outbox contains no candidate refs. Delivery first
fetches the selected ANX workspace's canonical card catalog, without sending
candidate slugs, then matches locally and caches confirmed coordinates for the
batch. Failed checks grant no authority from an old cache. Prefix/entropy
checks are per substring/window and never authorize a field by themselves.
Native fingerprints remain principal-private. Multica dispatch queues start
registration and await queues observed terminals; supervisor-only observations
still need a later await or dispatch replay.

If ANX is unreachable, registrations spool under `<state dir>/anx-run-links`
and retry with backoff in detached workers on subsequent work. Errors are
class enums plus numeric codes; dead letters expire after seven days. Check and force delivery with:

```bash
agentctl anx status   # safe alias, credential-checked spool path and counts (read-only)
agentctl anx flush    # retry delivery now
agentctl anx requeue-dead --dry-run # local-only recovery preview; no ANX calls
agentctl anx requeue-dead           # fill free pending slots; flush separately
```

Explicit `base_url` overrides every workspace alias and is passed without
`--workspace`. Otherwise a persisted run alias wins over host `workspace_alias`,
then ANX's rules for the run cwd. With no run cwd (including Multica), use ANX's
configured default, ignoring the worker's cwd; missing selection retries.
Aliases accept underscores and up to 128 characters, with credential checks.
The worker persists the resolved alias before sending and uses that workspace
for card lookup on every retry. Each send passes
`--as` from its registration adapter, independent of inherited identity markers.
Recovery preserves sequence, payload and request-key hash, resets attempts and
backoff, and never evicts pending entries. JSON counts report `requeued`,
`already_pending`, `already_delivered`, `deferred_capacity` and `dry_run`.
Repeat recovery after flushing when capacity is full; already delivered phases
are skipped. Dry-run creates no files or locks. No automatic dead-letter replay.

A registered outcome is evidence for the card, never acceptance. The raw
native session id never leaves the host; only the `agentctl identity` v1
correlator is registered.

For a stranded native execution whose launcher-recorded process is provably
gone, `agentctl cancel <execution-id> --orphan-if-gone` repairs that exact row
without native cancel. It records `orphaned`/`owner_lost` with kernel identity
evidence. Live processes, active runner leases, foreign hosts, missing launch
identity, and unproven absence refuse without mutation. Never treat `orphaned`
as success or failure. Use ordinary `cancel` for live work and Multica authority.
Supervisor automatic repair additionally requires five minutes without fresh
evidence and proof that the collecting `owner_launch` is gone. Legacy rows
without owner identity remain unknown for explicit operator reconciliation;
wall-clock boot comparisons cannot prove the collector is gone. Linux process
proofs require matching recorded PID and procfs namespaces, attested at launch
and verified at inspection, before consulting a PID. Inherited or hidden procfs
views and legacy Linux identities without `procfs_pid_namespace_ino` stay unproven.
Native event-write errors reap the child and report `terminal_recorded`; if false,
the journal needs repair before it can durably represent the result. Delegate
failures include a native exit code when available and an allowlisted diagnostic
plus fingerprint of the first stderr line, never arbitrary stderr text.
