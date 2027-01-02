# State, security, and privacy

## State classes

### Optionally shared and versioned

- schemas and adapter manifests;
- knowledge-source registry entries and pinned source revisions;
- operator-defined roles and capability policy;
- reviewed model/executor routing policy;
- portable skills and runbooks;
- knowledge index metadata;
- public/nonsecret resource aliases.

### Shared through optional existing authorities

- durable-coordinator issues, runs, comments, ownership, and artifact
  references;
- operator-selected network service/resource contracts;
- Git branches, commits, PRs, and CI state.

### Host-local operational state

- execution envelopes;
- normalized journal and event cursors;
- bounded final result bodies, stored by default up to 1 MiB per execution;
- subscription definitions;
- callback outbox, acknowledgements, and dead letters;
- execution result-collection acknowledgements;
- opaque native resume references, including the native session id recorded
  when an execution finishes so a follow-up turn can name the exact session;
- transient steering requests, described below;
- last verified shared-context bundle.
- bounded daily release-check timestamps and public release metadata.

This state is namespaced by stable host word ID and local store generation. It
is not database-replicated between machines. The running supervisor performs bounded, default-on
[retention](configuration.md#journal-retention) of old acknowledged terminals. Cross-host callbacks exchange bounded metadata
documents and converge on full semantic dedupe keys; portable URIs keep the
origin host explicit.

A steering request is the one host-local record that holds instruction text.
It is an owner-only file under `steer/<execution-id>/` beside the journal,
written by `agentctl steer` and deleted by the owning process as soon as it is
applied, or by the caller when it withdraws. The owning process removes the
directory when it returns. Only the message digest and size are journaled. See
[Steering](steering.md).

### Never synchronized by `agentctl`

- raw prompts, reasoning, intermediate output, or transcripts;
- Hermes/Codex/Claude/Cursor/OMP session databases;
- authentication tokens, SSH keys, cookies, Keychain values;
- environment dumps;
- worktrees and uncommitted source;
- platform chat routing databases;
- arbitrary logs or product data.

Loose knowledge ingestion does not weaken these exclusions. Repository-level
ACL and sensitivity boundaries are checked before compilation; include globs
cannot override a source's exclusions or import credential-local/raw-data
paths. Every emitted unit retains source repository, commit, path, and content
digest provenance so removal or quarantine can target the actual authority.

## Filesystem policy

All mutable local state lives below `AGENTCTL_STATE_HOME`, then
`XDG_STATE_HOME/agentctl`, then the documented platform default. Cache data uses
`XDG_CACHE_HOME` or its platform equivalent. Resolved roots are shown by
`agentctl doctor` without exposing unrelated home contents. Unix defaults are
owner-only:

```text
~/.local/state/agentctl/       0700
~/.local/state/agentctl/**     0600 files / 0700 directories
~/.cache/agentctl/             rebuildable bundle/index cache
```

Temporary files use the same filesystem as their atomic destination when
required and are created owner-only. Symlink traversal and path escape are
rejected.

Prompt containment compares the resolved working root and resolved prompt path,
so aliases of the same root are accepted. Escaping directory links and symlink
prompt files remain denied, with a no-follow open below the resolved root.
`delegate` also accepts a prompt path that never enters the working root, since
`--prompt-stdin` already delivers the same bytes. It opens that file without
following links below its resolved directory. `run`, `continue`, `steer`,
`dispatch`, and `fanout` keep the containment rule.

Filesystem Unix socket paths must fit the platform's `sun_path` buffer, including
its terminating NUL: macOS permits 103 path bytes in its 104-byte buffer. Callback
validation and supervisor start/request return a typed `unixsocket.PathLengthError`
before connecting or creating state. Supervisor `run` and `status`, and Unix
callback subscription creation, report a
non-retryable `usage` error (exit 2), with `reason=unix_socket_path_too_long`,
`max_bytes`, and `path_bytes` details. Choose a shorter owner-only directory with
`supervisor run --socket /short/private/directory/s.sock` and use the same path
for `status`. No fallback socket or additional authority is created; native and
Multica-backed executions use the same local supervisor transport.

State writes take an exclusive store lock, write a checksummed record, flush
according to the command's durability class, and atomically advance the visible
revision. A second process either observes the old or new complete revision.
Read-only commands may take read locks and never repair state implicitly.

Permissions are verified on startup. A group/world-accessible state root causes
sensitive operations to fail closed with an exact remediation plan. File modes
do not protect against another process running as the same OS user; adapters and
callback commands are therefore treated as trusted code even though their
parsed output is untrusted data.

## Authentication and authorization

Word IDs are locators, never credentials.

Adapters use the native CLI's configured authentication. `agentctl` does not
extract or centralize tokens. Callback credentials are stored as local
references and redacted from plans, logs, process arguments, and event payloads.

Remote callbacks authorize:

- Tailnet/source identity;
- subscription ID;
- allowed event scope;
- request signature and freshness;
- replay/idempotency key.

The host word ID and Tailnet reachability are locators/evidence, not signatures.
Webhook canonicalization, acknowledgement, retry classification, redirect, and
destination-resolution rules are normative in
[Events, subscriptions, and callbacks](events-and-subscriptions.md#webhook-protocol-and-security).

A valid callback cannot mutate or cancel an execution unless it uses a separate
explicit mutation capability.

## Output sensitivity boundaries

agentctl does not implement caller roles or role-dependent rendering. Normal
`status` and `result` projections omit execution working-directory and
repository paths plus opaque native source IDs. Events and callbacks carry
bounded normalized metadata rather than prompts, transcripts, or result
bodies.

Operator-facing diagnostics are intentionally more explicit: configuration
provenance, data inventory, bootstrap status, and install plans can expose
selected local paths, content digests, host-scoped IDs, and artifact metadata.
Treat their JSON as operator-private and redact it before sharing. Credentials
remain forbidden from configuration and normalized journal records rather than
being protected by an output-role system.

## Result storage and event minimization

Normalized events contain state and references, not full native output. By
default, the local journal stores the final UTF-8 outcome body, bounded to 1 MiB
per execution. The explicit `result` command returns it; status, subscriptions,
callbacks, and ordinary events do not copy that content. A successful `result`
or terminal `await` also records a collection acknowledgement so
`recent --unreconciled` can name work that finished but was never read. `--no-store-result`
records an omission tombstone when the caller deliberately does not want result
content persisted. Artifact events identify kind, authority, digest, and
retrieval reference without copying content.

### Retention and cleanup

The running supervisor defaults to retaining acknowledged, terminal, lineage-free
records for 14 days. `journal.retention.enabled=false` is the host-local kill
switch; `journal.retention.days` changes the cutoff. Each pass freezes up to 64
candidates, commits bounded batches for up to ten seconds, and resumes after
fifteen seconds while candidates remain; a candidate that gains a protection is
dropped and counted as deferred. No automatic acknowledgement or physical
compaction occurs; `agentctl data compact` reclaims file space on request. Unacknowledged records, including pre-tracking
terminals, remain protected from automatic deletion. Native or Multica authority
is never changed by retention; source bindings past the cutoff are removed with
the execution. Operators must still include the journal in their local
data-handling and backup policy.

bbolt reuses freed pages but never shrinks the file. `agentctl data compact
--dry-run` reports the compacted size; `--apply` rewrites the journal in place.
It clones the journal under the shared lock, compacts and verifies the clone
with no lock held (bbolt check plus a bucket, sequence, key and value
comparison), and writes back under the exclusive lock only if no transaction
committed since the clone. A commit in between refuses the apply with a
retryable `conflict` (`journal_changed_during_compaction`) and leaves the
journal unchanged. The bbolt transaction ID is preserved, because agentctl
stores transaction IDs and treats a stored ID above the current one as
corruption, and the inode is kept, because clients waiting for the lock hold a
descriptor to it. The written journal is re-read and compared by SHA-256.
Only the write-back runs under the exclusive lock, but on a large, fragmented
copy-on-write journal it still takes seconds per GiB (`exclusive_lock_ms`), so
run `--apply` in a quiet window, for example with the supervisor stopped. A
pre-compaction backup stays in the work dir (default `<journal>.compact`) until
the operator deletes it.

`agentctl data inventory` is a read-only aggregate of the journal file,
logical bucket bytes, record counts, terminal/nonterminal executions, outcomes,
and stored result bytes. `agentctl data cleanup --before <RFC3339> --plan` is
also read-only. It selects terminal, lineage-free executions strictly
before the cutoff and reports the selected execution, record category,
logical byte count, protected execution and protection reason. Diagnostic
siblings appear as `diagnostic_file` (name, bytes, SHA-256) per execution, with
`diagnostic_files` and `diagnostic_bytes` totals. Those proofs participate in the
plan digest. Planning creates no files, including cache locks. Each plan selects
eight executions by default (`--limit` accepts 1 through 512), each with up to
128 events. The digest binds the selected executions, so apply repeats `--limit`. `has_more` means another
plan is needed after applying this batch. An eligible item's `partial=true`
means only its selected event/index/dedupe triples are removed; the execution,
outcome, terminal event, latest event, acknowledgement and mutation bindings remain until a
later final batch. Events that a terminal execution can still ingest (such as
artifacts) keep their original event and dedupe records until that final commit;
only kinds already refused on terminals can be forgotten in partial batches.
A candidate whose metadata or replayable events cannot fit one final batch is
reported protected with `cleanup_final_batch_too_large`; planning continues to
later candidates. Counts describe selected records, not the full history.
Metadata and event scans use pages of at most 128 rows or 256 KiB (one oversized
row is permitted). The journal handle closes between pages and commits.

Deletion requires `--apply --plan-digest <sha256:...>`. Apply recomputes the
bounded plan and rejects it before deleting anything if its digest changed.
Paged metadata reads release the journal between pages, so writers may commit
during a scan; the scan only nominates candidates. Each delete commit then
re-proves its target inside the same write transaction: the target's own
records and events must be byte-identical to the plan, every execution or
idempotency record that names the target must be one the plan judged, and
subscriptions, deliveries, ANX links and the acknowledgement epoch are
re-evaluated. Concurrent references to the target fail closed; unrelated writes
no longer invalidate the proof (agentctl#141). All lineage-linked records are conservatively retained, including
fully terminal lineages. Final commits delete the execution, outcome, remaining
events, indexes/dedupe records, terminal index, internal caller/delegation snapshots and result acknowledgements together.
Request-key records become compact replay tombstones in the same commit, keeping
only the key, input digest and original execution ID. Their original plans,
caller/delegation metadata, and answers are not retained. `replay_tombstones`
counts retained refusal records; `logical_bytes` subtracts their retained bytes.
An identical key/digest returns non-retryable `conflict` (exit 8) with
`diagnostic_code=execution_replay_expired`, refusing to relaunch. Changed inputs
still conflict. The tombstone has no automatic expiry. Older binaries reject its
unknown object type rather than launching new work. Every event batch is limited to 128 events
and 256 KiB of event/dedupe values (one oversized event is permitted).
Apply is not globally atomic: cancellation, busy journals or new protections
can stop it after committed batches. Errors expose `cleanup_progress` with
committed batches, events and executions. Review a fresh plan before retrying;
committed progress is never rolled back. Constant writes can defer the stable
protection snapshot; retention does not weaken safety to make progress. Before dropping records, apply
removes their private diagnostic siblings, including legacy random filenames
explicitly referenced by an outcome. Arbitrary paths and symlinks fail closed.
Capture, oldest-first eviction and cleanup apply share a nonblocking cache lock.
A removal failure preserves the journal records; a later database rollback can
leave a missing cache file, never untracked output left by cleanup.
It is idempotent when the caller reviews the resulting empty plan before a
repeat apply. The logical byte estimate does not promise immediate shrinkage of
the bbolt file; no physical compaction is performed.

A terminal execution whose result no caller has collected is protected with
reason `result_unreconciled`. Cleanup reclaims space; it must not double as an
acknowledgement that somebody read the outcome, so the default policy refuses to
delete evidence that was never delivered. `protected_unreconciled` counts those
executions in the plan. `--include-unreconciled` is the explicit opt-out. It
participates in the plan digest, so a digest reviewed under one policy can never
authorize the other, and an applied opt-out plan warns that uncollected results
were deleted. The protection is gated on the journal's acknowledgement epoch:
terminals that predate acknowledgement tracking can lack a stamp and stay
manually eligible, so an old journal does not become permanently uncleanable.
`pre_tracking_unreconciled` counts those old unacknowledged terminals even when
`--include-unreconciled` is set; inspect that count before applying a manual plan.
Automatic retention always requires an explicit acknowledgement. `agentctl result --unreconciled` collects the retained
backlog, after which those executions become eligible normally.
`agentctl reconcile --apply` can stamp that same collection boundary in bulk
for completed and cancelled terminals older than `--collect-older-than`, with
source `bulk_reconciled`, without reading result content. Apply requires the
`plan_digest` from `--plan` and writes nothing when that digest no longer
matches. Failures, orphans, and integrity conflicts are not stamped unless
`--include-failures` is explicit. The stamp is an operator acknowledgement
that the result will not be collected, not a claim that its content was
reviewed. It is visible on `recent` and `status` as `acknowledgement_source`
and is recorded as an `acknowledged` event. That event stays in the journal
and is not delivered to a subscription unless the subscription's kind filter
lists `acknowledged`. Because cleanup treats any
acknowledgement as collection, a `bulk_reconciled` stamp makes those results
eligible for `data cleanup` deletion once they are older than the cutoff.

Nonterminal graphs, partial parent/supersession graphs, unexpired active or paused subscription
filters/cursors/coordinators, and every retained outbox delivery or receipt are
protected. Promotion-linked executions are conservatively never eligible in
this preview because those records can encode authority handoff and recovery
state. Stopped subscriptions alone do not protect a graph, but their retained
deliveries and receipts do. Cleanup never removes subscription, outbox,
receipt, or promotion records themselves. ANX registrations commit a monotonic
`anx_run_links` stamp before spooling or sending a link; these targets remain
protected after collection or spool expiry. Legacy pending, dead and delivered
spool references also protect cleanup. Past the cutoff, request-key replay
and cached source bindings expire with the execution in both automatic and
manual cleanup: answer recovery ends, and a small durable refusal tombstone
keeps the key from silently launching duplicate work.

CLI inventory and supervisor recovery close the journal between pages, including
nested event-index inventory walks. Their aggregate listings are advisory across
pages; they do not promise a single point-in-time snapshot. Recovery and label
queries filter stored state/labels before hydrating immutable bindings. Long-lived
await-any label-prefix scans release the handle between pages and read only each
page's acknowledgement records, preserving deterministic match ordering across
an advisory paged scan. Pending
supervisor outbox scans are read-only and can coexist with other readers.

Generic extraction diagnostics are a separate cache: mode-0600 files named
`failed-output-<execution-id>.txt`, each at most 64 KiB, at most 128 files
(8 MiB) per journal directory. Capture evicts oldest modification times first
(name breaks ties), including uncollected diagnostics; a retained pointer may
therefore be missing. `--no-store-result` disables capture. No journal records
are automatically reconciled or mutated by eviction.

Debug logs are never required for normal correctness and have a separate
retention switch. Secret scanning fixtures cover errors and malformed native
output.

## Command safety

- Read-only commands have no hidden refresh/fetch/cache-write behavior except
  the documented invocation-triggered release updater. In default `auto` mode,
  the foreground command only reads binary-global owner-only state and, when a
  daily check is due, starts a detached short-lived worker. That worker performs
  the bounded network and managed-install writes independently and exits; it
  never opens the journal or creates a service. `notify` limits the exception to
  public release metadata and timestamps plus a typed warning, and `off`
  disables it. Live capability and doctor probes are bounded, declared read-only
  checks and report freshness;
  a probe that mutates a native cache is not used as a read. `result` and a
  terminal `await` declare `local_operational_write` because they stamp
  collection.
- Native commands are passed as argv, never reconstructed shell strings.
- Callback command adapters receive a path to an event document.
- Mutations use exact IDs/context references and idempotency keys.
- External side effects require explicit mode and appear in `--plan`.
- Destructive cleanup reports exact paths/bytes/retention before action.
- `bootstrap update` is the explicit local reconciliation boundary: detection
  is automatic within the command. Canonical manifest-bound skill assets,
  digest-matching unmarked skill copies, documented instruction pointers, and
  already-managed supervisor files may be changed. New services, legacy-copy
  removal, and permission-granting flags remain explicit. Instruction-pointer
  writes can be disabled with `bootstrap.instruction_pointers=off`.

## Threat boundaries

The initial design assumes:

- a local unprivileged user may run several trusted harnesses;
- a native agent may emit malformed or adversarial output;
- callback delivery may be duplicated, reordered, delayed, or replayed;
- a backend may report success incorrectly;
- a shared context publisher may be stale or temporarily unavailable;
- machines may have different adapter/backend versions.

Therefore all native output is parsed as untrusted data, external success claims
are independently verifiable, callbacks are idempotent, and version skew is
reported before critical dispatch.

The initial threat model does not defend a journal from a malicious process
already executing as the same user with unrestricted filesystem access. Stronger
isolation requires OS sandboxing or a separate service identity and is not
implied by owner-only modes.

## Recovery

- Journal append and sequence allocation are one atomic transaction. Cursor
  advancement is a separate atomic acknowledgement transaction, so a crash may
  redeliver but cannot skip an unacknowledged event.
- On restart, nonterminal executions are re-probed before events resume.
- Unavailable evidence sets liveness/integrity unknown while retaining the last
  known state. `orphaned` requires proof that the exact attempt cannot continue
  and no authoritative result can be recovered.
- Delivery retries resume from durable receipts/outbox.
- Corrupt local operational state can be quarantined and rebuilt without
  mutating native or Multica authority.

Recovery never treats local absence as proof of remote absence. Promotion first
queries the authority-owned idempotency key, callback recovery retains delivery
and event IDs, and alias recovery compares full source fingerprints. Quarantine
is an explicit local write; read-only commands report corruption and a plan.
