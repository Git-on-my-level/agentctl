# Agent-first CLI ergonomics

## Design standard

The CLI must be easier for an LLM to use correctly than to misuse. Skills and
documentation explain intent, but correctness comes from deterministic command
contracts, validation, and safe defaults.

## Consistency

Every command that returns a document supports `--output text|json`. JSON is
the default because it is the deterministic machine contract; callers opt into
the compact human projection with `--output text`. `--json` is an alias for
`--output json` and is refused together with `--output text`. Commands
that use a configured authority, journal, or compiled context additionally
consume the relevant global selector:

```text
--profile <name>
--context-file <path>
--config <path>
--journal <path>
--journal-busy-budget <duration>
```

`--journal-busy-budget` (or `AGENTCTL_JOURNAL_BUSY_BUDGET`) bounds how long a
command absorbs journal lock contention with jittered exponential backoff
before it returns `journal_busy` (exit 6). `run`, `delegate`, `dispatch`,
`continue`, `await`, and `await-any` default to `120s`; other commands keep two
short attempts. `0` restores two attempts everywhere; the maximum is `30m`.
An exhausted budget reports `busy_attempts`, `busy_waited_ms`, and
`busy_budget_ms` in the error details. See
[lane fan-in](design/lane-fan-in.md#journal-busy-retry).

The canonical spelling places these global flags before the command. A
subcommand may own the same word for another purpose, notably
`agentctl knowledge compile ... --output /bundle`; the global output selector,
when needed, still appears before `knowledge`.

`json` is the default. Waiting commands expose a bounded timeout where their
contract requires one. The CLI never emits ANSI color or cursor-control
sequences; its output is for agents and automation, not terminal decoration.

Commands that implement these concepts use the stable spellings:

```text
--plan
--idempotency-key <value>
```

`--plan` performs target resolution and read-only capability probes but does
not reserve names, create local mutation records, or write remote state.

Flag names do not vary between subcommands for the same concept. JSON field
names are stable snake_case. Times are UTC RFC 3339 plus explicit freshness.

## Text output contract

Text output is a compact, line-oriented agent interface. It leads with the typed
word ID, uses stable lowercase field names, omits null/default fields, and puts
one fact or next action on each line:

```text
exec-purple-monkey-dragon-river-candle-meadow state=running authority=native adapter=codex liveness=alive fresh=10s
next agentctl await exec-purple-monkey-dragon-river-candle-meadow --output text
```

Text is designed to minimize tokens and transcription mistakes, but JSON is the
normative programmatic contract. Text never uses tables, banners, box drawing,
color, localized labels, or explanatory prose unless `--explain` is requested.
Values requiring escaping use JSON string syntax. Repeated records use one line
per record; multiline native output is never inlined.

Warnings follow the primary command output as one compact `warning` line. They
do not change the command result or exit code:

```text
warning code=agentctl_update_available current_version=v0.3.2 latest_version=v0.3.3 release_url=https://github.com/Git-on-my-level/agentctl/releases/tag/v0.3.3
```

Errors are one JSON line on stderr in either mode; see the
[error contract](#error-contract). With `--explain`, text mode prints this
longer form on stderr:

```text
error code=ambiguous_reference exit=4 retryable=false ref="purple-monkey"
next agentctl status exec-purple-monkey-dragon-river-candle-meadow --output text
```

## JSON output contract

JSON output contains:

```json
{
  "ok": true,
  "schema_version": 1,
  "result": {},
  "next_actions": [
    {
      "label": "Wait through execution deadline",
      "argv": ["agentctl", "await", "exec-purple-monkey-dragon-river-candle-meadow", "--output", "json", "--through-execution-deadline"],
      "mutates": true,
      "side_effect_class": "local_operational_write",
      "preconditions": []
    }
  ]
}
```

`warnings` and `next_actions` are omitted when empty. A `next_actions` entry is
specific to this result; generic help pointers are not added.

`next_actions` uses argv arrays, not prose commands requiring shell parsing.
`argv` is always a pure argument vector: shell syntax such as redirection never
appears in it. When an action reads stdin from a file, the file is named in the
separate `stdin_from` field, and the caller pipes that file into `argv`'s stdin.
Actions include required preconditions and whether they mutate state. They are
derived from the durable execution contract: a bounded run points at its
recorded deadline, while an unbounded run recommends `await --no-timeout` as
an explicit unbounded observer.

Normal success emits no decorative banners. Bounded JSON mode writes exactly
one JSON document to stdout. An explicitly streaming JSON command writes one
document per line and no terminal summary outside the stream. Errors and
diagnostics never mix with stdout: a failed command writes nothing there.

Warnings are typed, bounded notices. They may appear on success documents and on
`--explain` error documents, and never change `ok`, the primary error, or the
process exit code.

## Invocation-triggered release updates

An exact release build defaults to `auto`. Before starting a worker, each
work-creating CLI invocation performs one read-only lookup of the binary-global
owner-only update state. The first eligible invocation due each UTC day starts a detached short-lived
worker and immediately continues with the requested command. The worker
coalesces with concurrent workers, checks GitHub's latest release, downloads the
matching platform archive, verifies its published SHA-256, and invokes the
packaged installer only for an executable bound to a valid agentctl install
manifest. Running commands keep their existing executable image; subsequent
commands use the atomically replaced binary. The worker then exits. There is no
updater daemon, timer, or dependency on the optional callback supervisor.
Commands advertised as read-only never trigger the worker or managed-skill
maintenance as a hidden side effect.

Update state is stored under the platform state home (by default
`~/.local/state/agentctl`) rather than beside a selected journal, because one
binary must make one daily check across all journals. Failed discovery attempts
and retryable download or install failures back off for one hour. Development
and dirty builds do not check.

`agentctl update policy notify` checks synchronously at most once per UTC day
and attaches `agentctl_update_available` without downloading the archive.
`agentctl update policy off` performs no check. `AGENTCTL_UPDATE_MODE` can
override the stored `auto`, `notify`, or `off` policy for a process; the legacy
`AGENTCTL_UPDATE_CHECK=off` values (`0`, `false`, and `disabled` included) remain
a hard-off compatibility path. `agentctl update status` is read-only and
`agentctl update now` explicitly performs a foreground check and managed update.

An update installs while execution owners are live when the verified candidate
reports this release's journal compatibility epoch. Running owners finish on the
code they started with; see [upgrade reliability](upgrade-reliability.md).
Otherwise, if owners are live, installation returns retryable conflict
`live_owners_deferred` and records `binary.pending` in update status:
`{"version":"v0.16.3","explicit":true,"waiting_on":["pid:123"]}`.
`waiting_on` identifies host processes, including native owners and remote
`dispatch`/`promote` invocations, rather than journal execution ids. Status
refreshes this list from the process table without writing state; on scan
failure it retains the recorded list. `live_owners_unknown` also defers safely.

After each work-creating invocation (and detached native worker) finishes and
releases its execution and journal, it reads pending state and hands eligible
requests to the existing detached update worker. The invocation returns after
spawning; it never waits for downloads, installation, or owner/apply-lock drains.
With no pending request the completion path only reads local state. The worker
keeps a contended resume alive until it acquires the apply lock and re-reads the
request. It retries live-owner deferrals once per second within its two-minute
budget, allowing spawning owners to exit and concurrent completions to converge.
Timeouts leave the pending request intact for the next worker. A candidate found
incompatible is not downloaded again while its owners drain, and owners are
checked again immediately before installation, under a lock that holds back new
owners until the binary is replaced. An owner that outwaits it proceeds with the
warning `started_during_update`. An unavailable lock returns retryable
`install_lock_failed`. A pending retry bypasses discovery
backoff and installs only the recorded release, never a newly discovered tag.
Under `notify`, only an explicit `update now` request can resume; `off` pauses
pending requests. Successful installation clears the request; failures retain it.
No persistent updater timer is added: if the last owner predates this behavior, the next
work-creating invocation must finish (or `update now` must be retried). Read-only
commands, help and plans never apply updates. This behavior is shared by direct
native execution and Multica-backed work; Multica remains the task authority.

The installer replaces the binary by rename, preserving existing executable
images. Mixed-version journal access is what needs proof; the compatibility epoch
and its release check provide it. #110's owner guard remains only when the
candidate reports a different epoch or cannot answer. `--allow-live-owners` overrides that guard too.

## Error contract

A failed command writes one JSON line of at most 300 bytes to stderr, nothing to
stdout, and exits nonzero ([`error-line`](../schemas/error-line.schema.json)):

```json
{"code":"usage","message":"unknown recent flag: --bogus","retryable":false,"write_sent":false,"next":"agentctl help recent"}
```

- `message` names the offending token or the `diagnostic_code`, and is the only
  field that is shortened to fit.
- `next` is one POSIX shell command to run next.
- `retryable` is true only for transient failures.
- `write_sent` is true when this invocation may already have written the journal,
  local files, or an external system. Recover with the same request key.
- `await` and `await-any` acknowledge a failed, cancelled, or orphaned execution
  before writing the line. If that fails, `message` says so, the exit code stays
  that of the execution, and the execution stays unreconciled.

Best-effort Agent Nexus notes, when that integration is on, are plain text and
come before the error line.

`--explain` writes the full document to stderr instead, with every detail,
candidate, and action ([`error`](../schemas/error.schema.json)). Paths such as
`error.details.report` in these docs refer to this document:

```json
{
  "ok": false,
  "schema_version": 1,
  "error": {
    "code": "ambiguous_reference",
    "message": "Reference 'purple-monkey' matches two executions.",
    "retryable": false,
    "exit_code": 4,
    "details": {},
    "next_actions": []
  }
}
```

Stable error classes and exit codes distinguish usage, unavailable dependency,
auth required, conflict, timeout, attention, remote failure, and unknown state.
Error messages never recommend pasting credentials into a prompt.

## Exit semantics

`ok` describes the requested command, not merely whether parsing succeeded, and
matches exit status zero. Observation commands such as `status`, `events`, and
`result` exit 0 when the query succeeds even if the observed execution is
failed. Their `result.state` carries subject outcome.

`await` is intentionally outcome-sensitive: completed returns success; failed,
cancelled, orphaned, attention (when requested as a stop condition), timeout,
or conflicted/unknown outcome returns an error whose `--explain` details hold the last
bounded execution/event reference.

| Exit | Error code(s) | Meaning |
| ---: | --- | --- |
| 0 | none | Command completed successfully |
| 2 | `usage`, `unsupported_schema` | Invalid request or unsupported contract |
| 3 | `not_found`, `cursor_expired` | Exact object/checkpoint unavailable |
| 4 | `ambiguous_reference` | Reference has multiple exact candidates |
| 5 | `capability_unavailable` | Requested semantics are unsupported |
| 6 | `dependency_unavailable` | Required executable/service unavailable |
| 7 | `authentication_required`, `authorization_denied` | Identity/permission failure |
| 8 | `conflict`, `invalid_state` | Concurrent or lifecycle conflict |
| 9 | `timeout` | Command deadline elapsed |
| 10 | `attention_required` | Await stopped for actionable attention |
| 11 | `execution_failed`, `remote_failure` | Observed work or remote operation failed |
| 12 | `execution_cancelled` | Awaited execution was cancelled |
| 13 | `execution_unknown`, `unknown_state` | Outcome cannot be proven or is conflicted |
| 70 | `internal` | `agentctl` invariant or implementation failure |

The process emits at most one primary error document. Warnings do not change the
exit code. Termination by an operating-system signal follows platform shell
convention and may not produce a complete document.

## Reserved contextual references

The grammar reserves these future explicit-context references:

```text
@last       last object recorded in this explicit invocation context
@current    execution bound to the current environment/context file
@parent     parent execution
@mine       current caller's active execution, when unique
```

They are not resolved by the v0.1 CLI. Current commands require a full typed ID
or portable URI. When implemented, resolution will come only from an explicit
owner-only `--context-file` or `AGENTCTL_CONTEXT_FILE`; it will never consult
global recency. Machine-readable `next_actions` therefore use full typed IDs.

## No dangerous fuzzy matching

- Read-only lookups may accept unique word prefixes.
- Mutations require a full ID or an exact contextual reference.
- Names such as agent/display names are never silently fuzzy-matched for
  dispatch; a route resolver returns an exact typed ID first.
- Ambiguity fails with candidates and exact retry argv.

## Idempotency

Create, promote, subscribe, cancel, and callback-acknowledgement operations are
idempotent. Repeating an operation with the same key returns the existing
object and sets `reused: true`.

The CLI can derive an idempotency key from parent execution + bounded semantic
operation, but always reports it. Observation timestamps never enter semantic
dedupe keys.

Automatic keys include the authority scope and exact source fingerprints. A
derived key is allowed only when all semantic inputs are canonical and bounded;
otherwise the CLI requires the caller's key. Reusing a key with different
canonical inputs returns `conflict` with both input digests, never the existing
object as if it matched.

## Plans and side effects

Read commands perform no hidden refresh, Git fetch, cache synchronization, or
statistics update. If freshness requires a write, the CLI reports stale state
and offers an explicit `sync` or `refresh` action. `result` and a terminal
`await` are the exception that is declared in help: they record one
acknowledgement stamp, the same idea as subscription delivery acknowledgement,
and therefore advertise `local_operational_write`.

Mutations support `--plan`, which resolves exact targets, adapters, authority,
side effects, and callback scope without performing them.

Commands declare one of:

```text
read_only
local_operational_write
remote_coordination_write
external_side_effect
```

The class appears in plan and JSON output.

## Capability negotiation

`agentctl capabilities <name>` is authoritative for what can be streamed,
polled, resumed, cancelled, or inspected. It returns a concise live viability
projection by default. `--full` requests the static manifest, while `--static`
suppresses the live probe; `--require` narrows the projection to capabilities
that a planned operation needs. Agents never need to infer support from backend
names or versions.

The result distinguishes manifest support from the fresh instance probe and
reports `supported`, `degraded`, or `unavailable` plus constraints and
freshness. A degraded alternative requires explicit caller acceptance. The
contract is detailed in [Adapters](adapters.md#capability-negotiation).

## Input ergonomics

- Multi-line or sensitive input prefers stdin/file flags.
- File paths are resolved, bounded to the current working root by default, and
  echoed in plan output.
- Secrets are never accepted directly in ordinary flags when a file/stdin or
  credential-reference mechanism exists.
- Native command pass-through uses argv after `--`.
- The CLI never emits raw prompts, tokens, environment values, or native auth
  locations in standard output.

## Deterministic context

Context selection is explicit in v0.1. `agentctl context` deterministically
selects and optionally renders a bounded document; a launch receives a context
handle only when the caller supplies `--context-file` or
`AGENTCTL_CONTEXT_FILE`. Launch never performs a hidden fetch or model-driven
memory lookup.

A native adapter passes the handle only through its negotiated mechanism. The
current built-ins expose an environment path but do not guarantee that the
model consumes it, so the handle is advisory rather than a correctness gate. A
portable skill explains deeper commands, but correctness does not depend on
Hermes or on a model reading a global profile.

## Lifecycle UX

Commands form a predictable grammar:

```text
agentctl run
agentctl orient
agentctl recent
agentctl inbox
agentctl attach
agentctl status
agentctl events
agentctl subscribe
agentctl await
agentctl result
agentctl promote
agentctl dispatch
agentctl cancel
agentctl doctor
agentctl context
agentctl route explain
```

`orient` establishes local work context. `recent` discovers. `status` observes.
`result` retrieves. `await` waits. `inbox` explains what needs attention.
`dispatch` creates and tracks a Multica-owned task. `cancel` mutates. No
command name mixes these responsibilities.

## Actionable work inbox

`agentctl inbox` is a read-only projection, not a second issue board. It
selects current attention, uncollected terminal results, and running or
unreachable executions whose last normalized observation exceeds a bounded
age. Stable reason codes say why each execution matched. `work_health` reports
task or collection state; `tool_health` reports normalized liveness. In
particular, `tool_unreachable` never claims that the underlying task failed.
An `observation_integrity_conflicted` item outranks collection state and remains
visible after acknowledgement; collection cannot make contradictory evidence
safe for outcome-dependent commands.

The default stale bound is one hour. `--stale-after` accepts one minute through
thirty days, making the review policy explicit and bounded. The command reads
neither result bodies nor native session files and performs no adapter status
call, acknowledgement, fetch, or cache update. A successful `result` or
terminal `await` is the existing collection boundary that clears a terminal
item.

## Reconciliation

`agentctl reconcile` is the operator action for rows the inbox can only
describe. It is not a background healer. `--plan` prints counts, execution
IDs, and a `plan_digest` over the candidate ids, actions, and proofs, and
writes nothing. `--apply` requires `--plan-digest` from that plan. It
recomputes the candidate set and writes nothing if the digest differs, then
proves each row again immediately before writing it. A row whose proof or
revision changed is skipped.

A native nonterminal execution is orphaned only when both are true: its last
observation is at least `--stale-after` old (default 24h), and the PID
recorded by the launcher itself is provably not that process. A numeric
session id in a source binding is not a PID. Rows without the launcher record
are `ownership_unproven`. `journal_host_match` compares `origin_host_id` with
the host id stored in this journal. It is not a machine fingerprint, so a
copied or restored journal still matches. On Linux, absence is `pid_absent`
only when the recorded pid-namespace inode matches `/proc/self/ns/pid` and
`/proc/1` or the proving process's parent is visible; otherwise it is
`unproven`. Start identity compares raw `/proc/<pid>/stat` starttime ticks
recorded at launch. Rows without those ticks are `unproven`, not `pid_reused`.
A matching live process, an unexpired runner lease, a newer observation, or a
start time that cannot be proved is left unchanged. The resulting state is
`orphaned` with reason `owner_lost`: outcome unknown.

Rows with no launch record stay `ownership_unproven` unless
`--include-legacy-unproven` is explicit. Eligible rows are native, match the
journal host id, and have a last observation older than `--legacy-stale-after`
(default 168h, minimum 72h). They are listed under `legacy_orphan`, included in
`plan_digest`, and recorded with evidence `heartbeat_absent`. The runner
heartbeats every 10 seconds, so that gap is evidence rather than proof the
process is gone. If the legacy numeric value is a PID that currently exists,
the row is left unchanged and reported `legacy_pid_present`; start time is not
compared. If its absence cannot be proved (for example a sandbox denies the
lookup), the row is left unchanged and reported `legacy_pid_unproven`. The outcome state is `orphaned` with `owner_unproven_legacy`, never
`owner_lost`. An unexpired runner lease stays unchanged.

Completed and cancelled terminals whose result was never collected, and whose
`terminal_at` is at least `--collect-older-than` old (default 168h), are
stamped `bulk_reconciled`. The command does not read or print result content.
`recent` and `status` show `acknowledgement_source` so that stamp is distinct
from `result` or `await` collection, and the stamp emits an `acknowledged`
event. That event stays in the journal. A subscription receives it only when
its kind filter lists `acknowledged`; `--kind all` does not. A `bulk_reconciled` stamp makes the result eligible for `data cleanup`
deletion. Failed, already orphaned, and integrity-conflicted terminals stay
uncollected unless `--include-failures` is explicit. Terminals that predate
the journal's acknowledgement epoch are already treated as reconciled.

Nonterminal Multica executions whose last observation is older than
`--stale-after` are listed with the journaled issue and run binding and a
read-only next action; fresher ones are omitted as recently observed. Reconcile does not call Multica.
Multica issue state is not changed; local collection stamps are written.

## Safe agent-first defaults

Defaults encode the common, evidence-preserving path. Each has an explicit
escape for callers that intentionally need weaker or broader behavior:

- `doctor` discovers local harnesses and checks whether they can launch, be
  observed, and return a result. It includes bootstrap, journal, configuration,
  supervisor, and live adapter readiness; `--adapter` narrows the check and
  `--static` skips live probes. Supervisor readiness comes from the service's
  own bounded health projection, not from socket reachability alone: a degraded
  or failed state, a recorded last error, an unreadable socket, or a last cycle
  older than one minute makes the report unhealthy and offers
  `agentctl supervisor status`. An absent socket remains an absent optional
  service rather than a problem.
- `orient` is read-only orientation rather than a repository manager. It uses
  only the local Git object database and working tree, never fetches, never
  launches an adapter, and never creates journal state. Its adapter health is
  explicitly executable-only; remote service and authentication health remain
  unknown until a command with that authority performs a live check. It matches
  executions only from stored absolute `cwd` or `repository` paths and counts
  missing path metadata as `unscoped` rather than inferring from recency. Its
  `--limit` is one total record budget: newest active records consume it first,
  then newest terminal records fill any remaining slots. `matched` remains the
  full count and `returned` is the bounded projection count.
- `bootstrap update` detects supported harnesses and reconciles their
  canonical skill roots. It upgrades managed assets, installs missing
  portable skills, and adopts digest-matching unmarked copies, but refuses
  drifted assets with a different digest, does not delete legacy copies, and
  never creates a new supervisor service implicitly. Instruction pointers
  append, create documented files except OMP, repair a truncated agentctl marker,
  and upgrade exact shipped pointers unless `bootstrap.instruction_pointers=off` or
  `--no-instruction-pointers` is set. `--dry-run` previews the exact paths and
  `--harness` narrows detection.
- `run` infers an adapter from a known executable, has no default wall-clock
  timeout, and preflights both `launch` and invocation-scoped `result_content`.
  `--timeout` adds
  a caller-selected bound; `--no-timeout` remains an explicit compatibility
  spelling. `--adapter` and `--allow-missing-result` are explicit overrides;
  exact native argv remains everything after `--` unless the caller selects a
  prompt source and `argv` delivery.
- `run --task-contract <json-file>` validates a bounded strict metadata
  contract before launch and retains it in status and result. It never injects
  the contract into the native prompt, and native completion remains separate
  from externally verified artifacts or acceptance. Multica issue authority is
  not replaced by a direct-run contract file.
- `run --background` is rejected. Parent-background a foreground `agentctl run`,
  or use `dispatch` for work that must outlive this process. Do not detach
  inside agentctl.
- `--label` records up to 16 exact lowercase metadata names. `recent` returns
  the newest 20 host-local executions by default and filters by exact state,
  adapter, or label without reading prompt or result records. Repeated label
  filters use AND semantics. `--unreconciled` returns terminal executions whose
  result has never been acknowledged; terminals that predate acknowledgement
  tracking on that journal are omitted. `count` is the returned projection and
  `total` is the full filtered set, so a caller sizes a backlog from one call
  instead of paging to discover how much work is waiting.
- `inbox` returns the newest 20 actionable executions without refreshing an
  adapter or reading a result. It includes current attention, unreconciled
  terminals, and running or unreachable work whose observation age is at least
  `--stale-after` (one hour by default, bounded from one minute to thirty days).
  As in `recent`, `count` is the returned projection and `total` is the full
  actionable set; `has_more` alone never told a caller how large the backlog was.
  `work_health` describes task/collection state while `tool_health` repeats
  normalized liveness; `tool_unreachable` explicitly does not assert task
  failure. Unacknowledged terminals re-notify until deliberately collected.
  Rows are newest first, as in `recent`; `total` and `has_more` show when older
  work is off the page, and `--limit` widens it. Each carries `renotify_age_seconds`
  plus a `renotify_age_tier` (`fresh` under a day, `aging` under three days,
  `persistent` beyond) derived purely from the terminal event. Aging never
  removes an item; only an acknowledgement stamp does, and that stamp is a
  deliberate, final act. A collected terminal failure drops out instead of
  creating a second resolution database unless its normalized evidence is
  conflicted; integrity conflict remains visible until the execution authority
  is reconciled.
- `--prompt-file` and `--prompt-stdin` are mutually exclusive, bounded prompt
  sources. `--prompt-delivery argv|stdin|stream` is explicit and defaults to `argv`
  only after a source is selected. Prompt bytes are excluded from plan output,
  the journal, events, and status; only digest, byte count, source, and delivery
  participate in plan and idempotency metadata. A prompt path that does not
  exist returns `not_found` (exit 3), not `authorization_denied`, with the
  absolute path tried and a `--prompt-stdin` repair action whose `stdin_from`
  field names the file to pipe into stdin. A literal
  leading `~` is reported as an unexpanded shell path (`tilde_unexpanded`) with
  a `$HOME/...` suggestion. `delegate` also
  reads a regular non-symlink prompt file outside `--cwd`. For other commands a
  path that exists but is outside the working root returns
  `authorization_denied` (exit 7) with the stdin repair. Every command,
  including `delegate`, refuses a path that enters the working root and leaves
  it through a directory link.
- `fanout --manifest` delegates shared or per-child prompts through explicit
  native argv, preflighting every child before any task launch. It reports each
  child's ID, optional name, labels, prompt digest, launch attempt, recorded
  state, and error without creating a group authority or synthesizing results.
  The v1 manifest requires `schema_version`, `children[].argv`, and a shared or
  per-child `prompt_file`. Prompt paths and explicit relative child working
  directories are manifest-relative; omitted `cwd` inherits the invoking
  directory. Labels enable rediscovery; fail-fast skips queued work without
  inventing execution states. See the [batch contract](fanout.md).
- `result` requires bounded stored content or a structured failure, and fails
  closed on conflicted evidence. `--allow-empty` is for metadata-only inspection; `--summary`
  intentionally returns the bounded preview. A successful dereference writes an
  acknowledgement stamp so `recent --unreconciled` can forget the execution.
  The stamp is deliberate and final: it removes the terminal from `inbox`
  re-notification and `recent --unreconciled` permanently, and there is no
  unacknowledge.
- `result --unreconciled` collects the uncollected terminal set instead of one
  execution, so a backlog is not drained one identifier at a time. It selects
  the newest 50 unreconciled terminals by default, narrows with `--label`, and
  bounds with `--limit` (1 to 200). Every item is dereferenced through the same
  single-execution path, so `--allow-empty`, `--summary`, and the fail-closed
  treatment of conflicted evidence are identical. An execution that cannot be
  dereferenced is reported with its `skip_reason` and left unreconciled rather
  than aborting the batch, and each delivered result is stamped first-write-wins,
  so re-running collects only what remains. For bounded traversal, the returned
  `next_actions[].argv` preserves labels, limit, summary, allow-empty, output,
  and explicit journal/config/profile/context selections. It adds
  `--before <execution-id>`: an exclusive cursor in newest-first
  `(created_at, full execution ID)` order, including ties. The anchor may
  already be acknowledged. This advances past skipped items without marking
  them collected; omit `--before` to retry skipped or newly arrived results.
  An invalid cursor is a usage error (exit 2); an absent/deleted anchor is
  `not_found` (exit 3), with no acknowledgements written. Never substitute a
  different journal on cursor failure. Pages are live views, not snapshots.
  The JSON `count` is the inspected page size, `total` is the matching
  unreconciled set older than the cursor (or all matches without one), and
  `has_more` means more matches exist beyond this page. Per-item skips still
  return exit 0 with warnings; they do not imply successful collection.
  Native and Multica entries use the same pagination; no remote refresh or
  missing Multica answer is inferred. `--content`,
  `--require-result-source`, and `--min-result-bytes` each describe exactly one
  result and are rejected in this mode. Collection is
  `local_operational_write`: it writes acknowledgement stamps and nothing else.
- `await` waits until terminal or attention by default, returning
  `attention_required` with a next action. `--timeout` adds an explicit bound
  and `--no-timeout` remains a valid explicit form; `--through-execution-deadline`
  uses a recorded run deadline plus bounded terminalization grace;
  `--ignore-attention` opts into continued waiting.
  A terminal return acknowledges the execution; attention and timeout do not.
- An execution in `attention` never recommends a wait that stops on attention.
  `status`, `inbox`, and the `attention_required` error itself emit the read-only
  attention evidence, a read-only `status` re-check, and the explicit
  `--ignore-attention` wait whose precondition names the decision that agentctl
  cannot make. The `attention_requires_authority_decision` warning is the
  non-executable pointer at the deciding authority: the bound Multica issue, or
  the native session. No emitted `next_action` returns the error class that
  produced it.
- `subscribe create` listens for `terminal`, `attention`, and `artifact` by
  default, expires after acknowledged terminal delivery, and has a bounded
  twenty-four-hour TTL. Transient delivery failures retry with bounded backoff
  until that TTL; permanent delivery classes still dead-letter. `--kind all`
  is an explicit broad subscription for every kind except `acknowledged`.
  `acknowledged` is delivered only when `--kind` lists it.

These defaults do not weaken authority boundaries: permission flags such as
Cursor `--trust`, remote promotion, supervisor service creation, and cleanup
remain visible mutations that require explicit caller intent.

An operator may record advisory authorization for Cursor workspace trust in a
profile. Agents consult `config doctor` and pass `--trust` explicitly when that
authorization exists; agentctl never inserts it. For Cursor automation, normal
Agent mode is the omitted-mode default, Ask is the supported read-only mode,
and Plan fails closed unless unreliable-result acceptance is explicit.

## Progress hygiene

Default output is quiet (both JSON and the explicit text projection):

- no unchanged polling ticks;
- no token-level reasoning;
- no routine tool narration;
- progress only when requested or semantically changed;
- one terminal package;
- attention events only for actionable decisions.

## Self-description

`agentctl help` is plain text of at most 2 KB, core loop first. `agentctl help
<topic>` and `agentctl <topic> --help` are the progressive, just-in-time contract:
usage, notes, and an example in at most 1.5 KB. Both exit 0 and touch no state.
`agentctl help <topic> --json` returns every note of one topic, and
`agentctl help --all --json` the whole catalog. Longer guidance lives in
`agentctl help portable <topic>`. `agentctl schema`,
`agentctl capabilities`, and `agentctl doctor` expose the live contract and
readiness rather than requiring an agent to rely on a stale skill. JSON is
the default for results; use `--output text` when a human-readable projection is
preferable.

Every JSON schema and adapter manifest includes a version and canonical docs
reference. Unknown fields are tolerated on read; unknown required semantics fail
closed on mutation.

## Contract evolution

`schema_version` is the major version of one named document schema, not the CLI
release. Adding optional fields is compatible within a version. Changing field
meaning, required fields, canonicalization, enum meaning, ID encoding, or
security semantics requires a new major schema/semantics version and fixtures.

Readers preserve unknown fields when proxying or journaling. A reader may show
a newer document only as opaque/unverified data; it returns
`unsupported_schema` before normalization or mutation. Adapter manifests state
their minimum and maximum schema and semantics versions. `agentctl schema` and
`agentctl capabilities` expose the negotiated intersection so callers do not
infer compatibility from CLI versions.

## Usage export

`recent` is also the read-only, host-local usage export. Its result follows
[recent-result](../schemas/recent-result.schema.json). It reads retained execution
metadata and acknowledgement stamps, never stored answers or caller transcripts.
Preflight failures that did not create an execution are explicitly
`preflight_failures: "not_recorded"`; the export is not a command-invocation or
provider-success-rate counter.

```sh
agentctl recent --since 2026-10-01T00:00:00Z --until 2026-10-02T00:00:00Z --summary
agentctl recent --caller hermes --limit 100
agentctl recent --caller hermes --limit 100 --cursor "$cursor"
```

`--since` includes the creation timestamp; `--until` excludes it. Both accept
RFC3339 timestamps, normalize to UTC, and reject an empty/reversed interval.
`--summary` returns no execution rows and aggregates the entire filtered set by
adapter, authority, state, declared caller and resolved model (`by_model`;
`unknown` when no resolved model is recorded), plus the unacknowledged-terminal
count. `count` is zero, `total` is the aggregate population, and `has_more` is
false. `token_usage_by_model` additionally sums input, output, cache read/write,
and reasoning counters for executions that recorded numeric token usage; models
without usage evidence are omitted. If an exact-total bound is exceeded, affected
counters stop at the bound and `saturated: true` marks the values as incomplete.
`token_usage_by_account` sums the same counters by `usage_account`, falling back
to a valid `delegation.capacity.account` and then the adapter. The
`runs_without_token_usage_by_adapter` map counts terminal executions missing
usage, including older records. A recorded zero counts as usage. Subscription
runs have $0 marginal cost and are counted in tokens only.
Summary and cursor cannot be combined. JSON
is the machine interface; text includes the same summary counters.

Record pages retain the 1–200 limit (default 20). Follow `next_cursor` while
`has_more` is true, repeating the original filters. `total` counts the full
filtered creation window, not just the rows remaining after the cursor.
`next_cursor` is a bounded, versioned, opaque keyset cursor bound to journal
identity, filters, the first page's `as_of`, and the last returned creation
(timestamp, typed ID) pair. Limit may change between pages. Malformed,
unsupported-version, different-journal or changed-filter cursors return usage
exit 2, `diagnostic_code: recent_invalid_cursor`; no journal is created.

The cursor freezes a creation-time cutoff, **not a persisted state snapshot**.
States, acknowledgements and retention are live on each page; totals can change.
New records after the cutoff are excluded, and deleting the last returned row
does not invalidate its ordering boundary. Backdated inserted records can enter
the window. Restart the export when comparing a newly selected population.
No export acknowledges, deletes, backfills, refreshes native state, or contacts
Multica. Consumers combine independently identified host exports and must keep
host/journal identities and these completeness limits.

### Declared caller attribution

An invoking harness may explicitly set `AGENTCTL_CALLER_HARNESS` to one of
`hermes`, `claude-code`, `codex`, `cursor`, `omp`, `zcode`, `devin`, or `other`.
New native/delegated/continued and Multica-dispatched executions retain optional
`caller: {harness, provenance: "caller_declared"}`. The value is attribution,
not authentication or provider attestation. Unset/empty declarations and older
records remain unknown; the child adapter is never used to guess the caller.
Invalid declarations fail before new admission without echoing the value.
Read-only observation and result collection do not require a declaration.

Retries recover the original caller metadata; it does not change idempotency
semantics. The declaration is removed from inherited native/Multica process
environments to prevent nested agents from accidentally inheriting their
parent's identity. A child harness must explicitly declare its own caller.
`recent --caller unknown` selects unattributed records. No session IDs, prompts,
transcripts or credentials are added to the journal or exported.

### Stale recovery guidance

Stale/unreachable and integrity-conflicted inbox entries include structured
`recovery` guidance and read-only inspection actions. The route is derived from
recorded capability scopes and exact authority bindings, never an adapter name;
for Multica it needs only an exact issue binding (no run binding) and complete
profile, endpoint and workspace configuration.
`owner_process_only` says native process ownership is required; after the owner
exits it does not promise cancellation, resume or result recovery.
`bound_multica_authority` identifies the typed bound issue alias and points to
explicit refresh discovery or an already configured supervisor's status.
Otherwise the route is `unverified`.

Status/events read cached evidence. Explicit `await` can refresh a bound Multica
issue, but it journals observations and can acknowledge a terminal; inbox only
provides read-only help for that action. An unreachable process is not proof of
work failure or completion. The authority must reconcile conflicted evidence.
Inspection actions preserve explicit config/profile/journal scope; user-selected
journal paths can therefore appear in action argv, but execution working paths
and content remain omitted.

Caller attribution is preserved in execution-owned immutable metadata, so a newer reader can restore it after an older supervisor rewrites an execution envelope. Historical executions without attribution remain unknown.

`recent` durations use the current page observation time; the cursor `as_of` is only a creation-time cutoff. State, lifecycle timestamps, duration, and acknowledgement evidence are read live on each page.

### Progress timestamps

`status` and `recent` expose nullable `progress_at`: the observation time of the
latest newly recorded scoped progress, attention or terminal event, or a verified
launch/session, snapshot or result task-state change. Normalizing their source
label without a task-state change does not count as progress. Native state and
source-state transitions also record it; runner lease heartbeats do not. It is monotonic. Legacy records and execution
paths that have not recorded such evidence return null; never substitute
`created_at`, `updated_at` or a probe timestamp for unknown progress.

Supervisor probe results carry `probed_at` separately as attempt metadata.
Duplicate events do not advance `progress_at`; existing state-replay semantics
are preserved. These fields remain metadata and do not prove task acceptance or
successful answer collection.

Multica executions are refreshed only from the bound issue (`issue get`). The
Multica workspace event stream is retired (R24); agentctl never requests an
event page. An issue read that is unavailable (capability, dependency,
authentication, not found, timeout) leaves the row unreachable; a failed
`issue get` (nonzero exit or malformed output) is returned as a retryable error,
as for every Multica row. Neither falls back to events.

Duplicate events whose state/source-state is already applied are envelope no-ops.
An older nonterminal event cannot replace a newer observation during CAS retry;
any additional progress evidence is retained monotonically without changing that
newer state, liveness or observation. Unapplied terminal events still terminalize
nonterminal rows. Superseded events allow the page cursor to advance safely.

### Native owner errors and targeted orphan recovery

A native event write failure returns `execution_unknown` (exit 13), with
`diagnostic_code=native_event_write_failed`, `execution_id`, `event_kind`,
`event_sequence`, and content-free `journal_operation` and `journal_error_class` fields. The owner cancels
and reaps its child before returning and commits the actual terminal result.
The error includes `child_reaped`, `terminal_recorded`, and `state` when this
succeeds. A permanently unwritable journal reports `terminal_recorded=false`;
it cannot promise a durable terminal record. No automatic prompt replay occurs.

Failed delegate waits include `native_exit_code` when a child actually ran, and
`failure.code`, `failure.kind`, and the allowlisted first-stderr-line diagnostic
(`code`, SHA-256 fingerprint, byte count). Arbitrary stderr text is never stored.
A ZCode read-only preparation refusal has code `zcode_read_only_dotenv_present`,
`zcode_read_only_project_config_present`, or `zcode_read_only_slot_held` (other
preparation failures stay `zcode_read_only_unavailable`) and no child exit code.
`delegate --plan` returns the same `launch_constraints` object and refuses
before launch. `result` retains the full normalized outcome.

For a native execution stranded after its owner exited:

```sh
agentctl cancel exec-... --orphan-if-gone
```

This explicitly repairs that execution without calling native cancellation.
Under the journal write lock it checks the journal host, launch identity,
runner lease, and kernel process evidence. A live PID, active runner lease,
missing launch identity, foreign host, or unproven absence refuses with
`invalid_state` (exit 8) and no mutation. Proven absence records
`orphaned` / `owner_lost` with evidence, meaning the outcome is unknown.
Repeating the command on a terminal native execution returns the existing state.
It never forwards repair to Multica; ordinary `cancel` retains its native and
Multica behavior. The broader `reconcile --plan` / digest-checked `--apply`
workflow remains available.
