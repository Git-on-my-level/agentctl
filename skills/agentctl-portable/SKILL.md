---
name: agentctl-portable
description: Route, launch, observe, retrieve, subscribe to, or promote native and Multica work through agentctl without replacing the underlying authority.
---

# agentctl portable

`agentctl help <topic>` wins over this index and every reference. Binary: `AGENTCTL_BIN`, `PATH`, or `$HOME/.local/bin/agentctl`. Missing: `dependency_unavailable`; do not inspect native session stores.

Routing, normalized state, durable callbacks, explicit Multica promotion, selected shared context. Native CLIs own prompts, sessions, models, tools, and correctness. Multica owns durable issues, runs, assignment, and review. `identity --json`: no probes or writes; unknown IDs null; native session IDs are provider-scoped hashes, not resume handles or principals; add the enrolled host namespace; keep explicit coordination identity.

## Launch

`delegate`, not `run`. `run` is exact argv; no delegate permission defaults; must not start a new agent. Explicit model: schema-versioned request, only the user's constraints. `help delegate`, `--plan`, same request and key, `--wait --content`. Do not reconstruct a native slug. Bare adapter or missing runtime: unresolved, never a substitution grant. No silent substitution; no fallback to expert `run`.

`native.argv`, `native.env`, `native.permissions`. Coding is the default access. An explicit `delegation.unattended_coding_permissions` grant adds Cursor `--force`, Antigravity `--dangerously-skip-permissions`, Claude Code `--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP approval. Codex always keeps `--sandbox workspace-write` with `approval_policy="never"`; `read_only` uses `--sandbox read-only` with the same policy. No permission bypass or command allowlist is added. Expert `run` does not apply the grant. No hand-written cursor/codex argv; no global allowlist edit. Never infer force/yolo, sandbox, or MCP approval on `run`. `delegation.cursor_workspace_trust` adds `--trust`; without it read-only refuses (`workspace_trust_required`). Do not restate `launch_constraints`.

`run --background` rejected since v0.6.0. Parent-background a foreground `run` only if the parent owns lifetime. `delegate --detach` is exclusive with `--wait`. `launch_status`: `launched` normal; `admitted` not native launch; `queued` admission; `handoff` not a finished cloud run. Scratch prompts use `--prompt-stdin`. Only expert `run` accepts `--prompt-delivery`; preserve verified delivery. Never copy prompt bytes into logs. `result <id> --content` exact; `result --unreconciled --summary` bulk. Check JSON `ok` before fields; `head` hides a failing exit. Completion, delivery, and acceptance stay distinct. `orphaned` is neither. stdout is not a result contract. Uncertain remote creation is never a new key. Never overwrite custom skills. `journal_busy`: same invocation, no raw CLI. `--journal-busy-budget` default 120s. Keep `required_argv`.

## Discover

`doctor` or `help <topic>`: `delegate`, `run`, `dispatch`, `recent`, `fanout`, `result`, `await`, `continue`, `steer`, `subscribe`, `capabilities`, `bootstrap update`, `skills`, `promote`, `knowledge`, `context`. `bootstrap update`: marked-block append, creates missing files except OMP. Opt out: `bootstrap.instruction_pointers=off` or `--no-instruction-pointers`. `--dry-run`. Not a Hub pack; do not hand-edit the installed copy. Auto-update verifies the matching release archive, does not delay; creates no daemon. Read-only commands never trigger this maintenance. `update policy notify` keeps `agentctl_update_available`. `off` disables checks.

## Authority

Native: bounded investigation, scoping, operations. Multica: durable changes, PRs, multiple owners, review, or work that must survive the parent. Uncertain: `agentctl route explain -- "<host?> <model>"` (selector only, not task prose or nested instructions). Returns a placement mode. It never launches, verifies a runtime or assignee, or creates `exec-*`. No `this_host`: local versus remote stays unknown. `dispatch` when the selector names one configured host and one concrete model under Multica. Direct Multica work stays outside the host-local journal. `dispatch` never falls back locally. `delegate` to Multica is rejected until its result/settings contract exists; `dispatch` keeps lifecycle-only guarantees. Never infer a capability from an adapter name. Unavailable: report it; do not weaken, invent a native command, or scrape private harness state.

## Pool

Details: `agentctl help portable structured-delegation`. `help delegate` wins.

- `family` or `model`, else if no model was named and pools exist `{"pool":"<name>"}`. Empty selector: `delegate_invalid_request` at parse, before resolution or launch.
- "grok" = `{"family":"grok"}`. "cursor grok 4.6" = `{"harness":"cursor","family":"grok","version":"4.6"}`. Other word orders, same constraints. Never guess a version or native slug. `schema_version` 1. One `request_key`.
- Requested speed/effort: `selector.settings`. `auto_compact_window` (`"300k"`) is Claude Code only; others refuse.
- `drain_before_reset` (default): earliest of each eligible account's latest upcoming resets. Every window must fit observed usage, local launch debits, and `expected_cost` (default 0.01) within `1 - epsilon` (default 0.03). Debits cover running work and completions after that window's observation. `capacity.mode` is the policy.
- `soonest_reset` (profile or pool): legacy limiting-window reset, 5% headroom below `switch_threshold` (default 0.95). Unusable facts, observation outside freshness, or unreadable journal: fall back to `soonest_reset` with a warning. All over limit: least-used runs, exhausted last.
- Pool XOR harness, family, version, model, speed, effort. Named model: name it. One pool runs it: account chosen, `capacity.inferred_from` set. `capacity_pool_inference_ambiguous` or `capacity_pool_inference_conflict`: default account ran.
- `--label` (repeatable) is command metadata, never a request field. Accounts are not selectable; repair to `pool` or an exact model.

## Safety

No resume argv. Never look up a native session id. Do not restate the task. Labels and prefixes are not mutation targets (`[a-z0-9_.-]`, never `/`). Mutations use full typed six-word IDs. No secrets in metadata, labels, or prompt/result text. Never compile credentials, raw prompts, transcripts, harness databases, worktrees, or unreviewed private logs. Stderr is not an answer; never arbitrary stderr. A bare `429` is not HTTP evidence. ANX never blocks or fails the run. Do not `agentctl result` a link (it acknowledges). Credentials, prompts, transcripts, answers, and the raw session id never leave the host. Evidence, not acceptance. `anx.card.<slug>` or `--anx-card card:<slug>`. No broader grant from a permission label. `--plan` / `--mode plan` needs `--allow-unreliable-result`. No Hermes `--run-budget` from help alone. Only terminal `result.text` is a Hermes answer.

Do not invent an exit action. Load `help portable follow-ups` or `help portable collect-and-subscribe` first. A park needs a new key. Same-key replay does not relaunch. Exits 11/12 `replayed: true` never relaunch that key. No silent truncation. A numeric session id is not a PID. `reconcile --plan` writes nothing.

## Load

The full text lives in the binary, matched to its version: `agentctl help portable <topic>` (`--output text` prints Markdown; JSON puts it in `result.body`). `agentctl help portable` lists topics. Load the topic before acting on its commands. Do not act on a truncated read.

- `structured-delegation` — delegate, pool, cloud. `help delegate` wins.
- `expert-native-path` — expert `run`, fanout. `help run` wins.
- `opencode-admission` — admission, queue, 429. `help admission` wins.
- `follow-ups` — continue, steer, park, carry-forward.
- `collect-and-subscribe` — await, children, subscribe, reconcile, dispatch.
- `promotion` — promote, skills, knowledge, context.
- `identity-privacy` — IDs, cleanup, retention, stderr.
- `unattended-audit` — Hermes, unattended audit.
- `anx-run-links` — ANX card, spool, orphan cancel.
- `default-launch` — original launch, discover, authority sentences.
