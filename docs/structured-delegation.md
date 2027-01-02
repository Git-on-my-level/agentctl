# Structured delegation

Available in v0.5.0. The parent agent interprets natural language; agentctl
resolves structured constraints against reviewed configuration and constructs the
native invocation. No roles, LLM router, or fuzzy launch matching is required.
Check `agentctl help delegate` before using an older installed binary.

## Caller recipe

1. Extract only the user's explicit harness, model family/version, host, and
   settings. Settings live inside the selector (`selector.settings`), never at
   the request top level. Leave unspecified fields absent. Keep task text in the
   prompt.
2. Write a request with a stable key for this logical task. Inspect `--plan` when
   useful; it is read-only, can probe the executable version, and reserves nothing.
3. Inspect `requested`, `resolved`, and `provenance`. Use `--wait --content` for
   exact answer text where supported. [Cloud collection](#explicit-cloud-delegation)
   depends on the harness. Claude Cloud confirms submission only.
4. Retry the same key and inputs after an uncertain response. Existing work is
   recovered, never relaunched. Use a new key only for a deliberate new task.

```json
{
  "schema_version": 1,
  "request_key": "review-change-01",
  "selector": {"harness": "cursor", "family": "grok", "version": "4.6"}
}
```

```sh
agentctl delegate --request-json '{"schema_version":1,"request_key":"review-change-01","selector":{"harness":"cursor","family":"grok","version":"4.6"}}' --prompt-stdin --plan < task.md
agentctl delegate --request-file request.json --prompt-file task.md --plan
agentctl delegate --request-file request.json --prompt-file task.md --wait
agentctl delegate --request-file request.json --prompt-file task.md --wait --content
```

Choose exactly one request source (`--request-json` or `--request-file`) and
one prompt source (`--prompt-stdin` or `--prompt-file`). Both request sources
accept the same strict JSON up to 64 KiB. Switching sources preserves the
request digest and replay identity for equivalent inputs. Inline JSON is visible
in process arguments and may enter shell history. Use it for public selector
and key metadata only. Request files must be regular non-symlinks, so use
`--request-json` in place of shell process substitution (`<(...)`). Prompt files
must be regular non-symlinks within `--cwd` and at most 8 MiB.
Invalid source combinations exit 2. Unknown, duplicate,
case-aliased keys, nulls, empty strings, control characters, invalid UTF-8,
oversized strings, and trailing JSON fail before probing or launch.
The request schema is [delegate-request](../schemas/delegate-request.schema.json).
Metadata fields are public operational metadata; never put secrets in selectors,
keys, or labels. The journal retains the request key for retries. Prompt bytes are not journaled.

## Natural language stays with the parent

| User wording | Selector |
| --- | --- |
| `grok` | `{"family":"grok"}` |
| `grok 4.6` | `{"family":"grok","version":"4.6"}` |
| `cursor grok` | `{"harness":"cursor","family":"grok"}` |
| `cursor grok 4.6` | `{"harness":"cursor","family":"grok","version":"4.6"}` |
| `use Grok version 4.6 through Cursor` | `{"harness":"cursor","family":"grok","version":"4.6"}` |

These are interpretation examples, not a permutation dictionary. A version is a
string, never a number or range. Preserve explicit speed/effort inside the
selector, under `selector.settings`; do not fill omitted fields from memory. At
least `family` or exact native `model` is required, or a configured pool may be
named. Host aliases match exactly; remote native delegation forwards over SSH to
the configured host.

## Reviewed configuration

Add metadata to the existing profile; there is no separate role registry:

```json
{
  "route": {"this_host": "workstation"},
  "agent_preferences": {
    "mode": "advisory",
    "preferred": [
      {"agent":"cursor","family":"grok","version":"4.6","model":"cursor-grok-4.6-high","speed":"regular","default":true},
      {"agent":"cursor","family":"composer","version":"2.5","model":"composer-2.5","speed":"regular","default":true}
    ]
  }
}
```

This is a profile fragment, not a complete config file. Omitted host or the reserved `local` selector uses this machine;
`route.this_host` optionally supplies its configured name. `adapters.<harness>.executable` selects an
optional exact executable. Existing `use_for` entries with `alias:` provide
explicit family aliases for compatibility. Versions are explicit metadata;
agentctl never infers them from model slugs. Old configurations remain valid.

`delegate` treats preferred entries as its allowlist even when `run` preferences
are advisory. An omitted family/version may remain absent if the matching entry
has no metadata. Explicit constraints must all match; a default only breaks a tie
among compatible entries. Multiple compatible tuples without one unique default
return bounded candidates and `ambiguous_reference`. Case/outer whitespace
normalization is deterministic (native model IDs remain case-sensitive); there is no substring or edit-distance match.
Catalog order never selects a winner. Alias matches cannot discard version,
harness, model, or settings constraints.

Workspace trust is a separate grant: `delegation.cursor_workspace_trust: true`
on the profile adds Cursor `--trust` for both coding and read-only recipes.
Read-only Cursor delegation refuses before launch with `workspace_trust_required`
without this grant, even if the directory was previously trusted. A model alias or
allowlist entry never grants it. Unattended coding permissions are a second
grant, disabled by default: `delegation.unattended_coding_permissions: true`
adds Cursor `--force`, Claude Code and Grok Build `--permission-mode
bypassPermissions`, OpenCode `--auto`, and Devin ACP one-operation permission
approvals on coding launches (the default `settings.access`). Codex coding
delegates stay in the `workspace-write` sandbox and explicitly set
`approval_policy=never`, regardless of this grant. In a verified linked Git
worktree, the coding plan adds `--add-dir` for the common Git directory and
any separate worktree Git directory outside it. This allows commits and
grants writes to shared repository metadata, including refs and objects.
Ordinary checkouts and read-only delegates receive no extra directories.
An approval wait is watched
for ten minutes before cancellation and parent-visible failure. Read-only
Codex uses `--sandbox read-only -c approval_policy="never"`; read-only launches
never receive coding permission flags.
ZCode read-only (reviewed for ZCode CLI 0.17.0 only; any other version
refuses with `zcode_read_only_unavailable`) layers every control the CLI
offers, because none is sufficient alone. `delegate --plan` and fanout
preflight return that decision as `launch_constraints` and refuse when the
launch would refuse. Do not restate the file list. The controls are: `--mode plan` (Bash still runs in
plan mode); `--disallowed-tools=` naming every built-in tool that writes,
executes, spawns, messages or reaches the network; a private empty `HOME` per
launch, so user-level hooks, custom commands, plugins and settings never load
(the provider config the host launcher would choose is passed by absolute
path); and a reviewed `<cwd>/.zcode/config.json` turning plugins, MCP,
subagents, skills, memory and hooks off, since ZCode seeds its official plugins
(including a JavaScript REPL exposed as an MCP tool) even into an empty home.
Only Read, Glob, Grep, TodoRead, ReadSessionContext and AskUserQuestion remain;
AskUserQuestion and ExitPlanMode fail headless. Inheritance of `ZCODE_*`, `OTEL_*`,
`NODE_*`, `ELECTRON_*`, `DYLD_*`, `LD_*` and npm config variables is deny by
default: each inherited one is blanked unless agentctl sets it, so nothing can
preload code into ZCode's Electron-as-Node process. Storage, the session DB, logs (except the activity log directory this agentctl process itself created
for the launch; a caller-supplied one is never kept), the mailbox and the XDG directories live inside the
isolated home; messaging and model telemetry are off; `PATH` is system-only and the
temporary directories are inside the home, because Read hands PDFs to Poppler
from `PATH`, which writes temporary files (ZCode bundles its own ripgrep); and the provider config
is copied into the home, since ZCode may rewrite the file it is given while
reading it. The launch refuses
(`zcode_read_only_unavailable`) when the prompt starts with `/` after any
Unicode white space or format character (ZCode expands a leading command, which
can run shell lines before the model); when the executable is not an absolute
path; when the working directory is not a canonical path free of symlinks;
when `zcode.json`, `.zcode/config.json` or `.env` exists in the working
directory or any ancestor (project configs merge from the repository root and
can define hooks; ZCode loads the nearest `.env` upward, which can redirect its
settings); or when `.zcode` is a symlink. The profile is created no-clobber and
no-follow just before launch. After the child is reaped it is moved to an
unused random name and deleted only if it is still the same file (by inode)
with the reviewed bytes; anything else is restored or left in place. The
isolated home is then removed. Known residual: at startup ZCode
runs fixed, read-only `git` queries (rev-parse, status, log, config) to
describe the working directory; prompt text cannot change their arguments, and
the environment disables optional index locks, user and system git config,
terminal prompts and `core.fsmonitor`. A process concurrently rewriting the
working directory or its ancestors during the launch is out of scope. Expert `run`
never applies any of this. Claude Code
(`claude` or `claude-code`) refuses `read_only` with `access_unavailable`: no
reviewed mode guarantees blocking edits and shell writes in `--print`. Coding
launches report `permissions: constrained` without the grant and add no permission flag. With the grant they report `permissions: full` and pass `--permission-mode bypassPermissions`, which skips prompts. See the native
[permission-mode contract](https://code.claude.com/docs/en/permission-modes). Devin
refuses `read_only` with `access_unavailable`: ACP read-only enforcement is
unverified. Devin uses `devin acp --model <configured-model>` with stdin prompt
delivery. ACP rejects invalid UTF-8 before admission; it never substitutes JSON replacement characters for task bytes. Its plan records `AGENTCTL_DEVIN_ACP_APPROVE=1` with the grant and `0`
without it. Permission denials emit attention and prevent successful completion.
OpenCode `--auto` reports `permissions: constrained` because permissions that are
explicitly denied remain denied. OpenCode `read_only` is unavailable rather than
asserting an unverified enforcement mode. Harnesses without a reviewed unattended
permission recipe are labeled `permissions: unsupported` and are not given an
inferred flag. Expert `run`
never reads either grant. Without an explicit `--adapter`, expert `run` and
fanout infer native adapters, including `generic` / `generic-process`, from
configured executables in the selected profile. If no implicit profile resolves,
built-in executable-name inference still applies; an explicitly requested missing
`--profile` fails.
Exact or resolved paths (including symlinks and PATH lookup) outrank basename
matches; built-in executable names are the fallback. Conflicting equal-strength
matches across harnesses return `run_adapter_ambiguous` before launch; use an
explicit `--adapter` (fanout child `adapter`) to resolve them. Native argv remains
unchanged. Review both grants before enabling them.

## Plans, replay, and results

New plans expose the exact native argv without prompt bytes, delivery mode, adapter
preflight, tuple, configuration SHA-256, and defaulted fields. Plans for an existing
key return the frozen admitted recipe with `source=frozen_admission`; they do not
repeat preflight or claim current eligibility. Plan and wait flags cannot be combined. The nested native
preflight describes prospective launch effects; local plans write no state
and trigger no automatic maintenance. A remote delegate plan stages its bounded
selector request in a fresh private directory under remote TMPDIR, then forwards
--plan without journal admission and removes the directory after that step;
the response discloses transport.request_staged and external_side_effect. Health probes establish invocation support,
not provider authentication or observed model identity. Admission rechecks support.

The nested preflight also reports the `steer` capability negotiated for that
exact argv. Claude Code is launched with streaming input (`prompt_delivery`
`stream`), so a delegated Claude Code session takes `agentctl steer` without
being interrupted. Codex is steerable by interrupt and resume. Other harnesses
report `steer` unavailable with the reason. See [Steering](steering.md).

After a delegated execution completes, `agentctl continue <id>` sends a
follow-up turn to the same native session using this frozen recipe. The result
of a completed, resumable delegation carries that as a `next_action`. Explicit
`continue --mode carry_forward` starts a fresh round with the prior stored answer
for any eligible native delegation; it never implies native resume. See
[Follow-up turns](follow-up-turns.md).

Request keys are scoped to the selected profile in this host-local journal.
The semantic digest includes the normalized selector, prompt digest, canonical
working directory, requested authority, timeout, and sorted labels. Wait/content
and result assertions are collection options and may change on replay. Changed
semantic inputs with the same key return `conflict`. Configured defaults and
executable changes cannot redirect existing work: replay recovers its frozen
binding before resolving the current catalog. Valid current config is still
required. Concurrent same-key admissions launch at most once. Missing/expired
owner evidence is reported as unknown; it never authorizes another launch.
FAILED/CANCELLED replay reports `replayed: true` and a deliberate new-key retry
action, including in `--plan` and `--wait` errors; it never relaunches.
A reused local native queue reservation also reports this marker on exit 13
when reconciliation proved the recorded owner gone and committed an aborted
admission before grant. For a stale queue, inspect `agentctl status <id>` and
use `agentctl cancel <id> --orphan-if-gone` on its origin host. Repeat the
original request with `--wait --explain`. Only a marked replay signals that
a new key can be used. Lease expiry alone, including an orphan recorded
without a worker identity, leaves the outcome unknown and unmarked.
Deleting the journal also deletes replay protection. The immutable delegation
binding and private prompt-free native recipe are retained in the existing idempotency graph so older supervisors
rewriting execution projections cannot erase it; retention removes both copies.

Native execution is foreground-owned by default. Use `--detach` for a separate
owner that survives parent exit, then `await <id> --content` to collect once.
Detachment does not promise reboot recovery and cannot be combined with `--wait`.
See [the generalized lifecycle contract](generalized-lifecycle.md) for admission,
receipt-loss recovery, and native/Multica boundaries. Without `--detach`, even
without `--wait`, the initial call
owns the native run until exit; a concurrent replay can return a running receipt.
For native answer-producing runs,
`--wait` additionally enforces successful completion, retrieves content, and marks
collection only after delivery. It fails on attention, failure, cancellation,
unknown state, unavailable content, or an empty answer. Optional assertions are
`--require-result-source <source>` and `--min-result-bytes <n>`. A returned answer
is not proof of task correctness or external acceptance. Stored results remain
bounded by the existing native result contract.

`--timeout <duration>` bounds a new execution. Only labeled OpenCode reviews have a default. Existing
runs retain their original deadline. `--label <name>` may repeat up to 16 distinct
labels. `--authority` accepts `auto`, `native`, or `multica`; this release supports
native local launches only. Task contracts and external
`--context-file` are not yet supported by this command. Use live help for the
existing expert `run`, `fanout`, or `dispatch` interfaces when those are needed;
do not automatically weaken a failed structured request into an expert launch.

## OpenCode reviews

Use `{"pool":"review"}` or select an explicit model and label the delegation
`review` or end a label in `-review` (case sensitive). This works without `--work`.

```sh
agentctl delegate --request-json '{"schema_version":1,"request_key":"review-api-01","selector":{"model":"morph/morph-dsv41flash-1214"}}' --label api-review --prompt-file review.md --wait
```

The native owner applies a 15-minute execution budget shared across automatic recovery attempts.
An explicit `--timeout` overrides it. Queued work starts its budget at admission.
`--plan` shows the effective timeout without creating a log. The policy applies
to foreground and detached OpenCode delegates, including on the target host
for SSH. Other labels, family or other pool selection, expert `run`, and Multica
dispatch keep their usual behavior.

After the process exits, an unclassified `native_execution_failed` with kind
`unknown` can trigger one fresh launch with the original prompt and pinned
provider/model. Cancellation, deadline expiry, recognized failures and
Multica-owned tasks skip this retry. The native owner needs the original
in-memory prompt and an active recovery claim. Replaying the request key
recovers the same logical execution. Automatic rate-limit and final-answer continuations
inherit review diagnostics and share the single unknown-failure retry.
`recovery_chain` lists physical executions
in order. Each keeps its reported token usage for `recent --summary`. The
last attempt determines the result and exit status.

`status`, `await-any` and failure details expose `review_log` for the current attempt.
Use the execution host to read the private (0600) JSON Lines file beside its
journal. Each attempt has its own file. The first record gives the execution
ID and deadline. OpenCode runs with `--print-logs --log-level debug`. The owner
writes up to 1,024 timestamped events as they arrive, including step boundaries,
recognized log levels and services, and allowlisted error phrases and codes.
Unrecognized message text is redacted. The exit record gives elapsed time, last observed output time
in milliseconds from launch, stream byte counts, exit code, fixed diagnostic
classes and a timeout hint when detected. A gap measures silence in the
observed streams. It cannot establish a provider idle timeout. The log
excludes raw output, prompts, arguments and environment values. Remove old
logs separately from journal cleanup.

For a large diff, start with `git diff --stat BASE HEAD` and group related paths
by component. Give each reviewer the same fixed base and head commits, a
distinct request key, and a narrow scope such as `git diff BASE HEAD -- src/api tests/api`.
Include related tests and interfaces together. Split a large file by function
or hunk. Ask a final reviewer to check cross-component interactions and
deduplicate findings by file and line.

## Capacity pools

A pool lets `delegate` choose an account from plan usage, so a caller can ask for
work rather than for a model. Request it with `{"pool":"work"}` in place of a
family or model. Pool requests refuse harness, family, version, model, speed and
effort. Combining `selector.pool` with `selector.model` exits 2 with
`pool_conflict`, even for a matching model. For a known local pool,
`error.details.configured_models` lists its models. Omit `selector.model`
or choose a pool configured for the desired model and supply only that pool.

A family or model request is also routed through a pool when its resolved
harness and model appear in exactly one pool (or in several pools with
identical candidate lists and the same effective policy, which choose alike;
the first by name is recorded) and every candidate of that pool runs that harness and model. The account is then chosen by capacity exactly as
if `selector.pool` had been given, and `capacity.inferred_from` records `model`
or `family`. The stored selector is the request as written. Otherwise the
request keeps its catalog resolution and the default executable:

- no pool runs the model: nothing changes and nothing warns;
- several pools with different candidates or policies run it: warning
  `capacity_pool_inference_ambiguous` lists them;
  name `selector.pool` to choose;
- the one pool also runs other models, the request pins `settings.effort`,
  `settings.speed`, `family` or `version` that a candidate resolves differently,
  or no candidate resolves through `agent_preferences`: warning
  `capacity_pool_inference_conflict` with `pool`, `reason` and `field`.

A remote delegation forwards the request unchanged, so the remote host infers
from its own pools and its receipt carries the choice. `continue` reuses the
recorded launch plan, so a follow-up turn stays on the account holding the
session.

agentctl never measures usage or calls a provider. Another tool publishes a facts
file (`schemas/capacity-facts.schema.json`), and agentctl reads it at launch:

```json
{"schema_version":1,"generated_at":"2026-11-01T09:00:00Z","accounts":[
  {"id":"account-a","windows":[{"name":"weekly","used_ratio":0.4,"resets_at":"2026-11-05T00:00:00Z","observed_at":"2026-11-01T08:35:00Z"}]}
]}
```

Pools live in the profile. A candidate must also resolve through
`agent_preferences`, so a pool can't widen the reviewed allowlist. `executable`
selects that account's launcher, which owns its authentication:

```json
{"capacity":{"file":"/var/lib/capacity.json","max_age_seconds":3600,"pools":{
  "work":{"candidates":[
    {"harness":"codex","model":"example-model","account":"account-a"},
    {"harness":"codex","model":"example-model","account":"account-b","executable":"/usr/local/bin/codex-b"}
  ]}
}}}
```

Both policies use only the windows named in each candidate's `windows` list
for freshness, eligibility, exhaustion and ranking. An omitted or empty list
includes all reported windows.

The default policy, `drain_before_reset`, checks each included window. Its
projected usage is the used ratio plus local launch debits plus `expected_cost`
(default 0.01). The candidate is eligible when every projection is at or below
`1 - epsilon` (default epsilon 0.03). Drain eligibility and pressure ties use
exact arithmetic on the shortest decimal representation of each parsed ratio.
Among eligible accounts, take each account's
latest upcoming `resets_at` and pick the earliest of those times. Equal times
favor lower pressure on that latest window, then configured order. When several
windows on an account share its latest reset, the highest pressure at that reset
breaks the account tie. Known usage without an upcoming reset ranks next, then
unknown usage. Within those groups, lower pressure wins and ties keep configured
order. The recorded reason is `drain_before_reset` when the choice has an
upcoming reset, otherwise `configured_order`.

Pressure is usage plus `launch_debit` (default 0.02) for each local pool execution
still running or completed after that window's `observed_at`, or `generated_at`
when `observed_at` is absent. A window past its reset counts as empty with no
known next reset. Its reset also retires debits for work completed at or before
the reset when the observation predates it. Without a usable observation,
running work and completions within `max_age_seconds` still count.

Set `capacity.policy` or `capacity.pools.<name>.policy` to `soonest_reset` to
restore the legacy rule. A pool policy overrides the profile. The legacy rule
uses the reset of the highest-pressure window (choosing the earlier reset when
window pressures tie). It requires at least 5% headroom below the candidate's
`switch_threshold`, the profile threshold, or the default of 0.95, so pressure
up to 0.90 is eligible by default. Candidate `cutoff_exempt` and `switch_threshold`
apply only to this legacy rule. The `epsilon` and `expected_cost`
settings are profile-wide. When the drain policy bypasses explicitly configured
legacy limits, it warns `capacity_policy_overrides_limits` with the account and
the affected settings. Keep the optional keys out of configs shared with
older binaries that reject unknown keys.

If the facts path is unset or the file is missing, stale or invalid, the default
policy uses `soonest_reset` for that launch and warns `capacity_facts_unusable`.
Facts older than `max_age_seconds` (default 3600) are stale. An included window
with a stale observation or one more than five minutes in the future also
triggers legacy selection (`capacity_window_unusable`), which ignores that
observation. A failed journal scan triggers legacy selection without launch
debits (`capacity_recent_launches_unread`). If every candidate is over its limit,
the account with the lowest maximum pressure runs with reason `all_over_threshold`
and warning `capacity_all_over_threshold`.

Paid credits are a fallback. A fresh included window at `used_ratio` 1.0 or more
marks the account exhausted. While another account has room and is eligible,
the exhausted account reports `eligible: false` even with `cutoff_exempt`.
When all candidates are over their limits, accounts with room rank first, so launch
debits cannot push work onto an exhausted account. The refusals are an unknown pool name
(`delegate_unknown_pool`) and no candidate matching the allowlist
(`delegate_pool_no_candidate`).

Plans, results and the execution record carry `capacity`: the pool, account,
effective mode, reason, facts status and age, and each candidate as it looked.
In drain mode, `considered` shows the highest-pressure window under `window`
and the projected usage ceiling under `threshold`. `cutoff_exempt` describes
the exemption applied by the effective policy. A plan's choice is
advisory, since launch chooses again. Replaying a request key returns the original
choice, and `continue` keeps the frozen launch plan, so it stays on the account
holding the session. The stored selector is the resolved harness and model, so an
older binary can still read the record after a rollback.

Recent launches come from this journal as of the selection scan. Other hosts'
launches appear once the facts catch up. Account selection happens at launch.
Following a provider limit error, later launches still select using the
published usage and local launch debits.

## Host load admission

The [host load gate](fanout.md#host-load-and-portable-work) can hold local
launches before provider admission. While waiting, `status` reports
`admission.host_load` with the last published five-minute load, the exclusive
release threshold and the polling interval. The owner checks every 250 ms.
An explicit `await --timeout` that expires during this wait exits 9 with
`admission_wait` and leaves the owner in the queue.

## Provider admission for native OpenCode

An enabled [provider bucket](adapters.md#opencode-provider-admission) queues
matching native `delegate`, `continue`, `run`, and fanout launches before
starting OpenCode. Matching uses the explicit native model argument.
`AGENTCTL_ADMISSION_PRIORITY=interactive` puts a new launch ahead of background
waiters. The launch records priority independently of the request key and
labels. Agentctl strips the variable from native child processes.

A queued execution appears as `state: starting` with `admission.phase: queued`,
its bucket, priority and position once enqueued. Detached receipts can report
`launch_status: queued`. Use `status` or `recent` to see progress, and `cancel`
to remove a queued launch. `delegate --wait` and `await` follow a live queued
owner. `--timeout` starts when the execution receives its slot, including a
counted lease granted at `max_wait`, or proceeds because the slot state is
unavailable. `await --through-execution-deadline`
waits for that deadline to be assigned. A collector's explicit await timeout
still measures collector wait. A keyed replay reuses the recorded execution.
Queued native work is owned by its agentctl process and does not resume after
owner death. When a recorded owner is provably gone, recovery records
`owner_lost`. Without a recorded process identity, the supervisor and
`reconcile` can abandon the queue after its observation freshness window plus
10 seconds. Unclaimed detached reservations also get the maximum journal retry
budget plus bounded preflight time. Recovery records `admission_owner_lease_expired` with
heartbeat evidence. If the journal stays busy through the grant-write budget,
the slot is released and the invocation returns its execution ID with
`native_launch_started: false`. The queued row remains available for later
reconciliation. After a grant is recorded, owner loss before the native PID is
recorded leaves the outcome unknown because a child may still be running.
`--plan` reports a matching bucket and priority without opening the slot state.

## Native and Multica boundaries

Use `{"harness":"grok","model":"grok-4.7","settings":{"access":"read_only"}}`
for native xAI Grok Build with a matching preferred entry. A configured
`family` such as `grok` can still select Cursor. Set `adapters.grok.executable`
to override the executable. Agentctl passes the exact model with `-m`,
optional `--reasoning-effort`, `--cwd` and `--output-format json`. It attaches
the managed prompt as the value of `-p`, visible in the local process list.
Explicit service speed is unavailable. Grok starts with `--no-memory` and
`--no-subagents`. Read-only turns use `--permission-mode plan`, allow only
`read_file,grep,list_dir` and explicitly exclude MCP meta-tools. This limits
the model's tools. Native startup hooks and session storage remain under
the host's control. Use a trusted CLI configuration and checkout.

Only a terminal result supplies an answer. Hook warnings are ignored and
`is_error: true` wins over a success subtype. Quota and rate limit failures
map to `quota_exceeded`. Use `continue` after completion to resume the
recorded session with `-r`. Live steering is unavailable.

Cursor, Codex, and Claude Code have recipes for exact requested models and
supported settings. Claude Code passes effort through `--effort` for `low`,
`medium`, `high`, `xhigh`, and `max`; it still has no reviewed service-speed
flag. Its `settings.auto_compact_window` is a launch setting, not a catalog
attribute: it never selects an entry, and other harnesses refuse it. OMP has a structured recipe with explicit thinking but no service-speed
guarantee.
An unsupported setting fails before launch. The resolved tuple describes what
agentctl requested. Native providers can still report opaque or substituted model
identity; this release does not claim model attestation.

Multica remains the authority for durable remote tasks. Its current adapter lacks
a verified final-answer route and settings contract, so `delegate` rejects
explicit Multica requests before creating anything. Existing `dispatch`
retains live exact assignee/runtime binding, authority idempotency, and lifecycle
tracking; there is no local fallback. Multica delegation requires those
missing capabilities first.

## Remote native delegation over SSH

Set `route.this_host` and `route.hosts` as usual. Optional `route.ssh_hosts`
maps canonical host ids to operator SSH destinations (up to 64 entries, ids and
values 1–128 bytes). For example:

```json
{"route":{"this_host":"laptop","hosts":{"studio":"build-host"},"ssh_hosts":{"build-host":"operator@studio-alias"}}}
```

An explicit remote `selector.host` forwards the unchanged selector and prompt.
The remote configuration must recognize that host alias as its own local host.
Pool, account, model, and permission selection use the remote configuration and
capacity facts; no local model/pool probe runs. Omitted host still means local.
The destination defaults to the canonical host id; `AGENTCTL_SSH` overrides the
SSH executable, otherwise it is `ssh` from PATH. SSH owns keys, known_hosts,
aliases and jump hosts. There is no daemon, placement automation, load-based host
selection, worktree synchronization, or version probe.

The same absolute cwd must already exist remotely. For either request source,
SSH sends the JSON over stdin, outside the remote shell command. SSH staging
and launch create a fresh 0700 directory with `mktemp -d` under `${TMPDIR:-/tmp}`, write `request.json`
inside it with umask 077, and invoke remote
`agentctl delegate --request-file <staged-path> --prompt-stdin --detach`.
A pool route check uses the same file before the launch or plan. The launch step removes the file and
directory on exit, including failure and --plan. Only selectors are staged;
prompt bytes go through stdin and never the journal. Replay uses the remote
request key, not a retained staging path. Labels, execution timeout, and --plan
are forwarded. Plan responses disclose the temporary selector staging write;
there is no execution admission during a plan.

The caller uses one **local** execution id. `remote` in delegate/continue
receipts, `delegation.remote` in execution JSON, and recent rows retain `host`,
`ssh_destination`, `execution_id`, and typed `origin_host_id`. The cross-host
reference is `agentctl://<remote origin_host_id>/<remote execution_id>`.
`resolved.host` and recent's `host` show canonical placement. Remote provenance
is frozen with the mutation binding. Recent lists local forwarding rows only,
and never imports remote journal rows. Inbox offers `await` for pending forwarding rows. Reconcile skips them.
Supervisor maintenance checks pending rows over SSH within a ten-second
budget per pass, including terminal receipts without a local outcome. It uses
`status` and `result --no-acknowledge` to save verified outcomes without
acknowledging either copy. Unavailable hosts and older hosts without that
flag stay pending for a later pass or manual `await`.

`status <local-id>` contacts SSH read-only, reports current remote state under the
local id, and never refreshes the local journal. `await <local-id>` forwards its
wait flags, then reads the structured remote result (because remote await
--content is raw text), stores terminal state/outcome locally, and acknowledges
locally after delivery. `delegate --wait` uses that collection path; content and
result assertions use the retained native provenance. A terminal admission
receipt records its state immediately; await later fills its missing outcome.
`continue <local-id>` sends the new prompt to the original destination with
--detach and records a local successor; the remote authority enforces session
eligibility and concurrency. Local repair and cancellation do not own remote PIDs.
Use remote agentctl directly for unsupported steering or cancellation.

A collected terminal outcome is reused locally by delegate/continue --wait
replay, even after its execution deadline, without SSH. Otherwise, same-key
delegate replay re-sends the same inputs to the frozen destination,
checks that remote identity agrees, and reuses the local row. A lost SSH launch
receipt is retried with the **same key**: the remote consumer is idempotent even
if admission already happened. A different-input replay conflicts locally.
SSH connection failures (including exit 255) return retryable `remote_failure`
(exit 11). Exit 127/command-not-found yields nonretryable
`delegate_remote_agentctl_missing` (exit 6; bootstrap the destination). Invalid
JSON, identity/state, or resolution receipts yield
`delegate_remote_receipt_invalid` (exit 11). Remote errors such as
`delegate_invalid_cwd` retain their diagnostic and exit class. Failure responses
retain a bounded remote stderr tail. Only receipt shape is validated in v1;
Multica's result/settings guarantees remain unavailable.

## Errors and discovery

All errors use the existing envelope and stable `diagnostic_code` where supplied
by delegate; resolver and recipe diagnostics distinguish constraint failures.
Known execution IDs are retained. Exit classes include usage (2), missing content
(3), ambiguity (4), unavailable capability (5), authorization (7), conflict or
invalid result state (8), attention (10), execution failure (11), cancellation
(12), and unknown outcome (13). See the [execution contract](execution-envelope.md) for the full contract.

The request and result schemas, `help delegate`, and embedded portable skill ship
together. `agentctl bootstrap update` reconciles the installed guidance through
existing managed ownership rules. The design is tracked in
[issue 51](https://github.com/Git-on-my-level/agentctl/issues/51).

## Actionable validation and static compatibility

Request errors include a stable violation, bounded sanitized `field_path`,
sorted `allowed_keys` for the containing object, and an `example_request` with
explicit placeholders. Unknown keys outside the bounded ASCII identifier syntax
are replaced with `<unknown>`. Values and prompt text are never echoed. The
example requires a new logical-task key and a reviewed configured model; it is
not a default model selection.

A recognized misplaced field also carries `suggestion` and, when it belongs on
the command line, `repair_flag`. Labels are `--label <value>` command
metadata, never request fields, so `$.labels` and `$.label` are refused with
that repair. Accounts are not selectable: `$.account` and `$.selector.account`
point at `{"pool":"<name>"}` for capacity-balanced selection or an exact model.
Other top-level keys that match a delegate flag name (`timeout`, `cwd`,
`detach`, `wait`, and the rest) are reported as flags, not request fields. Only labels get a next action
argv (the caller's delegate arguments plus `--label`), because appending other
flags can duplicate a required flag or combine exclusive ones such as `--wait`
and `--plan`; the argv keeps the caller's global scope options (`--config`,
`--config-bundle`, `--profile`, `--journal`). For inline requests, replace
`<corrected-request-json>` with the corrected object. The action never echoes
malformed JSON.

No-match/ambiguity errors include at most 32 sorted, deduplicated reviewed
catalog candidates, the full `candidate_count`, `candidates_truncated`,
`candidate_selectors`, and names of supplied constraint fields. Selectors
reproduce nonempty catalog constraints; overlapping catalog entries can still
be ambiguous. Nothing is selected or launched automatically. Preserve explicit
user constraints and inspect the catalog rather than weakening a failed request.

Prompt-root repair instructions follow the originating command. `delegate`,
`continue`, `steer`, and `dispatch` accept piped `--prompt-stdin` and do not accept
expert `run`'s `--prompt-delivery` flag. `run` repairs preserve native delivery.
Fanout errors identify the shared or child manifest `prompt_file` to repair
within the manifest directory. Root confinement and symlink checks remain intact.

`config doctor` and `config bundle validate` separately expose `syntax_valid`
and static `launch_recipes` compatibility. Existing `valid` retains its
syntax/composition/provenance meaning. Doctor emits the selected profile report;
bundle validation emits reports keyed by profile. A provenance failure retains
the partial doctor report at `error.details.report` with its existing error exit.
See [launch-recipe-report](../schemas/launch-recipe-report.schema.json).
`config doctor --live` adds the explicit native catalog check and the cloud
login readiness report (`cloud_auth`) described in
[configuration](configuration.md).

Recipe compatibility tests exact configured harness/model/settings and aliases
without executing binaries, contacting providers or resolving Multica assignees.
`runtime_verified` is always false. Request-specific settings can still be
unsupported even when the configured default passes. Native runtime, account,
model availability, authentication, and Multica readiness are separate checks.
Devin passes exact configured model IDs instead of a frozen version list, while
continuing to refuse fast/priority variants and unsafe argument forms. Claude
Code's documented native `[1m]` suffix is preserved only for that adapter; other
harnesses retain their reviewed bracket grammar. Neither change remaps models.

ZCode's host-managed launcher accepts `ZCODE_MODEL=glm-5.3`,
`ZCODE_MODEL=glm-5.3-flash`, and `ZCODE_MODEL=glm-5.4`. The Flash and GLM-5.4
recipes select their provisioned provider configs through this environment value.
The GLM-5.3 recipe preserves
the existing configured default by emitting `ZCODE_MODEL=` to clear any inherited
selector. Launch values replace inherited entries. It adds no native `--model`
flag. Provision the Flash and GLM-5.4 configs with `zcode-cli-provision` before
selecting those models; GLM-5.3 needs no per-model variant.
Plans expose these reviewed, non-secret values in `native.env`; the immutable
admission retains them for retries and follow-up turns. Arbitrary caller env
and credentials are not accepted through this recipe mechanism.
ZCode effort is inspected at preflight from the selected provider config's
`config.defaultModelSelection.modelId` and `options.reasoningLevel`. Supported
levels come from matching bundled `config.modelConfigRules.modelRules` entries'
`config.optionSpecs.reasoningLevel.values`, with matching personal
`providerModelRules` / `manualProviderModelRules` taking precedence. Model regexes
match the whole ID without case sensitivity; later matching rules override earlier
ones. No supported-level list is hardcoded. Unreadable metadata, no matching rule,
or an absent, empty or malformed final list makes effort unknown and cannot satisfy
a required effort. The reader covers the launcher's reviewed GLM-5.3, Flash, and
GLM-5.4 model IDs; other selected models and unlisted levels are unknown. The base honors an inherited
`ZCODE_PERSONAL_PROVIDER_CONFIG_FILE`; named profiles override it, and read-only
launches ignore it, matching the isolated adapter. Bundled metadata follows
`ZCODE_BUILTIN_PROVIDER_CONFIG_FILE` or the `ZCODE_APP` bundle path; read-only
isolation ignores both overrides and uses the standard bundle.
`resolved.settings.effort`
records that observation, never an assumed high or an echoed request. Missing,
unreadable, malformed or unrecognized levels omit `effort` and add a fixed
`effort_warning` explaining that effort is unknown and the runtime default applies.
Missing `options.reasoningLevel` stays unknown: the bundled CLI owns the runtime
default, which is not inferred from legacy `defaultVariant` configuration. The
diagnostic names the missing field and directs operators to `zcode-cli-provision`
to record an explicit supported level.
An explicit or configured effort requirement that differs (including unknown)
refuses before launch with `zcode_effort_mismatch` and exit 5 (capability unavailable).
Follow-up turns inspect the profile again; replay retains the original observation.
Only whitelisted effort tokens and fixed diagnostics leave the reader; credentials,
config contents and raw parse/file errors are never recorded. This is a local
profile observation, not runtime/provider attestation, and cannot detect concurrent
profile edits or later native overrides. Static config compatibility does not read
ZCode profiles. `fast` service speed remains unsupported.

OpenCode recipes pass `opencode run --format json --model provider/model --`
with the exact configured model ID and positional prompt delivery. Morph
DeepSeek V4.1 Flash recipes add `--thinking` before the prompt separator to
support [reasoning-channel answer recovery](adapters.md#opencode). Explicit
service speed, effort, and read-only access are refused because no reviewed
recipe guarantees those settings. No auto-approval flags are added. A native
answer requires completed text or a recoverable answer from the final step,
a final `step_finish` with `part.reason: "stop"`, and exit 0. Missing/non-stop finishes fail rather than
returning partial text. Native resume and steer remain unavailable; explicit carry-forward rounds
use a fresh launch. Multica
structured delegation remains rejected under the existing authority contract.

### OpenClaw local delegation

A configured `openclaw` preference resolves to
`openclaw agent --local --agent main --model provider/model --json -m <prompt>`.
Dash-leading prompts remain the exact `-m` value without an inserted `--`.
Nonblank answer payloads retain their whitespace and are joined with two newlines;
whitespace-only payloads are skipped.
The native adapter supplies a fresh session key unless one is explicit. Only
nonempty `payloads[].text` from a successful process is result content; nonzero
exits, error envelopes, and empty answers fail. Fast service speed and read-only
access are refused; reviewed thinking levels are low, medium, and high. Coding
permission handling uses the common recipe contract with no inferred bypass flag.
A plan and version probe do not verify provider authentication. Attach, resume,
and steering have no verified route. Multica delegation remains unsupported;
explicit dispatch still requires an independently advertised Multica runtime and
retains its lifecycle-only contract. No local adapter proves remote availability.

ZCode 0.16.9 documents `--mode yolo` as its prompt permission mode. Its native
evaluator bypasses ordinary permission prompts but checks always-ask tools
first, so this existing argv reports `permissions: constrained` with or without
the coding grant. This label does not assert sandbox isolation or change argv.

## Unattended approval audit and Hermes

Codex delegate recipes add `--skip-git-repo-check` by default, including coding
without the permission grant. This skips repository admission only; it does not
grant tools or remove the read-only sandbox. Older recipes and expert `run`
classify the exact native trust failure as `codex_git_repo_check_required`.
Read-only Codex also sets `approval_policy="never"`, so denied commands return
to the native turn. See the [approval audit](unattended-approvals.md) for the
per-recipe classifications and evidence limits.

A configured `hermes` preference supports exact native model IDs, including
`{"harness":"hermes","model":"glm-5.3-flash"}`. It resolves through the same
preferred-entry allowlist as every other harness; it does not add model defaults.
The recipe is `hermes chat --format stream-json --model MODEL --query-file -`,
with optional `--reasoning` and grant-gated `--yolo`. Permissions are constrained;
read_only and explicit service speed are refused. Managed stdin closes after the
single query. Result extraction requires a successful terminal result and process
exit. `continue` drops creation overrides on `--resume`; provider-backed resume
is not verified and reported degraded. Live steering is unavailable. This native
adapter does not establish a Multica runtime or change Multica dispatch policy.

## Explicit cloud delegation

Name the cloud harness or a configured pool. The
[cloud adapters](adapters.md#codex-cloud-and-cursor-cloud)
document the native cloud receipts.

**Codex Cloud waits for the turn.** Prefer `--detach` followed by
`agentctl await <id> --content` for long turns. With `codex-cloud`,
`--wait` returns the receipt and the turn's final answer after
the cloud turn ends and the local CLI exits. `--content` and result
assertions read that answer, the last `agent_message` of the turn. Send a
follow-up turn with `agentctl continue`; it resumes the same cloud thread
with the frozen launcher, so a pooled turn keeps its account.
Omit `selector.settings.effort`, `speed` and `branch`. The CLI rejects these
overrides and the saved environment controls the ref. The default first-turn
footer explains that `.git` is read-only, asks for brief progress between
steps to avoid silent periods over three minutes, and requests changes,
verification results and patch guidance in the final message. `--plan` shows
`handoff_contract` and the exact `handoff_footer` when enabled.
Content flags on `claude-cloud` return `delegate_cloud_content_unavailable`.

**Cursor Cloud waits for the run.** `cursor-cloud` creates a Cursor Cloud
agent through the Cloud Agents API on the checkout's GitHub `origin`, from
`selector.settings.branch` or the current branch, and follows its run until
it ends ([Cursor Cloud](adapters.md#cursor-cloud)). `--wait` returns the
`cloud_receipt` (agent `session_id`, `session_url`, `run_id`, `run_status`,
`branch`, `pr_url`) and `--content` the run's final reply. Prefer `--detach`
then `agentctl await <id> --content`; `agentctl await <id> --watch-remote`
reads the run's status, branch and PR from the API while it works.
`agentctl continue` sends a follow-up run to the same agent on the same
account, and `agentctl cancel` cancels the remote run.

A real `codex-cloud`, `claude-cloud` or `cursor-cloud` launch (never `--plan`) first asks
the chosen launcher whether its cloud login is signed in. A signed-out,
expired or wrong-method login refuses the launch with exit 7
(`authentication_required`, `diagnostic_code` `codex_cloud_auth_required`,
`claude_cloud_auth_required` or `cursor_cloud_auth_required`) before anything is journaled, without
trying another pool account, and returns the launcher-scoped
`refresh_command`, `refresh_argv`, `guardrail` and a next action for the
account owner. A login expiring within 7 days launches with a
`cloud_auth_expiring_soon` warning; an unreadable status launches with
`cloud_auth_unverified`. Auth failures at runtime keep the same codes and
refresh fields under `--wait`. See
[Cloud login readiness](adapters.md#cloud-login-readiness).

`claude-cloud` submits an asynchronous Claude Code cloud session from a
checkout with a GitHub `origin` ([Claude Cloud](adapters.md#claude-cloud)).
**Claude Cloud waits only for submission.** Both `delegate --wait` and
`continue --wait` can exit 0 within seconds. The `claude_cloud_async_submission`
warning and `cloud_receipt.collection=async_cloud_session` mean the session
was created or a follow-up queued. Remote work may still be running.
Unless `selector.settings.handoff_contract` is `none`, the prompt gets a
deterministic git handoff footer before launch; `--plan` shows
`handoff_contract`, `run_tag` and `handoff_footer`. Watch the session's
`claude/...` pushes with `agentctl await <id> --watch-remote --until done`, send a
follow-up turn with `agentctl continue`, and teleport its branch with the
launcher's `--teleport <session_id>`. For SSH launches, watch on the launching
host using its remote execution ID.

`antigravity-cloud` behaves like `claude-cloud` for waiting, warnings
(`antigravity_cloud_async_submission`), the handoff footer and
`--watch-remote`, with `antigravity/...` branches, an optional project and no
`continue`, steering or login preflight
([Antigravity Cloud](adapters.md#antigravity-cloud)):

```sh
agentctl delegate --request-json '{"schema_version":1,"request_key":"fix-42","selector":{"harness":"antigravity-cloud","model":"gemini-4-neon","settings":{"effort":"high"}}}' --prompt-file task.md --plan
```

Both cloud CLIs accept `selector.settings.handoff_contract` as `default` or
`none`. Choose `none` for an unchanged first prompt. Neither CLI gets a footer
on `continue`. The 8 MiB limit includes the footer. An oversized composed
prompt exits 2 with `delegate_cloud_prompt_too_large` before admission.
The request digest and frozen plan preserve this setting.
The journaled selector omits it for compatibility. A first-turn Codex receipt
reports its contract so an SSH caller can show the same footer on offline plan
replay. Older destinations that omit it leave the replay contract unknown. Other harnesses refuse it
with `delegate_handoff_contract_unavailable`.

`selector.settings.repo` (`owner/repo` or a bare repository name) names the
target repository that picks a saved environment; without it the GitHub
`origin` of `--cwd` is used when present. `selector.settings.environment`
names the environment directly. Both are launch settings: they are part of
the request digest and the frozen launch plan but not of the journaled
selector. Other harnesses refuse `selector.settings.repo`; `claude-cloud`
and `cursor-cloud` require it to name the checkout's own GitHub repository. A pool chooses among the cloud accounts with an environment for the
target repository, as described in
[cloud delegation settings](configuration.md#cloud-delegation-settings).
If nothing supplies an environment ID, preflight exits 2 with
`delegate_cloud_environment_required` before launch. Use
`config set-profile --name NAME --environment ENV_ID` to configure a profile
default, adding `--replace` when replacing an existing profile.

An SSH pool request checks the destination's selected route before forwarding
the prompt. The destination checks it again at admission. Forwarded pool
requests and content assertions require a destination that supports SSH routing
checks. A forwarded `cursor-cloud` launch uses the destination's account
launcher and checkout.
