Load this before constructing a `delegate` request, choosing a pool, or using a cloud harness. `agentctl help delegate` is the short usage page; its
flags win if they differ. This file holds every pool, permission, provider, cloud and SSH rule.

---

## Structured delegation: default for new agents

Read `agentctl help delegate` for usage before `run`. Translate the user's explicit constraints into a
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
those screens. On `antigravity_cloud_quota_exhausted`, the daily remote-agent
allowance is spent and no environment started; wait for the reset before
retrying with a new request key. After a launch timeout, check for a running
remote agent before using a new request key.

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
accounts; rerun with `--explain` and report `details.refresh_command` and `details.guardrail` to the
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
An error is one stderr line that names the field. Add `--explain` for the full
document: allowed keys, a placeholder request example, and for selection errors
the bounded reviewed catalog candidates.
Preserve explicit constraints: examples and candidates never authorize fallback.
`config doctor` separates syntax/provenance from static `launch_recipes`
compatibility; `runtime_verified: false` means runtime/account/Multica readiness
has not been established. `config doctor --live` asks installed Codex, Cursor and
Devin CLIs whether each preferred model and effort is offered now, with no prompt.

`--wait` requires completed work with a nonempty stored answer and acknowledges
collection after delivery. `--content` returns exact answer text. Explicit
`--require-result-source` and `--min-result-bytes` assertions are available.
Native work is foreground-owned by default, with optional `--timeout`.
For OpenCode, select `{"pool":"review"}` or use an explicit model with
`--label review` or a label ending in `-review`. This enables a shared 15m
budget (overridden by `--timeout`), private redacted debug diagnostics in
`review_log` on the execution host, and one fresh retry across automatic turns
on an unknown failure with the same model and prompt. For large diffs, give
each component and its tests a separate request key and the same base and head
commits. Check cross-component effects after collecting the findings.

For work that must survive the parent, use `delegate --detach` and retain its full
`exec-*` handle. The parent journals admission before creating a worker.
While queued for host load, `status` and `await --timeout` report
`admission.host_load`. The owner checks every 250 ms and releases when
the five-minute load falls below `release_below` (one per logical CPU).
A normal receipt reports `launch_status: launched`; if the worker response is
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
local rows including remote forwarding rows. Inbox offers await for pending
remote rows. Supervisor maintenance can collect remote outcomes over SSH
using status and result --no-acknowledge. Neither copy is acknowledged.
Use manual await for older hosts. Reconcile skips remote rows.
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

## Rules by topic

### Requests and selectors

- preferred over expert run for kicking off a new agent
- request example: {"schema_version":1,"request_key":"review-01","selector":{"family":"grok"}}
- parent extracts only explicit constraints; omitted values use compatible reviewed defaults
- preferred entries are the allowlist; configure family/version metadata; omitted host means local
- conflicting or ambiguous selectors launch nothing; no fuzzy matching or fallback
- labels are command metadata, not request fields: pass --label <value> (repeatable); accounts are chosen by a capacity pool: use selector.pool, or name a model or family that exactly one pool runs and agentctl chooses the account by capacity
- invalid requests report sanitized field paths, allowed keys and placeholder examples; a misplaced field that belongs on the command line or in a pool names its exact repair; selection errors return bounded reviewed catalog candidates
- supply exactly one of --request-file (regular non-symlink) or --request-json (inline, visible in argv). Both accept the same strict JSON up to 64 KiB. Keep prompts and secrets out of the request. Use exactly one of --prompt-file or --prompt-stdin
- prompt is separate and never journaled; prompt files must be within cwd and at most 8 MiB
- settings example: {"schema_version":1,"request_key":"review-02","selector":{"model":"gpt-6.1-sol","settings":{"access":"read_only"}}}
- settings live inside the selector: write selector.settings, never a top-level settings object
- a missing prompt file returns not_found with the absolute path tried and a --prompt-stdin repair whose stdin_from names the file; a literal leading ~ is reported as an unexpanded shell path

### Capacity pools

- selector.pool asks for a configured capacity pool. Omit selector.model when naming a pool. Choose a pool configured for the desired model. Both policies consider only the candidate’s listed windows, or all windows if the list is absent or empty. The default drain_before_reset policy prefers the earliest of each account’s latest resets. Each included window must fit current usage, local launch debits and expected_cost (0.01) within 1 minus epsilon (0.03). The capacity receipt records the effective policy and choice.
- capacity.policy or a pool policy override of soonest_reset selects the legacy limiting-window reset and switch_threshold rule. Unusable facts, stale observations for included windows or an unreadable journal trigger a warning and the legacy policy. An all-over-threshold pool still runs the least-used account. An account with a fresh included window at used_ratio 1.0 or more never wins while another candidate is eligible (cutoff_exempt applies only when none is), and when every candidate is over its limit exhausted accounts rank last. A family or model request whose resolved harness and model belong to exactly one pool, and that pool runs only that harness and model, chooses its account through that pool as if selector.pool were given and records capacity.inferred_from (model or family); a model in several pools with different candidates or policies warns capacity_pool_inference_ambiguous (pools with identical candidates and policy choose alike, so the first by name is used), and a pool mixing models, a pinned effort, speed, family or version a candidate resolves differently, or no resolvable candidate warns capacity_pool_inference_conflict, and both keep the default account. A model in no pool is unchanged. Remote hosts infer from their own pools; continue stays on the recorded account.
- Account IDs are unavailable as request selectors. launch_debit reserves usage for running work and completions newer than each window's observation. A fresh observation retires measured debits.

### Permissions and access

- coding launches add Cursor --force, Claude Code --permission-mode bypassPermissions, OpenCode --auto, and Devin ACP one-operation permission approval only when delegation.unattended_coding_permissions is true; Codex stays workspace-write with approval_policy=never
- selector.settings.access read_only uses Cursor --mode ask and Codex --sandbox read-only and never adds those coding permission flags; ZCode read_only occupies the project config slot. delegate --plan returns launch_constraints from the same check that refuses the launch (zcode_read_only_dotenv_present, zcode_read_only_project_config_present, or zcode_read_only_slot_held; other preparation failures stay zcode_read_only_unavailable). workspace owners is not that lock. OpenCode read_only has no reviewed enforcement mode; Claude Code refuses read_only because blocking edits and shell writes in --print is unverified; Devin refuses read_only because ACP read-only enforcement is unverified; missing coding grants select ACP reject_once and surface attention (cancelled only without a reject option)
- Claude Code coding grant adds --permission-mode bypassPermissions and reports permissions=full; without the grant no permission flag is added and permissions stay constrained
- Cursor --trust requires delegation.cursor_workspace_trust; read_only delegation refuses before launch without this grant
- ZCode --mode yolo bypasses ordinary approval prompts but retains native always-ask checks, so permissions=constrained regardless of the coding grant; harnesses without a reviewed unattended permission recipe are labeled permissions=unsupported and are not given an inferred flag
- In linked Git worktrees, Codex coding plans add --add-dir for shared Git metadata and any separate worktree Git directory outside it. This permits writes to shared refs and objects. Read-only plans add no writable paths.
- Codex delegate adds --skip-git-repo-check by default; coding stays workspace-write with approval_policy=never, read_only uses --sandbox read-only with approval_policy=never, and typed approval attention is cancelled after ten minutes with a parent-visible failure
- omitted selector.settings.access means coding

### Lifecycle, plan, wait, detach

- send review feedback or the next instruction to a finished delegated agent with agentctl continue; it resumes the same native session
- a running delegated agent can be redirected with agentctl steer when its plan reports a steer route
- authentication is classified before capacity; retryable capacity requires Codex server_overloaded or its exact capacity sentence, ZCode provider code 1308 or parsed HTTP responseStatus 429, or OpenCode structured numeric error.status 429; a bare provider/native 429 does not; other usage-limit/quota/rate-limit wording follows shared classification
- recent --summary includes by_model from resolved models and unknown otherwise
- local plans may probe versions but never write state or run maintenance; remote delegate plans stage request.json in a fresh 0700 directory under remote TMPDIR (umask 077), forward --plan, remove the directory on exit, and disclose that temporary write as transport.request_staged; no local or remote journal admission; inspect native.argv, native.env, and native.permissions before launching
- same profile, request key, and inputs recover original work despite changed defaults; changed inputs conflict
- delegate --wait follows automatic OpenCode recovery from the original ID; JSON reports recovery_chain, and a structured 429 that cannot automatically retry parks with exit 10
- On exit 13 only a reconciled local native queue orphan with a proven lost owner before grant reports error.details.replayed=true. Lease expiry alone never authorizes a new key. Inspect status and use cancel <id> --orphan-if-gone on the origin host for a stale queue.
- FAILED/CANCELLED key replay reports replayed=true and a new-key retry action (error.details on --wait, printed with --explain); it never relaunches
- foreground ownership by default; --detach transfers ownership to a separate agentctl session/process group, returns a durable admission ID (launch_status launched, admitted, or queued), and survives parent exit; no reboot recovery or external context handles
- --detach is incompatible with --wait; collect once with await <id> --content; keep cwd and journal on durable storage
- detached admission is journaled before worker creation; a lost worker receipt returns its known execution ID with launch_status admitted; normal receipts say launched; status/await establish outcome; replay the same request key, never relaunch; replay does not migrate foreground work
- --wait requires a successful execution. Cloud receipt semantics depend on the harness
- without wait a receipt does not assert successful work
- an enabled OpenCode bucket can queue before launch; execution timeout starts at grant; AGENTCTL_ADMISSION_PRIORITY selects interactive or background
- no default execution timeout

### Cloud harnesses

- codex-cloud runs codex exec --cloud --env ID ... - with the prompt on stdin (Codex 0.175 or later) and requires a saved environment ID such as <owner>~asenvcfg_<hex>; omit selector.settings.effort, selector.settings.speed and selector.settings.branch because the CLI refuses these overrides and the environment owns repository and ref; name the cloud harness or select a pool explicitly; --wait returns cloud_receipt with the cloud thread ID and the turn's final agent_message after the cloud turn ends, and --content returns that answer; prefer --detach then agentctl await <id> --content for long turns. The default first-turn footer explains that .git is read-only and requests a final message with changes, test results and patch guidance; continue resumes the same cloud thread with the frozen launcher (exec resume --cloud, no --env or -m), so a pooled turn keeps its account
- claude-cloud runs <launcher> --settings '{"remote":{"defaultEnvironmentId":"env_..."}}' --model MODEL --cloud PROMPT in a pseudo-terminal (macOS/Linux) from a checkout whose GitHub origin is the target; it answers the folder-trust prompt once, returns when the session URL appears (90s bound), and records cloud_receipt with collection async_cloud_session: submission, not finished work; failures are claude_cloud_auth_required, claude_cloud_env_invalid, claude_cloud_pty_timeout or cloud_receipt_missing
- claude-cloud takes Anthropic-hosted env_<id> environments resolved like codex-cloud's (ccpool_ and ccarenv_ refused), refuses selector.settings.branch and a selector.settings.repo other than the checkout's origin (delegate_cloud_repo_mismatch), and refuses --content; the profile settings.json is snapshotted and restored if the launcher rewrites it
- claude-cloud appends a git handoff footer (claude/... branch only, WIP commit within 3-5m, final commit with Agentctl-Run: <run_tag> and Agentctl-Status: wip|done|blocked) unless selector.settings.handoff_contract is none; run_tag is sha256(claude-cloud:profile:request_key)[:8]; --plan shows handoff_contract, run_tag and handoff_footer; codex-cloud also accepts handoff_contract default or none and shows its footer in --plan. Other harnesses refuse handoff_contract
- claude-cloud --wait warns claude_cloud_async_submission. COMPLETED confirms submission only. Watch pushes with agentctl await <id> --watch-remote --until done. Other actions include continue <id> (claude -p --cloud SESSION --output-format json PROMPT on the same launcher, no terminal), and <launcher> --teleport SESSION from a clean checkout
- a real codex-cloud, claude-cloud or cursor-cloud launch (never --plan) first runs the chosen launcher's own login status (claude auth status --json, codex login status, or GET /v1/me through the cursor-cloud launcher; 5s, no stdin, no credential file read): signed out, expired or wrong auth method exits 7 authentication_required with diagnostic_code codex_cloud_auth_required, claude_cloud_auth_required or cursor_cloud_auth_required (a missing or revoked CURSOR_API_KEY; refresh_command replaces the launcher's hostctl secret cursor-<acct>-api-key) before anything is journaled and without trying another pool account; details carry account, reason, expires_at, refresh_command, refresh_argv, guardrail and isolated_target plus a next action for the account owner; cloud_auth_expiring_soon (<7 days) and cloud_auth_unverified warnings still launch
- runtime cloud auth failures (expired or revoked Codex tokens, even before thread.started; Claude PTY or follow-up sign-in errors; auth stderr or exit 78) fail with the same diagnostic codes and refresh fields, which --wait attaches to execution_failed; the refresh command is scoped to the launcher's account (claude-<N>-cloud auth login --claudeai, codex-<N>-login or codex-<N> login --device-auth); never bare claude auth login, claude-<N>-login, claude setup-token, bare codex login, or copying auth.json
- codex-cloud environment: selector.settings.environment, else adapters.codex-cloud.environments (or a pool candidate's environments) for the target repository - selector.settings.repo, else the GitHub origin of --cwd; keys owner/repo, bare repo name, or default - else adapters.codex-cloud.environment; a pool skips accounts without one (cloud_candidate_missing_environment) before capacity chooses, fails closed with delegate_cloud_environment_required, and refuses an explicit environment no single pool account owns
- cursor-cloud runs agentctl's own Cursor Cloud Agents API client (https://api.cursor.com/v1): <launcher|agentctl> --agentctl-cursor-cloud launch --repo https://github.com/OWNER/REPO --ref BRANCH --model MODEL - with the prompt on stdin; the repo is the GitHub origin of --cwd (selector.settings.repo must match it, else delegate_cloud_repo_mismatch) and the starting branch is selector.settings.branch, else the checked-out branch, which must be pushed; MODEL may carry [key=value] params; effort, speed, environment and handoff_contract are refused
- cursor-cloud auth: CURSOR_API_KEY from the pool candidate's or adapter's executable (an account launcher such as cursor-2 that exports the key and execs $CURSOR_ACCOUNT_REAL, which agentctl sets to itself), else from agentctl's environment; agentctl never reads a key file and never prints, journals or passes the key in argv
- cursor-cloud --wait blocks until the cloud run ends and returns cloud_receipt (session_id = bc-<uuid> agent, session_url, run_id, run_status, branch, pr_url) plus the run's final reply as --content; prefer --detach then await <id> --content; the agent ID is journaled as soon as the agent exists, so status and await --watch-remote see it while the run works; creates retry with one client-chosen agent ID, so a retry never makes a second agent
- cursor-cloud failures: cursor_cloud_auth_required (exit 7 at preflight), cursor_cloud_repo_not_connected (Cursor's GitHub integration cannot reach the repository), cursor_cloud_quota_exhausted, cursor_cloud_rate_limited, cursor_cloud_access_unavailable, cursor_cloud_model_invalid, cursor_cloud_run_failed (ERROR or EXPIRED), cursor_cloud_run_cancelled, cursor_cloud_status_unavailable; cancel (or a cancelled --wait) asks the API to cancel the active run and records remote_cancel
- cursor-cloud continue <id> sends a follow-up run to the same agent with the frozen launcher (--agentctl-cursor-cloud follow-up --agent ID -), so a pooled agent stays on its account; a follow-up while a run is active fails with cursor_cloud_agent_busy; steering is unavailable
- devin-cloud is reached only by harness devin-cloud: it runs devin acp --cloud, verifies devin_version (the configured model) and repos (the GitHub origin of --cwd) through ACP, works from the pushed remote rather than the local tree, records session_url, and never counts as a workspace owner

### Provider notes

- Native grok (xAI Grok Build) uses -m, optional --reasoning-effort, --cwd, --output-format json and -p. Completed turns resume with -r. Read-only requests use plan mode, a read tool allowlist and no subagents or MCP tools. Only the unattended coding grant adds bypassPermissions for coding.
- Hermes uses chat --format stream-json --model MODEL --query-file - with closed managed stdin; --yolo requires the coding grant and permissions remain constrained; read_only and explicit service speed are refused; continue strips creation overrides on --resume, provider-backed resume is not verified and is degraded
- Claude Code selector.settings.effort maps to --effort for low, medium, high, xhigh, and max; service speed is unsupported; selector.settings.auto_compact_window (100000 to 1000000 tokens, or 300k) sets CLAUDE_CODE_AUTO_COMPACT_WINDOW for that launch only, is reported in resolved settings, and is refused for other harnesses
- Devin ACP requires a nonempty valid UTF-8 prompt through managed stdin; invalid delivery or text fails before launch, including plans
- Devin ACP results keep the final assistant message: a message after tool activity replaces earlier narration
- Devin ACP sets and reads back the session model option before the prompt: a configured id that is not one of the session's model values fails with acp_config_value_unavailable instead of running a fuzzy match; events and the terminal record acp_config or acp_config_mismatch
- ZCode GLM-5.3-Flash and GLM-5.4 set ZCODE_MODEL and need a provisioned per-model config; GLM-5.3 clears inherited ZCODE_MODEL to keep its configured default
- ZCode resolved.settings.effort is the selected profile reasoningLevel observed at preflight; unknown omits effort with effort_warning; required effort mismatch refuses with zcode_effort_mismatch; follow-up rechecks and replay preserves the observation; native settings are not provider attestation
- Devin selector.settings.effort sets the ACP thought_level option (Devin lists medium, high, max), verified like the model; devin-cloud refuses effort

### Remote SSH and Agent Nexus

- remote native delegation uses SSH (AGENTCTL_SSH or ssh on PATH); route.ssh_hosts maps canonical hosts to SSH destinations; the same absolute cwd must already exist remotely; selectors and pools are resolved remotely; a pool route is checked before forwarding the prompt and again at admission; forwarded pools and result assertions require SSH routing-check support at the destination; remote runs always detach; Multica delegation remains unavailable
- --anx-card card:<slug> is sugar for adding the anx.card.<slug> label; delegated runs carrying that label register with Agent Nexus best-effort, spooling when ANX is unreachable, and never block or fail the run
