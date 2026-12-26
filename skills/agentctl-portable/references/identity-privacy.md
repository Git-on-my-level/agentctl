Load this before a mutation ID, journal cleanup, retention, or stderr handling. Do not store raw stderr or treat a label as a mutation target.

`agentctl help <topic>` wins if this file and help differ.

---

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
A recognized Grok diagnostic or Codex stream disconnect can replace an
unclassified warning. Only the first 4096 bytes are classified against fixed patterns; unknown lines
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

Journal cleanup plans select eight executions by default (`--limit` 1-512)
and 128 events per execution, using short paged reads with the journal closed
between pages. Apply repeats the same `--limit`.
Review the digest, apply it, then review a fresh plan while `has_more=true`.
An eligible `partial=true` removes only selected event triples; identity,
outcome, terminal event and highest sequence remain collectable until a final batch. All
lineage-linked executions and uncollected results remain protected. Apply
rechecks the target's protections inside each delete commit, so unrelated writers
do not invalidate it; a busy journal, cancellation or a new reference to the target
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
conflict. Use a distinct key for deliberate new work. Physical compaction is never
automatic; `agentctl data compact --dry-run|--apply` rewrites the file in place,
preserving its transaction ID, and refuses when a writer commits meanwhile.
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
ANX run links and unexpired paused subscriptions are protected. Past the cutoff,
request keys become refusal tombstones and source bindings (including Multica)
are removed with the execution, in automatic and manual cleanup alike. ANX stamps commit before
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

