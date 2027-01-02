# Managed Skill Hub packs

Agentctl reconciles reviewed, non-secret skills from an independently pinned
Git Skill Hub. The config repository selects the source, manifest, and update
policy; it does not duplicate skill bodies. Git and SSH own authentication, and
native harnesses continue to interpret and execute installed skills.

## Configuration

Add a top-level selection to `config-bundle.json` and every full host bundle:

```json
{
  "skills": {
    "source": {
      "remote": "https://git.example.test/owner/skill-hub.git",
      "ref": "main",
      "manifest_path": "manifests/agentctl/fleet-core.json"
    },
    "update_policy": "auto-clean"
  }
}
```

`update_policy` is `manual` or `auto-clean`. Auto-clean uses the same short-lived
daily worker as binary update discovery but has independent policy and state.
It fast-forwards the pinned Skill Hub and applies only unambiguous installs,
upgrades, and provenance updates. Binary policy `notify` or `off` does not turn
off Skill Hub auto-clean.

The managed checkout defaults to
`~/.local/share/agentctl/skill-source`; its owner-only state is
`~/.local/state/agentctl/skill-source.json`. It is a derived cache, never an
authoring checkout. Do not run Git in it: a checkout moved by hand no longer
matches the recorded `applied_commit`, and every update then refuses as
`checkout_revision` drift until the checkout is returned to that commit.

Each automatic or explicit update records its outcome in
`~/.local/state/agentctl/skill-update-last.json` (`succeeded`, `error_code`,
bounded `error`, `drift`, and for repeated failures `first_failed_at` and
`consecutive_failures`). The daily worker has no terminal, so this record is
where its failure becomes visible. `agentctl update status` shows the home-wide
record as `skills.last_attempt`. Its `selection_digest` identifies the normalized
remote, ref, and manifest. `last_attempt_matches_selection` tells whether that
attempt applies to the current configuration. A failed matching attempt marks
skills unhealthy. Older records without a digest still apply to the home.
`agentctl skills doctor` shows the same record as `last_update`. When
auto-clean moves retired copies to backups, the record lists each one in
`pruned`, including copies moved before a failure.

## Manifest

The selected Skill Hub manifest uses schema v1:

```json
{
  "schema_version": 1,
  "skills": [
    {
      "name": "example-skill",
      "path": "software-development/example-skill",
      "targets": ["antigravity", "claude", "codex", "cursor", "hermes", "omp"]
    }
  ]
}
```

### Retired skills

The optional `retired` list records names that must not stay installed:

```json
{
  "schema_version": 1,
  "skills": [],
  "retired": [
    { "name": "terra", "since": "2026-11-19", "reason": "Replaced by example-skill." }
  ]
}
```

`since` is a `YYYY-MM-DD` date and `reason` is one nonempty line of at most 512
characters. A name may appear once, and never in both `skills` and `retired`.
Retiring `agentctl-portable` is rejected.

The field is an additive part of schema v1, not a v2. Manifests without it are
unchanged. An agentctl binary that predates the field rejects a manifest that
uses it as an unknown field, rolls its checkout back, and keeps its installed
skills at the last applied Hub commit, so that host receives no Hub updates
until it is upgraded. Upgrade every host that reads a manifest before adding
`retired` to it.

`agentctl-portable` is reserved and rejected in every pack because bootstrap
owns and updates its embedded copies. Multica remains workspace/server scoped
and is unsupported until an adapter advertises a reviewed bundle installer.

## Commands and side effects

```bash
agentctl skills update --plan  # no fetch or write
agentctl skills update         # fast-forward fetch + auto-clean reconcile
agentctl skills plan           # pinned local projection, read-only
agentctl skills status         # pinned local projection, read-only
agentctl skills doctor         # read-only; reports checkout drift beside the per-skill table
agentctl skills reconcile      # strict local reconcile, no network
agentctl skills prune --plan   # read-only; lists retired and dropped copies
agentctl skills prune --apply --expected-digest sha256:...
agentctl skills source rebind --plan
agentctl skills source rebind --apply --expected-digest sha256:...
```

`skills update` names a remote or ref conflict instead of asking the operator
to move `skill-source.json` aside. `skills source rebind --plan` is read-only
and returns a digest. `--apply` fetches the configured ref and changes only
the recorded remote after `merge-base --is-ancestor` proves the pinned commit
is an ancestor of the configured ref. A fork that contains the commit also
passes; ancestry is shared history, not repository identity. A ref change, a
dirty checkout, or a digest mismatch does not fetch. Retrying the applied
digest is `already_bound` and does not fetch.

Mutating commands refuse a drifted checkout. `skills doctor` does not: it
returns `hub_drift` (the drift reasons, `applied_commit`, `checkout_commit`,
and whether skills were evaluated) with `report.healthy` false, and judges the
installed copies against the tree actually on disk (`evaluated_commit`). When
the only drift is a clean checkout at the wrong revision, its next action
returns the cache to `applied_commit`; `skills update` then fast-forwards it.

All Git advances are fast-forward only. A dirty checkout, changed remote,
invalid fetched manifest, unsafe path, symlink, oversized tree, or unsupported
file fails closed. Skill replacement is atomic per destination and records the
source remote, exact commit, manifest digest, and content digest in
`.agentctl-skill.json`.

## Clean upgrades and drift

An installed tree that still matches its marker is safe to replace when the Hub
digest advances. Content that differs from its marker is `drifted` and is never
overwritten automatically. An unmarked collision is `conflict` and is never
adopted implicitly. Auto-clean may update unrelated clean skills while reporting
preserved drift.

Use the plan-first resolution workflow:

```bash
agentctl skills diff <name> [--harness codex]
agentctl skills restore <name> [--harness codex]
agentctl skills restore <name> --apply [--harness codex]
agentctl skills propose <name> [--harness codex]
agentctl skills propose <name> --apply [--harness codex]
```

`diff` reports changed files and both digests. Restore first writes a durable
backup under `~/.local/share/agentctl/skill-backups/`. Propose creates a local
Skill Hub branch and linked worktree under `skill-proposals/`, copies the local
delta without the managed marker, and validates the complete manifest. It never
commits, pushes, opens a PR, or publishes.

Use `--worktree-root <absolute-path>` on `skills propose`, or set
`AGENTCTL_SKILL_PROPOSAL_ROOT`, when local Git policy requires linked worktrees
to live on a particular volume. The override changes only where the review
worktree is created; the configured Skill Hub checkout remains authoritative.

## Pruning retired and dropped skills

Removing a skill from a manifest does not remove its installed copies.
`agentctl skills prune --plan` finds them without network access or writes. It
scans every root under [Native roots](#native-roots), including roots of
harnesses that are no longer detected, and lists copies whose marker names a
skill that is `retired` or `unselected` (no longer in the selected manifest):

| State | Meaning | `--apply` |
| --- | --- | --- |
| `clean` | Content digest equals the marker's `content_sha256` | Moved to backups |
| `drifted` | Content differs from the marker or cannot be read safely | Preserved |
| `unmarked` | A retired name without a valid marker | Reported only |

A copy whose directory name differs from the skill its marker names is also
`unmarked`, because agentctl never installs a skill under another name. An
unmarked directory whose name is not retired is an ordinary user skill and is
not listed. A skill that is still selected is never a prune candidate, even in a
root it no longer targets.

The scan looks up to three directories deep, so it finds copies inside category
directories. It skips hidden directories and never follows symlinks. A root or
directory it cannot read safely appears in `skipped`. `--harness` limits the
scan; Multica has no local root and is refused.

The plan returns a `digest` over the manifest content, the scanned roots, and
every entry. `--apply --expected-digest` recomputes the plan under the skills
lock and refuses with `conflict` and reason `digest_mismatch` if anything
differs. Otherwise it moves only the `clean` copies, marker included, to
`~/.local/share/agentctl/skill-backups/<UTC time>/<harnesses>/<skill>`. A copy
from a category directory keeps its relative path there. Each moved tree is
verified again; an edit that raced the plan is moved back. Prune never deletes a
skill, and removing backups stays a separate human decision.

Results carry a `reason`: `planned`, `pruned`, `nothing_to_prune`, or
`already_applied`. The last means the digest was applied earlier and its copies
are still gone, so a retry changes nothing. The JSON shape is
[`skill-prune-report`](../schemas/skill-prune-report.schema.json).

`prune-receipt.json` in the same backup directory is written before the first
move and finalized after the last. It records `trigger` (`explicit` or `auto`),
`state` (`in_progress`, `complete`, or `partial`), the plan digest for an
explicit prune, the Hub source, and the `planned` and `pruned` copies with their
destinations, backup paths, and content digests. If a move fails, earlier moves
stand, the receipt is `partial`, and a new plan covers the rest.

To undo a prune, move the backup directory back to its recorded destination.
A retired name is pruned again by the next auto-clean.

For a `drifted` copy, `diff`, `restore`, and `propose` work as above, but compare
with the revision that the marker records, read from the managed checkout's
local history. `restore` therefore makes the copy clean, and the next prune plan
can move it. If that revision or its exact content is not in the checkout, the
commands refuse and the copy stays in place.

With `update_policy` `auto-clean`, each update also prunes `clean` copies of
names that are explicitly `retired`. It never prunes `unselected` copies,
because a manifest edit or a host's group change must not silently remove
skills. With `manual`, only `skills prune --apply` moves anything.

`skills doctor` lists installed copies of retired names as `retired_installed`.
A `clean` or `drifted` one also sets `report.healthy` to false; an `unmarked`
one does not.

## Native roots

| Harness | Root |
| --- | --- |
| Antigravity | `~/.gemini/config/skills` |
| Codex and OMP | `~/.agents/skills` |
| Cursor | `~/.cursor/skills` |
| Hermes | `~/.hermes/skills` |
| Claude Code | `~/.claude/skills` |

Codex and OMP deduplicate because they share a canonical root. Skill packs stay
non-secret and cannot contain installation hooks, credentials, prompts, results,
sessions, or symlinks.
