Load this before `await`, `recent`, `children`, `subscribe`, `reconcile`, or `dispatch`. The matching `agentctl help` topic wins if they differ.

`agentctl help <topic>` wins if this file and help differ.

---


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
children. Covered-only exits never auto-continue. On Linux and macOS,
`open_child_await` warns when a native parent exits with a live exact-ID await
on a direct child tagged with the parent's managed execution ID. Check
`child_exit_guard.open_await_id` for one example. Finish your waits before
ending the turn, including external CI waits that agentctl cannot observe.
Inbox rechecks after waiter death/cancellation or subscription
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
applies Cursor `--force`, Antigravity `--dangerously-skip-permissions`, Claude
Code `--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP
permission approval only from `delegation.unattended_coding_permissions`, and
never on read-only access. Codex delegates keep `--sandbox workspace-write`
with `approval_policy="never"`; they do not use a permission-bypass flag.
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

