Load this for the original launch, discover, and authority sentences. `agentctl help <topic>` wins if they differ.

`agentctl help <topic>` wins if this file and help differ.

---

# agentctl portable

Use `agentctl` for deterministic routing, normalized execution state, durable
callbacks, explicit Multica promotion, and selected shared context. Native CLIs
still own prompts, sessions, models, tools, and correctness. Multica still owns
durable issues, runs, assignment, and review.

For optional coordination integrations, `agentctl identity --json` reports
versioned provider/native-conversation evidence without probes or writes.
Unknown IDs remain null. Native session IDs are provider-scoped hashes, not
resume handles or authenticated agent principals; consumers add their enrolled
host namespace and preserve explicit coordination identity. Installed harnesses
are inventory only. Generic agents do not need agentctl to register elsewhere.

Resolve the binary from `AGENTCTL_BIN`, `PATH`, or
`$HOME/.local/bin/agentctl`. If it is unavailable, stop with
`dependency_unavailable`; do not inspect native session stores as a fallback.

## Default launch

Kick off a new native agent with `delegate`, not `run`. For an explicitly
requested model, use `delegate` with a schema-versioned request file and only
the user's constraints. Read `help delegate`, plan with `--plan`, then execute
the same request and key with `--wait --content` (remove `--plan`). Do not
reconstruct a native model slug from an alias. Bare adapters or missing remote
runtimes are unresolved constraints, never substitution grants.

```bash
agentctl help delegate
agentctl delegate --request-file request.json --prompt-file task.md --plan
agentctl delegate --request-file request.json --prompt-file task.md --wait
```

Inspect `native.argv`, `native.env`, and `native.permissions` on the plan before launching.
Coding is the default access. Only an explicit
`delegation.unattended_coding_permissions` grant adds Cursor `--force`,
Antigravity `--dangerously-skip-permissions`, Claude Code
`--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP
permission approval. `selector.settings.access: "read_only"` never adds those
flags; Claude Code, OpenCode, and Devin refuse it. Expert `run` does not apply
this grant.
Codex coding delegates always use `--sandbox workspace-write` and
`approval_policy="never"`, whether or not the grant is enabled. Read-only
delegates use `--sandbox read-only` and the same approval policy. Commands that
need interactive approval fail in-turn.
Do not hand-write cursor or codex argv for a new agent, and do not edit a
global CLI allowlist to widen permissions.

Hermes terminal processes, Claude Code Bash tasks, and Codex terminal sessions
can own a foreground agentctl process using their supported process lifecycle.
Retain that process handle and collect its completion. `run --background` is
rejected since v0.6.0. Use explicit Multica dispatch for durable task ownership.
The delegate plan reports ownership and collection semantics before launch.

`delegate` reads a `--prompt-file` outside `--cwd`. For an external scratch
prompt with other commands, replace `--prompt-file` with `--prompt-stdin` and
redirect the file into agentctl. Only expert `run` accepts
`--prompt-delivery`; preserve its verified delivery. `delegate`, `continue`,
`steer`, and `dispatch` use their own delivery contract and need only
`--prompt-stdin`. Fanout repairs change the shared or child manifest
`prompt_file` within the manifest directory.
An error includes a structured repair; it never copies prompt bytes into logs.

For results, prefer `result <id> --content` for exact text, `--summary` for compact
metadata, and `result --unreconciled --summary` for bounded bulk collection.
A pending result supplies an `await` action. Check the agentctl exit status and
JSON `ok` before inspecting fields; piping through `head` can hide a failing
exit code. Completion, delivery, and acceptance remain distinct.

A failed dispatch retains `last_operation_failure` in `status`. Resolve its
category and retry the original inputs with the original idempotency key.
Uncertain remote creation is never a reason to allocate a new key.
`update status` distinguishes observed binary version from installation records;
inspect bootstrap and supervisor status before treating an update as complete.
A failed installer reports rollback separately from bootstrap assets retained.
For a legacy skill collision, `help bootstrap adopt` describes a read-only plan
and explicit digest-bound adoption with a backup. Never overwrite custom skills.
A supervisor holds one state-directory lock through shutdown. Existing custom
launchers require explicit hash-bound wrapper registration; ordinary upgrades
preserve registered wrappers and refuse drift.

## Discover just in time

Start with the one question relevant to the task:

```bash
agentctl doctor
agentctl help <topic>
```

Useful topics include `delegate`, `run`, `dispatch`, `recent`, `fanout`, `result`, `await`, `continue`, `steer`, `subscribe`, `capabilities`,
`bootstrap update`, `skills`, `promote`, `knowledge`, and `context`. Follow returned
read-only `next_actions` for deeper discovery. Do not preload every topic or
memorize version-specific flags in place of help.

`agentctl bootstrap update` reconciles the embedded portable skill and a short
delegation pointer in detected harness instruction files. It appends a marked
block to existing unmarked files, creates missing documented files except OMP,
and repairs truncated or duplicate agentctl markers. Opt out with
`bootstrap.instruction_pointers=off` or `--no-instruction-pointers`. Use
`--dry-run` when inspecting another home or narrowing an unfamiliar
installation.

Exact release builds default to automatic updates. The first work-creating
invocation due on each UTC day starts a detached short-lived worker that verifies the matching
release archive and uses its packaged installer for managed installations; it
does not delay the foreground command or create a daemon. Commands advertised
as read-only never trigger this maintenance. Use `agentctl update
status` to inspect it. `agentctl update policy notify` retains the once-daily
`agentctl_update_available` prompt without installation, and `off` disables all
checks.

## Choose authority deliberately

Use direct native work for bounded investigation, scoping, and operations. Use
Multica for durable changes, PRs, multiple owners, review, or work that must
survive the parent. When uncertain, ask `agentctl route explain -- "<host?> <model>"`.
Pass only the short host/model selector, not task prose or nested delegation
instructions. It returns ranked reviewed hits plus a placement mode; empty
lists mean nothing was recognized, not an error. It never launches work,
verifies a remote runtime or Multica assignee, or creates an `exec-*` handle.
If `this_host` is not configured, local versus remote placement remains unknown.
Use `dispatch` when the selector names one configured host and one concrete
model and the task should be created under Multica authority. Work created
directly in Multica remains outside the host-local journal.

Never infer a capability from an adapter name. If doctor or capabilities says
a requirement is unavailable, report it; do not weaken the operation, invent a
native command, or scrape private harness state.

