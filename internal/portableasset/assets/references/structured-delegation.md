Load this before constructing a `delegate` request, choosing a pool, or using a cloud harness. `agentctl help delegate` wins if they differ.

`agentctl help <topic>` wins if this file and help differ.

---

## Structured delegation: default for new agents

Read `agentctl help delegate` before `run`. Translate the user's explicit constraints into a
request; leave everything else absent. The selector must include at least
`family`, `model` or `pool`. An empty selector is refused during parsing with
`delegate_invalid_request`, before resolution or launch. “grok” means `{"family":"grok"}`;
“cursor grok 4.6” means `{"harness":"cursor","family":"grok","version":"4.6"}`.
Other word orders produce the same constraints. Never guess a version or native
slug from memory. Add explicit speed/effort inside the selector, under
`selector.settings`, when requested. `selector.settings.auto_compact_window`
(for example `"300k"`) sets a Claude Code lane's
compaction window for that launch; other harnesses refuse it.
When a profile configures capacity pools and the user named no model, request
`{"pool":"<name>"}` instead of a family or model. The default `drain_before_reset`
policy picks the earliest of each eligible account's latest upcoming resets.
Every reported window must fit observed usage, local launch debits, and
`expected_cost` (default 0.01) within `1 - epsilon` (default 0.03). Window debits
cover running work and work completed after that window's observation.
`capacity.mode` reports the effective policy. The `soonest_reset` policy at the
profile or pool restores the legacy limiting-window reset and 5% headroom below
`switch_threshold` (default 0.95). Unusable facts, a window observation outside
the freshness bounds, or an unreadable journal make the default policy fall back
to `soonest_reset` with a warning. If every candidate is over its limit, the
least-used account runs, with exhausted accounts last. Never combine a pool with
harness, family, version, model, speed or effort. On a pool/model conflict,
check `configured_models` and omit `selector.model` or pick a pool configured
for the desired model. When the user named a model,
name the model: if exactly one pool runs it, agentctl chooses the account by
capacity and records `capacity.inferred_from`; warnings
`capacity_pool_inference_ambiguous` or `capacity_pool_inference_conflict` mean
the default account ran.
Labels are command metadata: pass `--label <value>` (repeatable) to `delegate`,
never as request fields. Accounts are not selectable; a request that names one is
refused with a repair to `pool` or an exact model.

```json
{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}
```

Use exactly one of `--request-file` (regular non-symlink) or `--request-json`
(inline, visible in argv). Both take strict JSON up to 64 KiB and share replay
identity. Use inline JSON instead of `<(...)`. Never include secrets or task
text. Supply the prompt separately via exactly one of `--prompt-file` or
`--prompt-stdin`.

```bash
agentctl delegate --request-json '{"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}' --prompt-stdin --plan < task.md
agentctl delegate --request-file request.json --prompt-file task.md --plan
agentctl delegate --request-file request.json --prompt-file task.md --wait
```

Agentctl resolves reviewed preferred entries, fills compatible defaults, and
builds native flags. Inspect `requested`, `resolved`, and `provenance`. Conflicts
or ambiguity launch nothing; use returned candidates to resolve only the missing
choice. Config needs explicit family/version metadata. Omitted host or `local` selects
this machine; `route.this_host` optionally supplies its configured name.
Workspace trust is a separate `delegation.cursor_workspace_trust` grant. With it,
both coding and read-only Cursor recipes add `--trust`; read-only delegation
refuses before launch without it (`workspace_trust_required`). Trust is never
implied by a model preference. Unattended coding permissions are a separate
`delegation.unattended_coding_permissions` grant. When it is true, coding
launches (omitted `selector.settings.access`, or `"coding"`) include Cursor `--force`,
Antigravity `--dangerously-skip-permissions`, Claude Code
`--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP
permission approval. Codex always stays in `--sandbox workspace-write` with
`approval_policy="never"`, with or without the grant. Set
`selector.settings.access` to `read_only` for Cursor `--mode ask` and Codex
`--sandbox read-only`; that access never
receives the coding permission flags. ZCode `read_only` occupies the project
config slot. `delegate --plan` returns `launch_constraints` from the same
check that refuses the launch (`zcode_read_only_dotenv_present`,
`zcode_read_only_project_config_present`, or `zcode_read_only_slot_held`;
other preparation failures stay `zcode_read_only_unavailable`). Do not restate
that check. `workspace owners` is not a lock. Claude Code and OpenCode refuse `read_only`; Claude has no reviewed
mode guarantees blocking edits and shell writes in `--print`. Without the coding
grant Claude Code adds no permission flag and reports `permissions: constrained`;
with the grant it reports `permissions: full` and passes `--permission-mode bypassPermissions`. Devin refuses `read_only`: ACP read-only enforcement is unverified.
Devin ACP requires a nonempty UTF-8 prompt via agentctl-managed stdin; invalid
text or delivery is refused before launch, including read-only plans. Expert
ACP runs require `--prompt-delivery stdin` with a prompt source. Its frozen `AGENTCTL_DEVIN_ACP_APPROVE`
entry controls one-operation approvals. Denials select an offered `reject_once`
option and surface attention; `cancelled` is reserved for client cancellation
or a denial with no reject option. The stored answer keeps the final assistant
message: the next message after tool activity replaces earlier narration. Completed Devin ACP turns can continue only
when the server advertises `loadSession`; print mode cannot continue. Devin
steering remains unavailable until a real cancel plus reprompt route is verified.
Devin ACP verifies the configured model id against the session's `model` option
before the prompt; a fuzzy native match fails with `acp_config_value_unavailable`.
Name `codex-cloud`, `claude-cloud` or `cursor-cloud` explicitly, or use a
configured cloud pool. Codex Cloud requires a saved environment ID
(`<owner>~asenvcfg_<hex>`), scoped to one account and repository. It
resolves from `selector.settings.environment`, else the configured
`environments` map for the target repository (`selector.settings.repo`,
else the checkout's GitHub origin; `owner/repo`, bare name, or `default`),
else `adapters.codex-cloud.environment`. A multi-account pool skips accounts
without an environment for the repository before capacity chooses, and
refuses an explicit environment that is not one account's. The environment
pins repository and ref. Omit `selector.settings.branch`, `selector.settings.effort`
and `selector.settings.speed` on Codex Cloud. The CLI refuses these overrides.

**Codex Cloud blocks until the turn ends.** Prefer `--detach` then
`agentctl await <id> --content`. Its read-only `.git` prevents ordinary pushes.
The first-turn footer asks for a summary, tests and patch guidance in the final
message. Set `selector.settings.handoff_contract` to `none` to opt out.
`--plan` shows the contract and any footer. Neither cloud CLI adds a footer
on `continue`.

Codex Cloud `delegate --wait` returns the cloud thread ID and
the turn's final answer after the cloud turn ends; `--content` and
`result --content` return the answer. Continue the thread with
`agentctl continue <id>`, which keeps the account.

**Cursor Cloud also blocks until the run ends.** `cursor-cloud` creates an
agent through the Cursor Cloud Agents API on the checkout's GitHub `origin`.
Push the branch first; `selector.settings.branch` overrides the current one,
and `selector.settings.repo` must match the origin. The pool candidate's
`executable` is the account launcher (`cursor-<acct>`) that supplies
`CURSOR_API_KEY`. `--wait` returns `cloud_receipt` (agent `session_id`,
`session_url`, `run_id`, `run_status`, `branch`, `pr_url`) and `--content`
the run's final reply; prefer `--detach` then `agentctl await <id> --content`.
`agentctl await <id> --watch-remote [--until first-push|update|done]` reads
the run from the API while it works, `agentctl continue <id>` sends a
follow-up run to the same agent and account (`cursor_cloud_agent_busy` while
a run is active), and `agentctl cancel <id>` cancels the remote run.
Failures are typed: `cursor_cloud_repo_not_connected`,
`cursor_cloud_quota_exhausted`, `cursor_cloud_run_failed` and others.

`claude-cloud` runs from a checkout whose GitHub `origin` is the target (a
different `selector.settings.repo` is refused) with an Anthropic-hosted
`env_<id>` resolved like Codex Cloud's; `ccpool_`/`ccarenv_` IDs and
`selector.settings.branch` are refused. **Claude Cloud returns a submission receipt quickly.** Both
`delegate --wait` and `continue --wait` warn `claude_cloud_async_submission`.
Exit 0 with `collection=async_cloud_session` confirms submission only.
Run `agentctl await <id> --watch-remote --until done` to check remote work.
`--content` is unavailable. The prompt gets a git handoff footer
(push only to the session's `claude/...` branch, WIP commit within 3-5
minutes and a final commit, tagged `Agentctl-Run: <run_tag>` and
`Agentctl-Status: wip|done|blocked`) unless
`selector.settings.handoff_contract` is `none`; `--plan` shows it. Watch
progress with `agentctl await <id> --watch-remote [--cwd <path>] [--until
first-push|update|done]` (read-only `git ls-remote`; `stall_timeout`
suggests `agentctl continue`), send follow-ups with `agentctl continue
<id>` (same account), and teleport with `<launcher> --teleport
<session_id>` from a clean checkout.

`antigravity-cloud` submits an Antigravity Remote Agent with `agy`, from a
checkout with a GitHub `origin`. The Remote Project is optional
(`selector.settings.environment` or `adapters.antigravity-cloud.environments`).
`effort` composes `<model>-<effort>` unless the slug names one or is an
orchestrator. Like Claude Cloud it returns a submission receipt
(`antigravity_cloud_async_submission`); watch `antigravity/...` pushes with
`agentctl await <id> --watch-remote --until done`. `continue`, steering,
`--content` and `branch` are unavailable. On
`antigravity_cloud_auth_required` or `antigravity_cloud_onboarding_required`,
ask the account owner to run `agy login` or finish onboarding; never answer
those screens. After a launch timeout, check for a running remote agent before
using a new request key.

If the launch worktree is gone, point `--cwd` at another checkout with the
same GitHub `origin`. The watch checks it before polling. On `claude-cloud`,
`continue` refreshes the baseline and adds a one-line reminder to push the
original `Agentctl-Run` and final `Agentctl-Status: done` or `blocked` trailers
unless the initial request opted out. Preview it in `native.handoff_reminder`
with `--plan`. Watch the follow-up ID for new pushes.

Before a real `codex-cloud`/`claude-cloud`/`cursor-cloud` launch or `continue` (never
`--plan`), agentctl asks the chosen launcher for its login state. Signed
out, expired, wrong method or a missing or revoked Cursor key: exit 7, `diagnostic_code`
`codex_cloud_auth_required`/`claude_cloud_auth_required`/`cursor_cloud_auth_required`, nothing
journaled, no failover to another pool account. Do not retry or switch
accounts; report `details.refresh_command` and `details.guardrail` to the
account owner, who runs it interactively. Never run bare `claude auth
login`, `claude-<N>-login`, `claude setup-token` or bare `codex login` for
cloud auth, and never copy `auth.json`. `cloud_auth_expiring_soon` and
`cloud_auth_unverified` warnings still launch. `config doctor --live`
reports every cloud account in `cloud_auth`.

`devin-cloud` is a separate harness, reached only by naming it: it runs a Devin
cloud session through `devin acp --cloud`, verifies `devin_version` (the configured
model) and `repos` (the GitHub `origin` of `--cwd`) before the prompt, works from
the pushed remote rather than the local tree, records `session_url`, and is never
a workspace owner. A family shared by local and cloud entries is ambiguous.
Harnesses without a reviewed unattended permission recipe report `permissions: unsupported`
and are not given an inferred flag. Unavailable settings or hosts must not trigger
silent substitution or fallback to expert `run`.

Keep one stable request key for one logical task. Retry the same inputs to recover
its original execution and answer, including after defaults change. A changed
prompt/selector/cwd/authority/timeout/labels conflicts. An uncertain launch is
reported unknown and never automatically relaunched. A new key starts new work.
Keys are local to the profile and journal; retain that context with the execution
ID. Do not put secrets in request metadata. Prompt bytes remain separate.
Validation errors include sanitized field paths, allowed keys and a placeholder
request example; selection errors include bounded reviewed catalog candidates.
Preserve explicit constraints: examples and candidates never authorize fallback.
`config doctor` separates syntax/provenance from static `launch_recipes`
compatibility; `runtime_verified: false` means runtime/account/Multica readiness
has not been established. `config doctor --live` asks installed Codex, Cursor and
Devin CLIs whether each preferred model and effort is offered now, with no prompt.

`--wait` requires completed work with a nonempty stored answer and acknowledges
collection after delivery. `--content` returns exact answer text. Explicit
`--require-result-source` and `--min-result-bytes` assertions are available.
Native work is foreground-owned by default, with optional `--timeout`. For
work that must survive the parent, use `delegate --detach` and retain its full
`exec-*` handle. The parent journals admission before creating a worker. A
normal receipt reports `launch_status: launched`; if the worker response is
lost or the collector is cancelled, `launch_status: admitted` returns that
durable starting ID for status/await without claiming native launch. It returns
without acknowledging collection. Collect once with `await <id> --content`;
failed, cancelled, and orphaned work returns a structured nonzero error.
`--detach` and `--wait` are mutually exclusive. The prompt and frozen recipe
travel through an anonymous pipe, with no prompt file dependency after handoff.
Keep the execution cwd, config and journal on storage that survives scratch cleanup.
This survives parent exit and parent process-group termination, not reboot or
loss of the detached owner. Replay the same request key and inputs after a lost
receipt; never invent a new key for recovery. A worker-creation failure returns
the failed execution ID. The resolved journal-busy budget crosses the worker
boundary, including explicit 0. Replay does not detach work that
was already launched in the foreground. Local plans are read-only. Remote delegate plans disclose their temporary selector staging
write as transport.request_staged (no journal admission): request.json is written
in a fresh 0700 directory under remote TMPDIR and removed after the launch step. External context
handles remain unsupported. See [the lifecycle contract](https://github.com/Git-on-my-level/agentctl/blob/main/docs/generalized-lifecycle.md).
Remote native delegation uses `selector.host` resolved through `route.hosts`.
Optional `route.ssh_hosts` maps the canonical host to an SSH alias or user@host;
otherwise SSH uses the canonical host. `AGENTCTL_SSH` overrides ssh from PATH.
The destination needs agentctl, the same absolute cwd, and a host alias it
recognizes as local. Requests/selectors are forwarded unchanged; pool, account,
and model selection happen remotely. The resolved journal-busy budget (flag, environment, or default, including zero)
is forwarded through remote delegate/continue and terminal collection. Remote runs always detach; no worktree sync,
daemon, version probe, or load-based host selection. SSH owns authentication.
Keep using the local id. Receipts expose `remote` and execution JSON exposes
`delegation.remote`: host, ssh_destination, execution_id, origin_host_id.
`agentctl://<remote origin_host_id>/<remote execution_id>` is provenance.
`status <id>` contacts SSH without updating the local journal; `await <id>`
contacts SSH, retains the remote result locally, then acknowledges locally.
Delegate/continue --wait replay reuses a collected terminal outcome without SSH,
even after its execution deadline.
`continue <id>` sends the new prompt to the same SSH host detached and records
its successor locally. Local continue also accepts --detach. Recent lists only
local rows (including remote forwarding rows); inbox/reconcile skip remote rows.
After an SSH drop, retry identical inputs with the same key. The remote consumer
is idempotent; local replay checks the remote identity and returns reused=true.
Exit 255 is retryable remote_failure; exit 127/command-not-found is
nonretryable delegate_remote_agentctl_missing (bootstrap the destination);
invalid receipts are delegate_remote_receipt_invalid. Preserve remote diagnostics,
including delegate_invalid_cwd. Multica delegation still fails closed.
Multica delegation is rejected until its result/settings contract is available;
explicit `dispatch` retains its existing lifecycle-only guarantees. The ZCode
Flash and GLM-5.4 recipes set the non-secret `ZCODE_MODEL` selector; the host-managed
launcher needs its config from `zcode-cli-provision`. GLM-5.3 keeps the configured
default by clearing inherited selectors with `ZCODE_MODEL=`. Launch values
replace inherited entries. Missing variants fail before a prompt runs. Requested model/settings
are not proof of provider-side model identity or task correctness.
ZCode `resolved.settings.effort` is the selected profile's `reasoningLevel`
observed at preflight. Unknown levels omit effort and include `effort_warning`;
required effort mismatches refuse launch with `zcode_effort_mismatch`.
This is profile evidence, not provider/runtime attestation; replay preserves it.
Claude Code supports explicit `settings.effort` through native `--effort` for
`low`, `medium`, `high`, `xhigh`, and `max`; `ultra` is Codex-only. Claude Code
service speed remains unsupported.

For an explicit OpenClaw preference, use the `openclaw` adapter with a
`provider/model` id. Its reviewed recipe runs `agent --local --json`, uses
`--agent main` as the required session selector, and supplies the prompt with
`-m`, including prompts beginning with `-` without an inserted `--`. Nonblank
answer payloads preserve whitespace and are joined with two newlines; blank
payloads are skipped. The local process gets a fresh session key at launch. A successful
version probe does not prove provider authentication; inspect the run result
for CLI errors. Gateway-backed `acp` is outside this adapter.

