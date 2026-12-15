# Offline checkpoint

Build with `go build -o checkpoint ./tools/checkpoint` and test with
`go test -race ./tools/checkpoint` from the agentctl module. This standalone
tool reads local files and stdin only. One packet covers one host-qualified
execution. Native sessions and Multica remain authoritative. The tool never
launches, retries, acknowledges, fetches, or verifies external work.

## Save and recover

Use a trusted owner-only directory (0700) on a local filesystem. Supply a
redacted [execution v1](../../schemas/execution.schema.json) or the complete
successful JSON envelope from `agentctl status` on stdin (1 MiB maximum).
For an existing local execution, export status with
`agentctl --output json status <execution-id>`. Keep status exports private.
For a forwarded execution, export status directly on its execution host and
use that host's execution reference. The forwarding record has a local
revision and a new observation time on every read, so save and resume reject
it. An unbound prepared Multica dispatch retains its original observation
time for freshness checks and requires `delivery_ref` to be `unknown`.

Use a separate reviewed notes file (regular file, 64 KiB maximum). Replace
the placeholders with the exact host and execution IDs and your own deadline.

```json
{
  "execution_ref": "agentctl://<host-id>/<execution-id>",
  "objective": "Check the parser against the frozen fixture",
  "decisions": ["Keep the existing format"],
  "proof_refs": ["git:31ab8c01204880cb0519e98138160e76532b7eec"],
  "open_work": ["Parser checks pending"],
  "waiter": "parent-waiter",
  "deadline_at": "2026-12-12T15:00:00Z",
  "remaining_actions": ["Compare the results with the fixture"],
  "restrictions": ["Local reads only"],
  "delivery_ref": "unknown"
}
```

All keys are required. Use only redacted, printable one-line summaries (320
bytes each, up to 16 distinct entries per list). Never supply prompts, chat,
credentials or executable instructions. The tool rejects extra notes keys,
common secret markers and URLs. It cannot classify arbitrary prose.
`decisions` and `proof_refs` may be empty. Active executions require open work.
The waiter names the existing observer or manual owner using a lowercase
letter followed by up to 63 lowercase letters, digits, dots, underscores or
hyphens. It does not install a waiter. The handoff deadline is RFC 3339.

Proof references are full lowercase `git:` object IDs (40 or 64 hex digits)
or `sha256:` digests (64 hex digits). Only use a SHA-256 receipt already in
`proof_refs` for `delivery_ref` when delivery was independently established.
Otherwise keep `unknown`, even for a completed execution. Collection and
acceptance are separate. Claude and legacy cloud task receipts establish
submission only. A completed Codex or Claude cloud execution must include its
receipt. After saving a receipt, changing or losing it requires reconciliation.
Keep remote work open and verify it even if local state is completed.
Proof contents and actual delivery stay external.

```sh
./checkpoint save private/job.json notes.json < status.json
# After interruption, find the exact execution without chat or the notes file.
./checkpoint inspect private/job.json
# Obtain current status for that exact execution from the authority separately.
./checkpoint resume private/job.json < current-status.json
```

Save and inspect return JSON with `execution_ref`, `revision` and `sha256`.
Inspect only locates an existing packet, including an expired one. Resume
requires the matching status projection, prints the packet, a manual
`disposition` and `automatic_actions: false`. The packet holds version 1 notes,
state, liveness, revision, timestamps, authority, typed Multica issue/run
aliases when present and digests binding the attempt and observation.
It excludes session IDs, task text from status, results and suggested commands.
A caller can replay old input. Offline comparisons cannot discover newer
evidence independently.

If work changed, reconcile effects and delivery with the existing authority
before revising the notes. Save with the previous digest from inspect as the
last argument. A changed packet requires that exact digest. A different
attempt needs its own file. Identical saves return the same receipt without
rewriting. Never create a replacement execution based on a missing receipt.

## Failure semantics

Exit 0 indicates a successful local operation. Exit 2 reports an error on
stderr. Failures include malformed or duplicate fields, invalid typed IDs,
stale observations, cancellation, supersession, conflicting evidence and
unsupported automatic recovery chains. Use the authority for these cases.
Active snapshots expire at the earliest of the handoff deadline, execution
deadline, supplied observation freshness or 24 hours from observation.
Terminal snapshots retain the handoff deadline. A zero freshness interval
expires immediately. A receipt cannot override uncertain unbound dispatch.

Writers lock the directory without waiting, flush a 0600 same-directory
temporary file, rename it and sync the directory. A crash can leave an ignored
private temporary file. After any uncertain commit or output failure inspect
the destination before retrying. Readers reject symlink leaves, nonregular
files, unsafe packet permissions, truncation and changes to canonical bytes.
The checksum detects corruption, not forgery by the same OS user. Use trusted
parent paths. File operations are enabled on macOS, Linux and BSD targets
with directory locking. Other targets fail closed.
