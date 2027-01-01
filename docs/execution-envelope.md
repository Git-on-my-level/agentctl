# Execution envelope and lifecycle

## Purpose

The execution envelope is the smallest common operational record needed to
observe one bounded attempt across a native agent CLI or Multica. It is not a
task, issue, conversation, or scheduling record. Native sessions remain
authoritative in direct mode; the exact Multica issue and run remain
authoritative in Multica mode.

## Core record

```json
{
  "schema_version": 1,
  "id": "exec-purple-monkey-dragon-river-candle-meadow",
  "origin_host_id": "host-amber-willow-orbit-tiger-harbor-gentle",
  "revision": 7,
  "authority": "native",
  "adapter": "codex",
  "mode": "direct",
  "acquisition": "launched",
  "state": "running",
  "liveness": "alive",
  "source_state": "turn.started",
  "source_bindings": [
    {
      "kind": "codex_thread",
      "alias_id": "source-velvet-comet-maple-badger-valley-sparrow",
      "fingerprint": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "opaque_id": "redacted-in-normal-output"
    }
  ],
  "capabilities": {
    "negotiated_at": "2026-08-10T18:00:00Z",
    "adapter_version": "0.1.0",
    "backend_version": "verified-version-string",
    "items": [
      {"name": "events", "status": "supported", "source": "native_stream"},
      {"name": "resume", "status": "supported", "source": "native_cli"},
      {"name": "cancel", "status": "unavailable", "source": "manifest"}
    ]
  },
  "labels": ["review", "retrieval"],
  "cwd": null,
  "repository": null,
  "parent_execution_id": null,
  "supersedes": [],
  "superseded_by": null,
  "promotion": null,
  "created_at": "2026-08-10T18:00:00Z",
  "started_at": "2026-08-10T18:00:01Z",
  "updated_at": "2026-08-10T18:00:10Z",
  "terminal_at": null,
  "observation": {
    "source": "native_stream",
    "integrity": "verified",
    "observed_at": "2026-08-10T18:00:10Z",
    "fresh_for_seconds": 15
  }
}
```

`mode` answers who owns the lifecycle (`direct` or `multica`). `acquisition`
answers how this envelope was obtained (`launched`, `attached`, or `promoted`).
They are independent; treating `attach` as a lifecycle mode would make an
attached Multica run contradictory.

`revision` is a host-local monotonically increasing optimistic-concurrency
value. It is not a source-authority revision. Paths and opaque source IDs are
operator-private and omitted or redacted in normal output. Alias IDs and source
fingerprints follow [Identifiers](identifiers.md).

Optional `token_usage` retains native numeric input, output, cache read/write and
reasoning counters, never token or reasoning text. Aggregation is bounded by the
exact-JSON-integer range; `saturated: true` explicitly marks an exceeded bound.
For a failed Codex turn without stream usage, agentctl can use the cumulative
rollout totals since launch. A resumed thread requires a readable pre-launch
snapshot in the same bounded tail.
Delegated executions record a short `usage_account` label. A pool account takes
precedence over the effective Codex or Claude home basename, the OpenCode model
provider, or the harness label. Remote receipts use routing information available
locally. `billing: "subscription"` identifies subscription routing for Codex,
Codex Cloud, Claude Code, Claude Cloud and OpenCode with Morph. For local
launches, billing is omitted (unknown) when the child environment contains
`ANTHROPIC_API_KEY` for Claude or `OPENAI_API_KEY` or `CODEX_API_KEY` for Codex.
This check uses only variable names, including inherited entries.

Optional `usage_window` records the last Codex rollout rate-limit snapshot.
`plan` is a short identifier. Each of `primary` and `secondary` can supply
`_used_percent`, `_window_minutes` and `_resets_at` (UTC RFC3339). Zero percent
is a valid reading. Over-quota readings can exceed 100%. The percentages describe account usage at that point in time.

Optional `rate_limit` retains
the latest structured OpenCode 429 retry: attempt, `retry_after_ms`,
`next_retry_at`, an allowlisted content-free provider error type and numeric
`http_status`. Later progress clears stale retry metadata; terminal rate-limit
failure retains it. A local completion/extraction diagnostic keeps its own
failure code while the retry record stays separate metadata.

`labels` are optional exact operator metadata used for host-local discovery.
An execution accepts at most 16 unique lowercase tokens, each at most 128
characters and matching `^[a-z][a-z0-9_.-]{0,127}$`. Labels are visible
metadata; callers must not put secrets or prompt/result content in them. They
never authorize dispatch or mutation.

`deadline_at` is the optional absolute UTC deadline negotiated for the native
execution. It is distinct from an observer's wait budget. Generated continuation
actions may use `await --through-execution-deadline`, which resolves this durable
deadline at invocation time and allows bounded terminalization grace.

## State and liveness

Normalized state is authority outcome, while liveness is observation evidence:

```text
state:     created starting running waiting attention completed failed cancelled orphaned
liveness: unknown alive blocked exited unreachable
```

Terminal states are `completed`, `failed`, `cancelled`, and `orphaned`.
`orphaned` means the adapter proved that the bound attempt cannot continue and
no authoritative terminal outcome can be recovered; temporary inability to
observe is `liveness: unreachable`, not orphaning.
An exit code of zero without a structured authoritative terminal record is
`orphaned` with `result_extraction_failed`, not `failed`: process success does
not prove agent success, while observer failure must not claim agent failure.
`agentctl reconcile --apply` may also record `orphaned` with failure code
`owner_lost` when the launcher-recorded PID is provably gone and the last
observation is older than the requested stale bound. The PID is the `launch`
record written at process start, not a numeric session id. That transition is
an explicit operator action bound to the reviewed `plan_digest`. It claims
neither success nor failure, and an unreachable liveness reading by itself is
not enough. Rows with no launch record stay `ownership_unproven` unless
`--include-legacy-unproven` is set. That path requires native authority, a
matching journal host id, and a last observation older than
`--legacy-stale-after` (default 168h, minimum 72h). Its evidence is
`heartbeat_absent`: the runner heartbeats every 10 seconds, so a multi-day gap
is evidence the owner was not observed, not proof a process is gone. If the
legacy numeric value is a PID that currently exists, the row is left unchanged
and reported `legacy_pid_present`, without comparing start time. A PID whose
absence cannot be proved is left unchanged and reported `legacy_pid_unproven`. The outcome
is `orphaned` with `owner_unproven_legacy`, never `owner_lost`.

`attention` means work may continue but an external decision or intervention is
currently required. `waiting` is non-actionable waiting on an external event.
Uncertainty does not overwrite the last known state: it changes liveness and
observation integrity to `unknown`.

## State invariants

- State transitions use compare-and-swap on `revision`; concurrent stale writes
  return `conflict`.
- A terminal state never transitions to nonterminal for the same execution ID.
- An adapter accepts terminal only after the strongest negotiated authoritative
  recheck. Contradictory later evidence follows the terminal-conflict rule in
  [Events](events-and-subscriptions.md), without rewriting history.
- A resumed turn stays in one execution only if the authority, exact source
  binding, and task contract all say it is the same attempt.
- A different native session, Multica run, owner reassignment, or retry attempt
  creates another execution. `supersedes` records directed continuation, while
  promotion records authority transfer; those are distinct relationships.
- A follow-up turn sent with `continue` is another execution on the same
  native session: it `supersedes` the turn it continues, and that turn's
  `superseded_by` is assigned when the follow-up completes.
- Supersession links are acyclic. `superseded_by` is assigned once. A merge may
  supersede several attempts, but one attempt has at most one continuation.
- Observation freshness and liveness are independent of state.
- Completion is not acceptance evidence. The parent/coordinator verifies
  required artifacts and acceptance criteria through their actual authority.

## Terminal outcomes

Every newly terminalized direct execution records one versioned outcome in the
same journal transaction as terminal state, the terminal event, and callback
fan-out. `agentctl status` stays metadata-only and, when a native turn failed,
includes the bounded failure projection (`category`, `message` of at most 200
characters, `native_code`) without prompt or answer text. Events remain
metadata-only and expose only the normalized failure code. The explicit
`agentctl result <execution-id>` read returns the bounded final content and
the same failure details. A successful `result`, and `await` when it returns
a terminal state, write one acknowledgement stamp in a separate journal bucket.
That stamp is how `recent --unreconciled` decides collection; it does not rewrite
the execution envelope or bump `revision`. `recent` and `status` report
`acknowledgement_source` as `result`, `await`, or `bulk_reconciled`. A bulk
stamp also appends an `acknowledged` event and makes the execution eligible
for `data cleanup`. Terminals whose `terminal_at` is
strictly before the journal's acknowledgement epoch — set on the first write
open of a build that tracks acknowledgements — are treated as already
reconciled so existing journals do not require a user-facing migration.
Stored content or a structured failure is required
by default so a successful retrieval cannot be mistaken for an empty outcome;
`--allow-empty` is the explicit metadata-only escape for omission tombstones or
legacy records. Its `result_ref` is the execution's portable
`agentctl://host-.../exec-...` URI, so callers never locate native session or
rollout files.
`agentctl await <execution-id> --content` combines waiting with exact content
delivery and collection acknowledgement. Native `delegate --detach` hands
observation to an independent process while keeping this same execution envelope;
see [generalized lifecycle](generalized-lifecycle.md).

`agentctl result <execution-id> --content` is the shell-friendly dereference:
it writes the exact stored UTF-8 text, without a JSON envelope or an added
newline, and stamps the same acknowledgement only after successful delivery.

Availability is explicit: `stored`, `omitted_by_policy`,
`unavailable_at_source`, or `legacy_not_recorded`. `--no-store-result` writes
an omission tombstone. Final text is UTF-8, at most 1 MiB inline, and includes
a digest only when complete. The outcome never contains prompts, reasoning,
tool chatter, token streams, or arbitrary native stdout/stderr.

Terminal Multica issue executions currently project
`unavailable_at_source` because the verified adapter observes lifecycle events
but has no result-content route. Use `result <id> --allow-empty` when the
metadata-only terminal result is sufficient.

Stored text content may include a bounded `source` label such as
`assistant_terminal_result`, `assistant_message_fallback`,
`assistant_reasoning_fallback` for an OpenCode answer after `</think>`, or the generic
`terminal_result`. `agentctl result` can assert that provenance and a
caller-selected minimum byte count. The semantic `assistant` requirement
accepts standard assistant sources and the documented assistant fallbacks.
A failed native turn records one
allow-listed diagnostic: `category`, a fixed message of at most 200 characters,
and `native_code` when the stream provides a structured code. Capacity and
overload (`server_overloaded`, or a message that says the provider is at
capacity) are retryable. ZCode provider code `1308` and HTTP `429` are retryable
capacity failures; a valid reset time may be included in the bounded message.
Other ZCode diagnostic words go through the shared classifier: `usage limit
reached` is capacity, while generic quota/rate-limit wording is
`quota_exceeded`. `status`, `result`, and a failed `delegate --wait` include that
reason. Terminal events expose only the
normalized failure code.

## Workspace provenance and active owners

### Native child environment

Every native child launched for a persisted execution receives these metadata
variables, sourced from the execution record after it is committed:

| Variable | Value |
| --- | --- |
| `AGENTCTL_EXECUTION_ID` | Typed `exec-*` execution ID |
| `AGENTCTL_ADAPTER` | Normalized adapter name |
| `AGENTCTL_HOST_ID` | Journal `origin_host_id` |
| `AGENTCTL_LABELS` | Labels joined with commas, preserving record order |
| `AGENTCTL_AUTHORITY` | `native` |

Labels match `^[a-z][a-z0-9_.-]{0,127}$`, so commas cannot occur in a label
and the joined value is unambiguous. These variables carry no credentials.
Existing context handles keep their meanings: `AGENTCTL_CONTEXT_PATH` is a
local path and `AGENTCTL_CONTEXT` is an artifact reference.
`AGENTCTL_CONTEXT_FINGERPRINT` identifies the selected context instruction;
it is not an execution ID. Multica-authority dispatch does not launch a local
child and does not set this native child environment contract.

A direct native launch records `cwd` and, when Git can identify the launch
directory, an immutable `workspace` snapshot in the host-local execution
journal. The snapshot contains the repository root, the per-worktree Git
directory, the shared Git common directory, HEAD object/ref, and any launch-time
merge, rebase, cherry-pick, revert, or bisect markers. The per-worktree Git
directory distinguishes linked worktrees; a clean index is deliberately not
treated as evidence that no execution is using one.

Paths remain omitted from ordinary `run`, `status`, and `result` output. The
explicit read-only query is:

```bash
agentctl workspace owners
agentctl workspace owners --path /absolute/path/to/worktree
```

The v1 machine document is described by
`schemas/workspace-owners.schema.json`. Its authority is only the local
agentctl execution journal. An owner means a nonterminal execution was launched
from the recorded worktree; it is not an exclusive lease, does not prove the
native process is currently alive, and does not cover work started outside
agentctl. Consumers must inspect execution `state` and `liveness` separately.
`exclusive` is therefore always false.

Executions written before workspace provenance was introduced remain valid.
Active legacy rows are counted as `unattributed_nonterminal_count`, making
`evidence_complete` false. A cleanup tool can fail closed on that incomplete
evidence instead of converting missing metadata into an unsafe all-clear.

## Source bindings and authority

`source_bindings` retain exact local adapter bindings. A direct execution
normally has one native session binding. A Multica execution may have project,
issue, run, and native-worker bindings, but run state is primary liveness and
issue state is secondary workflow.

Bindings have a full fingerprint for reconciliation, a user-facing word alias,
and an optional opaque ID. Core code never dispatches by display label. Removing
the local journal may lose host-local aliases but does not delete or mutate the
native session or Multica records.

## Negotiated capabilities

Capabilities are an immutable snapshot for this envelope revision, not a guess
from adapter name. Each item records `supported`, `degraded`, or `unavailable`,
the evidence source, and optional constraints. A later probe writes a new
execution revision. Critical mutations re-negotiate if the snapshot is stale;
read-only commands may return the stale snapshot with freshness.

The manifest/probe contract is defined in [Adapters](adapters.md). Unknown
capability names are preserved by readers. A caller requesting a capability
with unknown semantics must fail closed rather than assume support.

## Task contract metadata

The envelope may contain a bounded summary or reference, not the full prompt:

```json
{
  "objective_summary": "Review the bounded design contract",
  "side_effect_boundary": "read_only",
  "acceptance_ref": "context-gentle-comet-maple-badger-valley-sparrow",
  "expected_artifact_kinds": ["report"],
  "continuation": {"same_session_required": true}
}
```

For Multica, the issue is authoritative for this contract. For direct work, the
launching parent supplies it with `agentctl run --task-contract <json-file>`.
The input is strict UTF-8 JSON: unknown fields and null typed fields at any
nesting level fail before launch, the file must be a regular non-symlink no
larger than 64 KiB, and stdin remains available for explicit prompt delivery.
`objective_summary` is at most 2048 bytes;
`side_effect_boundary` and up to 16 unique `expected_artifact_kinds` use the
bounded lowercase-name vocabulary, with names at most 64 characters. The
summary must be bounded and redacted; prompts, reasoning, transcripts, and
native session databases are excluded. Status and result retain this metadata,
but execution terminal state always renders acceptance as externally required
rather than claiming that an artifact or acceptance authority was verified.

The strict launch-file contract is published as
`schemas/task-contract-input.schema.json`. It does not retroactively tighten
the stored execution-envelope v1 schema: v1 readers continue to accept empty
task-contract objects, empty legacy artifact arrays, and unknown extension
fields written by an older or newer compatible producer. New launch files fail
on those no-op shapes and on unknown fields before any execution is created.

## Parent, child, and supersession

Parent/child links express observation and callback relationships, not
automatic scheduling. A parent remains responsible for synthesis unless an
external authority such as Multica explicitly owns orchestration. Children get
a bounded objective, execution/context handles, callback destination, and
artifact expectations; they do not inherit credentials or raw parent history.

Supersession changes the recommended continuation target but never retargets an
old ID or cursor. Reads of a superseded execution return the record plus an
exact `next_action` for its replacement. Mutations against it fail with
`invalid_state` unless the command explicitly permits historical cleanup.

## Promotion as a recoverable saga

Promotion creates a new Multica execution envelope and links it to the direct
source; it does not change the direct envelope's authority or move its native
session. The promotion key derives from the source execution's origin, source
fingerprint, destination authority scope, and caller idempotency key. It excludes
timestamps and mutable summaries.

The recoverable states are:

```text
planned -> authority_created -> bindings_recorded -> active
                                      \-> recovery_required
```

The adapter must persist or query the exact promotion key in Multica-owned
metadata before it may advertise `promote: supported`. After a crash, recovery
queries that key and links the existing issue/run; it never creates a second
issue because the local receipt is absent. If Multica cannot support exact key
lookup, promotion fails with `capability_unavailable` rather than claiming
cross-restart idempotency.

The handoff contains only verified findings, bounded evidence references,
remaining acceptance criteria, source aliases, and SHA-256 digests for the
portable skill, selected context, and handoff content. The description is sent
on stdin; local file paths, prompts, transcripts, and credentials are excluded.
The same provenance is persisted in the destination task contract and promotion
event. Partial failure leaves the created Multica issue authoritative and
reports recovery actions. It is never rolled back by deleting authority-owned
work.

Promotion and continuation are separate choices. When requested, supersession
links the new execution and subscription rotation follows the two-phase rule in
[Events](events-and-subscriptions.md). Otherwise both executions remain active
and independently observable.

## Retention

The running supervisor performs bounded
[retention](configuration.md#journal-retention) of old acknowledged, lineage-free
terminals. Result bodies are
stored by default up to 1 MiB per execution and remain in the owner-only local
journal until bounded supervisor retention or a digest-bound
`agentctl data cleanup` operation.
Artifact content is not copied by default.

Alias bindings, source fingerprints, promotion receipts, and supersession links
must outlive every reference to them. Cleanup plans exact execution graphs,
record categories, logical bytes, and protected references, then rejects apply
if the reviewed plan digest changes. Promotion-linked executions remain
protected in the preview. Retention remains an operator decision, not a
compatibility guarantee.

Native failures record content-free `failure.stderr` correlation metadata for
the first nonempty stderr scanner line: an allow-listed `code`, `hash` (the
first 96 bits of SHA-256, prefixed `sha256:`), and full `bytes` length excluding
the newline. A classified Grok line, a Codex `stream_disconnected` line or
a Codex Cloud `cloud_turn_active` line supersedes leading unclassified warnings.
For compatibility with older readers, active turns use `failure.code` of
`cloud_turn_active` and `failure.stderr.code` of `unclassified`.
Codex SSE and WebSocket disconnects
are retryable network failures. Classification examines at most 4096 bytes against fixed patterns
for capacity, authentication, workspace trust, approval, quota, missing model,
missing executable, permission denial, network and invalid arguments; other
lines are `unclassified`. `failure.message` is always a fixed diagnostic template.
Arbitrary stderr, even pattern-redacted text, is never journaled or used as an
answer. The legacy `message_source: stderr` marker is ignored when projecting
older outcomes and omitted from new writes; no historical journal rewrite runs.
Existing private mode-0600 diagnostic files are unchanged; no new raw-stderr
storage is introduced. Events contain no stderr text or correlation metadata.
Authentication is classified before capacity. Only Codex `server_overloaded`
or the exact sentence "Selected model is at capacity. Please try a different model."
and ZCode provider `1308` or parsed HTTP `responseStatus: 429` prove capacity.
A bare native/provider `429`, negated or incidental capacity wording does not.

A missing answer records `unavailable_reason: native_answer_missing`;
Multica's absent result route records `multica_result_route_unavailable`.
These reasons explain availability without treating a completed source as failed.

New generic-process clean exits without a structured terminal result are
`failed` with code `result_extraction_failed`. When result storage is enabled,
up to 64 KiB of stdout is retained in a mode-0600 `failed-output-<execution-id>.txt` file
beside the private journal. Explicit result metadata includes a local
`output_ref` (at most 1024 bytes) and `output_truncated` when applicable;
`output_capture_error: output_capture_failed` explains a failed capture.
This diagnostic file can contain native output and is not a verified answer.
The per-journal cache holds at most 128 files (8 MiB), evicting oldest
modification times first, including uncollected diagnostics. An `output_ref`
may subsequently be missing. Cleanup plans include sibling filename, size and
SHA-256 in their digest; cleanup apply removes files before their records. `--no-store-result` disables this capture. Historical journal
records are not rewritten or reconciled by these changes.

## Child exit metadata

Native terminal commits may include `uncollected_children` on both execution and
outcome, plus `child_exit_guard` on the execution. `auto_continuation_of` marks
the one automatic collection turn and is immutable launch provenance. These
fields do not change the original terminal state, answer, replay key or native
authority. See [child work](child-work.md#native-exit-safeguard) for the complete
waiter, warning, inbox, kill-switch and continuation contract.
