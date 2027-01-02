Load this before `promote`, skills reconciliation, or shared context. `agentctl help promote`, `help skills`, `help knowledge`, and `help context` win if they differ.

`agentctl help <topic>` wins if this file and help differ.

---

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
`status`, `doctor`, `update --plan`, `prune --plan`, and `skills source rebind
--plan` are read-only. `skills update` fast-forwards the independently selected Skill Hub
and replaces only unchanged marker-owned copies. A remote or ref conflict names
its reason. `skills source rebind --apply --expected-digest` changes only the
remote after the pinned commit is an ancestor of the configured ref. Local edits
remain drifted for `skills diff`, plan-first `restore`, or plan-first
`propose`; publication is always separate. `skills prune --plan` lists installed
copies of retired or no longer selected skills; `--apply --expected-digest` moves
only unchanged marker-owned copies to backups and never deletes. The embedded
`agentctl-portable` skill is bootstrap-owned and cannot appear in a Hub pack.
Multica skill installation remains authority-owned and must be advertised by a
reviewed runtime-bundle installer.

