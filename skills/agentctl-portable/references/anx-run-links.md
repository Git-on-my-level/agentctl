Load this before labeling a run to an ANX card or repairing an orphan. Registration never blocks the run.

`agentctl help <topic>` wins if this file and help differ.

---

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
