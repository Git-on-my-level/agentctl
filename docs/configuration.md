# Configuration

## Standalone default

Configuration is optional for local native-agent execution. Without a config
file, agentctl discovers built-in adapter executables from `PATH`, uses its
documented local state paths, and reports absent configuration as optional in
`doctor`.

## Location and format

The default JSON path is:

1. `AGENTCTL_CONFIG`, when set;
2. `$XDG_CONFIG_HOME/agentctl/config.json`; or
3. `~/.config/agentctl/config.json`.

The global `--config <absolute-path>` flag selects a file for one invocation.
The file is schema-versioned, must be a regular owner-only `0600` file, and may
not be reached through symlinked parent directories.
Load errors distinguish those file-security requirements from malformed JSON
or configuration validation failures. Writes still refuse unmanaged content
unless the caller explicitly enables overwrite.

```json
{
  "schema_version": 1,
  "default_profile": "local",
  "profiles": {
    "local": {
      "adapters": {
        "codex": {"executable": "/opt/agent-tools/bin/codex"},
        "cursor": {"executable": "/opt/agent-tools/bin/cursor-agent"}
      },
      "agent_preferences": {
        "mode": "advisory",
        "preferred": [
          {"agent": "cursor", "model": "composer-2.5", "speed": "regular", "use_for": "default"},
          {"agent": "cursor", "model": "cursor-grok-4.6-high", "speed": "regular", "use_for": "harder_tasks"}
        ],
        "notes": ["Never select fast model variants."]
      }
    }
  }
}
```

Host-local bootstrap policy is optional and omitted by default (`manage`). Set
it only to disable instruction-pointer writes:

```json
{
  "schema_version": 1,
  "bootstrap": {
    "instruction_pointers": "off"
  }
}
```

Git config bundles cannot include this field. Source init/update/restore
preserve an existing live value rather than treating it as bundle drift.

Use the CLI to write a profile atomically only for a manual host-local setup.
For a Git-backed live config, skip this command and initialize the source first.

```bash
agentctl config set-profile \
  --name local \
  --default \
  --adapter codex=/opt/agent-tools/bin/codex

agentctl config show
agentctl config validate
agentctl config doctor  # includes Git-source drift when configured
agentctl config doctor --live  # also asks native CLIs what they offer now
```

`config validate` is structural. `config doctor` additionally verifies the
selected profile's executable and authority provenance. Adapter and endpoint
credentials remain in the native CLI, operating-system credential store, or
another operator-owned secret system; they are not config fields.

`config doctor` compares config with compiled recipes only, so it can call a
model compatible that the native CLI no longer offers. `config doctor --live`
adds `live_catalog`: it asks each installed Codex (`debug models`), Cursor
(`--list-models`) and Devin (the options of an idle ACP session) CLI whether
each preferred model and effort is offered on this host now. It sends no prompt
and runs no model turn. Claude Code, ZCode and `devin-cloud` report `unverified`
because they have no reviewed catalog, or reading one would open a remote
session; a probe that cannot answer also reports `unverified`. A missing
executable or an absent model or effort is `unavailable`, which exits with
`dependency_unavailable` and the report at `error.details.report`. See
[live-catalog-report](../schemas/live-catalog-report.schema.json).

`config doctor --live` also adds `cloud_auth`: it asks each configured
`claude-cloud` and `codex-cloud` launcher, standalone or as a pool
candidate, whether its cloud login is signed in, expiring within 7 days or
needs sign-in, and names each launcher's own refresh command and guardrail.
A pool with every candidate signed out, or a signed-out standalone adapter
with no healthy pool, exits `dependency_unavailable`; otherwise a signed-out,
expiring or unverifiable account is a warning. Plain `config doctor` starts
no such probe. See [Cloud login readiness](adapters.md#cloud-login-readiness)
and [cloud-auth-report](../schemas/cloud-auth-report.schema.json).

`agent_preferences` is ordered, portable guidance for callers and delegated
agents. Its only supported mode is `advisory`; agentctl does not invent a second
preference document or silently remap argv onto a different adapter or model.
`agent`, `model`, `speed`, `use_for`, and `notes` are intentionally text fields
so profiles can describe native tools without agentctl owning their vocabulary.

When a profile has `preferred[]`, that table is the reviewed adapter+model set
for `delegate`, `dispatch`, and `route explain`: off-policy selectors fail closed or return
no model match. Direct `run` stays caller-authoritative: off-policy argv emits
a warning and still launches. Without `preferred[]`, `route explain` still ranks
built-in adapter family aliases such as `glm` or `codex`.

Optional `route` data feeds `agentctl route explain <query>`. `this_host` is the
local machine id. `hosts` maps nicknames onto those ids. `placement.kind` names
whatever remote authority the operator configured (Multica is one kind).
For native delegate, optional `ssh_hosts` maps canonical host ids to SSH
destinations; absent entries use the canonical host id. It accepts up to 64
entries with nonempty ids/destinations of at most 128 bytes. SSH configuration
owns authentication and jump hosts; `AGENTCTL_SSH` overrides the executable.
Remote selectors and pools resolve on the destination, which must recognize the
forwarded host alias as local and already have the same absolute cwd. None
of these fields are required. Without `preferred[]`, the matcher still ranks
built-in adapter family aliases such as `glm` or `codex`. With `preferred[]`,
only those reviewed models match.
Without `this_host`, a matched host produces `need_this_host`; agentctl does not
guess fleet identity from an operating-system hostname. `use_for` contributes
route aliases only in the explicit `alias:name,other-name` form; ordinary prose
remains advisory text rather than executable routing policy.

Structured `delegate` also accepts optional `family`, `version`, `effort`, and
`default` metadata on preferred entries. `speed` may be omitted when a harness
has no service-speed control. Explicit requested settings must match a reviewed
entry and a supported native recipe. Claude Code supports effort values `low`,
`medium`, `high`, `xhigh`, and `max` through its native `--effort` flag; other
harnesses retain their own recipe limits. `delegation.cursor_workspace_trust`
is a separate boolean grant for Cursor workspace trust.
`delegation.child_exit_auto_continue` defaults to `true`. Set it to `false`
to disable the single automatic child-collection follow-up for a native parent;
exit snapshots, warnings and inbox visibility remain active. See
[the exit safeguard](child-work.md#native-exit-safeguard) for harness routes,
waiter evidence, and cancellation bounds.

`delegation.opencode_rate_limit_retry` and
`delegation.opencode_final_answer_followup` default to `true` for eligible
native OpenCode delegates. Set either to `false` to disable the corresponding
[automatic recovery path](follow-up-turns.md#automatic-opencode-recovery).

`delegation.unattended_coding_permissions` is a separate boolean grant that
lets `delegate` add Cursor `--force`, Claude Code
`--permission-mode bypassPermissions`, OpenCode `--auto`, and Devin ACP
one-operation permission approvals on coding launches. Claude Code and OpenCode
refuse `read_only` because their edit enforcement is unverified. Neither grant
is implied by a model alias, and neither rewrites expert `run` argv. See [structured delegation](structured-delegation.md)
for the request schema, deterministic defaults, and replay contract. Upgrade the
binary before applying config fields an older version does not recognize.

Codex coding delegates stay in the `workspace-write` sandbox and explicitly set
`approval_policy="never"` whether or not this grant is enabled. Commands that
need an interactive approval fail in-turn and are reported to the parent.

Native executions that emit a typed approval/permission attention signal are
cancelled and failed after 10 minutes with `native_approval_wait_timeout`.
`delegate --wait`, `await`, and `result` expose the failure. This fixed watchdog
is separate from an execution's explicit `--timeout`; it cannot detect stalls
that emit no approval signal.

## Agent Nexus run links

The top-level optional `anx.run_links` section configures how agentctl
registers labeled executions with Agent Nexus (see
[optional integrations](optional-integrations.md)):

```json
"anx": {
  "run_links": {
    "default": "labeled",
    "workspace_alias": "anx",
    "allowed_orgs": [],
    "executable": "anx",
    "flush_timeout_seconds": 10
  }
}
```

`default` accepts `labeled` (the default and zero-config behavior: register
runs carrying an `anx.card.<slug>` label), `all` (also register unlabeled
runs; these park as `card_unresolved` until ANX supports card-independent
run records), and `off`. Omit `workspace_alias` to use the ANX CLI's directory
rules/default for each run cwd; the resolved alias is persisted before delivery
and retained for retries. An explicit alias overrides cwd rules for new entries.
`workspace_alias`, `base_url`, and `config_dir` are passed
explicitly to the `anx` CLI; agentctl never hard-codes a base URL and reads no
ANX credentials — authentication and workspace resolution stay with the `anx`
CLI's own credential store. Free-text summary support is absent; the former
`summary_max_bytes` option is no longer accepted.
`flush_timeout_seconds` bounds detached delivery; it never delays a run return. `spool_dir` overrides the default
`<state dir>/anx-run-links` outbox. `allowed_orgs` is an optional owner
restriction (at most 64 names): empty, the runtime default, allows any owner;
a non-empty list restricts repository metadata and typed PR/issue evidence
to those owners. PR/issue evidence must also match the run CWD's local
`origin` owner/repository. Registrations send `cwd` and origin
`repository: {host, owner, name}` for any remote host. URL userinfo is stripped
before parsing. Git lookup clears all inherited `GIT_*` overrides. Repository
components need only be well-formed; there is no GitHub charset, 100-character,
IP-like-name or Tailnet-name restriction. Each outbound field still passes
credential detection; only a matching field is omitted.
This follows David's 2026-10-24 ruling permitting repository, user and local
path disclosure. Suggested shared-workspace restrictions are documented in
[the agentctl-config proposal](agentctl-config-run-links.md).
Registration v5 adds `cwd` and `repository`; existing v4 spool entries remain
deliverable with their typed evidence under the same validation and origin checks.
Result text/JSON lines are never parsed as evidence. Prompt, transcript and
answer text never go out. Card refs require a fresh ANX workspace catalog
confirmation in the delivery batch. Without this section, labeled runs still
register with these defaults.
`agentctl anx status` emits validated workspace aliases (`[redacted]`
otherwise), a credential-checked `spool_dir` path (`[redacted]` on a match),
spool `present`/`absent`, and pending/dead-letter counts. It remains read-only.

## Profile selection

`--profile <name>` selects an exact named profile. If it is omitted, the
configured `default_profile` is used where a command needs profile-backed
settings. Commands that do not need a profile continue to operate without one.
An advisory-guidance-only profile is valid even when it has no adapter or
Multica entry; it can be selected for callers that need preferences without
executable provenance checks.

Setting an existing profile merges provided fields by default. Use `--replace`
only when replacing the entire profile is intentional. Unknown schema versions,
missing selected profiles, incomplete Multica authority records, credentialed
URLs, and unsafe paths fail closed.

`config set-profile` does not author or clear `agent_preferences` or `delegation`. When it
updates adapter or Multica fields on a profile that already has reviewed
preferences, it preserves those preferences, including with `--replace`.

## Explicit operator-managed bundles

A team or individual may keep nonsecret profiles in a separate public or
private Git repository. The config-bundle schema is intentionally narrower than
the local config schema:

```json
{
  "schema_version": 1,
  "default_profile": "coordinated",
  "profiles": {
    "coordinated": {
      "adapters": {
        "codex": {"executable": "/opt/agent-tools/bin/codex"}
      },
      "agent_preferences": {
        "mode": "advisory",
        "preferred": [
          {"agent": "cursor", "model": "composer-2.5", "speed": "regular", "use_for": "default"}
        ]
      },
      "multica": {
        "executable": "/opt/agent-tools/bin/multica",
        "profile": "example-profile",
        "workspace_id": "example-workspace",
        "server_url": "https://coordination.example.com",
        "app_url": "https://coordination.example.com"
      }
    }
  }
}
```

Select one exact local file explicitly:

```bash
agentctl --config-bundle /absolute/path/to/config-bundle.json \
  config bundle validate
agentctl --config-bundle /absolute/path/to/config-bundle.json \
  config bundle show
agentctl --config-bundle /absolute/path/to/config-bundle.json \
  config bundle plan
```

The bundle must be a regular non-symlink file and must not be group- or
world-writable. A normal read-only Git checkout file may therefore be `0644`.
The commands report its exact source path, byte count, schema version, and
SHA-256 digest.

Composition with `--config-bundle` is read-only and invocation-scoped. Bundle
profiles are added after safe built-ins and the selected user config. A profile collision fails closed
unless the definitions are identical. A bundle default cannot replace a
different user-config default.

Bundles can contain adapter executable expectations, advisory agent
preferences, and an optional exact Multica authority. They cannot add adapter
arguments, callback commands,
installation roots, tokens, or arbitrary fields. An adapter executable in a
bundle is a profile/doctor expectation; it never rewrites the native argv after
`agentctl run --`.

For a durable Git-backed live config, initialize an explicit source:

```bash
agentctl config source init \
  --remote git@github.com:owner/agentctl-config.git \
  --ref main \
  --plan
agentctl config source init \
  --remote git@github.com:owner/agentctl-config.git \
  --ref main
agentctl config source status
agentctl config source update
agentctl config doctor
```

The default repository file is `config-bundle.json`; override it with
`--bundle <repository-relative-path>`. The default managed checkout is
`$XDG_DATA_HOME/agentctl/config-source`, falling back to
`~/.local/share/agentctl/config-source`; override it at initialization with
`--checkout <absolute-path>`.

`source init` and `source update` are explicit network and local-write actions.
They ask native Git/SSH to authenticate noninteractively, validate the fetched
bundle before applying it, materialize a canonical owner-only `0600` live
config, and record its commit and content digests in an owner-only state file.
On first setup, an existing valid live config may be adopted when the bundle
only adds missing profiles or profile fields. Any replacement or removal of an
existing value remains a conflict, and the error reports the specific reason.
An update reports `changed: true` when the pinned source revision advances,
even if that commit leaves the materialized bundle bytes unchanged.
The checkout is a managed cache, not an editing workspace. Dirty checkouts,
bundle-owned live-config edits, remote changes, invalid bundles, and non-fast-forward Git
history fail closed. Edit and push through a separate authoring clone.

The host-local `journal` and `bootstrap` sections are preserved by source
init/update/restore and excluded from live-config drift detection. Formatting
changes alone are also ignored; bundle-owned values still fail closed.
Config-source state schema version 2 records `live_config_sha256` as the SHA-256
of canonical live config with these two sections omitted. Status output's
`live_config_sha256` and `expected_live_config_sha256` use this same scope;
`bundle_sha256` continues to hash the exact bundle bytes.

Existing version 1 state is supported without reinitialization. Read-only
status/doctor compare against the exact applied Git object's bundle, verified
against the recorded `bundle_sha256`; they never migrate state or fetch. A
missing or mismatched applied bundle reports `applied_bundle` drift and fails
closed. The next successful update or restore upgrades the state to version 2.
A state-only upgrade reports `changed: true` without changing `applied_at`;
repeating it reports `changed: false`. Older binaries cannot read version 2 state.

After upgrading from a release affected by host-local drift, converge with:

```bash
agentctl config source update
```

This preserves local policy (including `journal.retention.enabled=false`). If
the source has not advanced and the live materialization is already complete,
migration writes only the state file, leaving live config bytes intact.
Bundle-owned drift still refuses the update with
`conflict` (exit 8); inspect it before choosing restore. No force or init reset
is needed. `agentctl config source restore` is the offline alternative and
restores bundle-owned values from the clean pinned checkout while preserving
valid host-local policy.

`anx` is bundle-owned and is materialized by source init/update/restore, just
like profiles and skills. Init refuses to remove or replace an existing live
`anx` section. Older source writers silently omitted bundled `anx`; the next
update repairs that omission even if the source commit is unchanged, preserves
host-local policy, and records the corrected digest. Offline restore repairs
it from the verified pinned bundle as well. Both schema-1 state and schema-2
state produced before this fix are supported. Manual bundle-owned changes
still refuse update before fetching, including changes to `anx`; recovery is
not an adoption of live edits. A repair reports `changed: true`, then becomes
idempotent on subsequent updates.

`source status` and either command's `--plan` form perform no fetch and make no
filesystem changes. Plan output distinguishes the current plan invocation from
the eventual apply invocation and states that the remote and bundle were not
validated. Updates are never implicit during `run`, `doctor`, or config reads.
Repository credentials and SSH configuration remain entirely owned by native
Git/SSH.

The bundle may select a separate Git-backed Skill Hub manifest and update
policy. Skill bodies remain exclusively in that Hub rather than being copied
into the config repository. `agentctl skills update` pins a fast-forward Hub
revision and auto-reconciles clean managed copies; read-only projections never
fetch. See [Managed Skill Hub packs](managed-skills.md).

On a new Mac, verify prerequisites before initialization:

```bash
git --version
ssh -T git@github.com  # or the equivalent check for your Git host
agentctl config source init --remote git@github.com:owner/agentctl-config.git --plan
```

The repository must contain `config-bundle.json` at the selected ref unless
`--bundle` names another repository-relative file. The plan is a local syntax
and path review, not a network preflight. The real init reports typed Git
dependency or authorization failures.

If `source status` reports only `live_config` drift, inspect and restore the
exact already-pinned bundle without a fetch:

```bash
agentctl config source restore --plan
agentctl config source restore
```

Dirty checkout, checkout revision, or bundle drift is never overwritten by
restore. Fix the authoring repository or managed-checkout cause first. A
non-fast-forward remote update is rejected; restore the reviewed remote history
or choose a new source/ref rather than silently accepting rewritten history.
`doctor` includes configured source status and becomes unhealthy on source
drift.

Do not place API tokens, SSH keys, callback signing secrets, cookies, prompts,
results, or native session data in such a repository merely because it is
private.

## Precedence

The implemented precedence is deliberately small:

1. safe built-in behavior;
2. the selected user config file;
3. one explicit additive `--config-bundle`; and
4. explicit command-line flags and profile selection.

The Git source materializes the live user config; it is not an additional
runtime precedence layer. Local `config set-profile` changes deliberately
produce drift and must be reconciled in the source repository.

Environment variables select documented paths or context handles; they are not
a general policy scripting layer. Configuration is data, not executable code.

## Journal retention

The host-local `journal` key controls maintenance by an explicitly running
supervisor. It defaults to on with an age cutoff of 14 exact 24-hour days:

```json
{"journal":{"retention":{"enabled":true,"days":14}}}
```

Set `journal.retention.enabled` to `false` to disable automatic deletion.
Omitted or zero `days` means 14; the supported range is 1–3650. The supervisor
reloads this key each maintenance pass (at most every five minutes); a policy edit does not require a restart. Invalid
config defers retention and surfaces a maintenance error. Source sync preserves
this host-local policy; additive config bundles cannot set it.

The [policy schema](../schemas/journal-policy.schema.json) describes the value
under `journal`. Only acknowledged, terminal, lineage-free records strictly
older than the cutoff qualify. Subscriptions, delivery references and other
cleanup protections still apply. ANX run links are exempt from automatic and
manual cleanup. Source bindings (including Multica) and request keys do not
protect a record past the cutoff: automatic retention, like manual cleanup,
replaces request-key bindings with compact durable refusal tombstones. The
same key and digest return non-retryable `conflict` (exit 8),
`diagnostic_code=execution_replay_expired`, and the original execution ID.
Changed inputs still conflict. A distinct key is required for deliberate new
work. Caller/delegation snapshots, source bindings and outcomes are reclaimed
with the execution; the native session or Multica issue itself is never
changed. A request key written after a pass planned its candidates defers that
candidate instead of being tombstoned.

Maintenance runs at most once every five minutes, with a 30-second deadline and
at most one batch of 128 events and one execution. Copied metadata pages and a
cursor survive a timeout in the running supervisor; no DB handle survives a page.
The same stable proof is reused for selection and commit, avoiding a second full
scan. Intervening commits invalidate it safely, including writes by old binaries.
Busy, conflict and timeout deferrals are logged to stderr and remain visible in
supervisor health as `last_maintenance_error` with `last_maintenance_error_at`
from the actual failed pass; cadence ticks do not refresh that timestamp. A
completed, unchanged bbolt generation needs only one short read on the next
pass. Subscription expiry, the next terminal ageing into the cutoff, or changed external link
protections forces a rescan; a deletion also invalidates the fast path so a
backlog continues draining.
No CLI read runs retention. No separate retention environment switch is used.
See [retention and cleanup](state-security-and-privacy.md#retention-and-cleanup).

### Cloud delegation settings

List `codex-cloud`, `claude-cloud`, `antigravity-cloud` or `cursor-cloud` with a reviewed
model in `agent_preferences.preferred`. They can also be candidate
harnesses in `capacity.pools`. Use the exact cloud name or select the
pool explicitly.

```json
{
  "adapters": {
    "codex-cloud": {
      "environment": "<owner>~asenvcfg_<hex>",
      "environments": {
        "Git-on-my-level/anx-saas": "<owner>~asenvcfg_<hex>",
        "zhc": "<owner>~asenvcfg_<hex>",
        "default": "asenvcfg_base"
      }
    }
  }
}
```

The Codex Cloud executable defaults to `codex`. A `codex-cloud` adapter entry
requires a saved environment ID, which `codex exec --cloud --env` takes on
every launch (Codex 0.175 or later). Saved IDs look like
`<owner>~asenvcfg_<hex>`. The interactive `codex --cloud` environment picker lists
them; a `ccarenv_` runtime ID is rejected at launch, and refused outright in an
`environments` map. The saved environment pins repository and ref, so
`codex-cloud` refuses `selector.settings.branch`.

Saved environments are scoped to one account and one repository, so
`environments` maps a target repository to an environment. Keys are a GitHub
`owner/repo` (matched case-insensitively), a bare repository name, or
`default`. The target repository is `selector.settings.repo` when set, else the
GitHub `origin` of `--cwd` when it is a checkout, else unknown. Resolution
tries an exact `owner/repo` key, then a bare-name key equal to the repository
name, then the one `owner/repo` key whose name equals a bare
`selector.settings.repo` (two such keys refuse with
`delegate_cloud_repo_ambiguous`), then `default`, then the single
`environment`. With nothing matched, preflight exits 2 with
`delegate_cloud_environment_required` and lists the configured keys. An
explicit `selector.settings.environment` skips the map. A launch outside a Git
checkout works when the repository is named or a default exists.

`claude-cloud` uses the same `environments` maps, `environment` fallback, pool
filtering and account rules with Anthropic-hosted IDs matching
`^env_[A-Za-z0-9]{8,64}$`; validation refuses `ccpool_` (self-hosted) and
`ccarenv_` (runtime) IDs and Codex saved IDs. Its executable defaults to
`claude`; point a candidate or the adapter at the account launcher (for
example `~/.local/bin/claude-2-cloud`), which owns the account's stored
claude.ai login. `claude-cloud` always resolves the target repository from the
checkout's GitHub `origin` and refuses a different `selector.settings.repo`.
`config set-profile --environment` sets Codex Cloud environments only.

```json
{
  "capacity": {"pools": {"cloud-claude": {"candidates": [
    {"harness": "claude-cloud", "model": "<model>", "account": "claude-2", "executable": "/abs/claude-2-cloud",
     "environments": {"anx-saas": "env_<id>", "default": "env_<id>"}},
    {"harness": "claude-cloud", "model": "<model>", "account": "claude-1", "executable": "/abs/claude-1-cloud",
     "environments": {"anx-saas": "env_<id>"}}
  ]}}}
}
```

`antigravity-cloud` uses the same maps for the Antigravity Remote Project name
or ID. Names with spaces are not accepted; use the ID. The project is optional:
with nothing configured, `--project` is omitted and `agy` chooses.
`selector.settings.environment` overrides the map. Like `claude-cloud`, the
repository comes from the checkout's GitHub `origin`. The executable defaults
to `agy`.

```json
{
  "adapters": {
    "antigravity-cloud": {
      "environments": {"Git-on-my-level/agentctl": "<project-name-or-id>", "default": "<project-name-or-id>"}
    }
  }
}
```

A cloud pool with several accounts needs `environments` on each candidate,
because an environment ID saved by one account fails on another:

```json
{
  "capacity": {"pools": {"cloud-codex": {"candidates": [
    {"harness": "codex-cloud", "model": "<model>", "account": "codex",
     "environments": {"anx-saas": "<owner-1>~asenvcfg_<hex>", "default": "asenvcfg_base"}},
    {"harness": "codex-cloud", "model": "<model>", "account": "codex-2", "executable": "/abs/codex-2",
     "environments": {"anx-saas": "<owner-2>~asenvcfg_<hex>"}}
  ]}}}
}
```

Before capacity ranks a pool, delegate drops cloud candidates with no
environment for the target repository (warning
`cloud_candidate_missing_environment`), and exits 2 with
`delegate_cloud_environment_required` when none remain. A candidate without
its own map uses the adapter's only when the pool has one cloud account. An
explicit `selector.settings.environment` in a multi-account pool must appear in
exactly one account's configuration; otherwise delegate refuses with
`delegate_cloud_environment_account_unmatched` or
`delegate_cloud_environment_account_ambiguous`, and an inferred pool never
falls back to the default account. `config doctor` reports each cloud
candidate's configured keys as `capacity.pool.NAME.candidate.N.environments`.

`cursor-cloud` has no saved environment: agentctl creates the agent through
the Cursor Cloud Agents API on the checkout's GitHub `origin`, starting from
`selector.settings.branch` or the current branch (push it first; Cursor's
GitHub integration must reach the repository). The API key comes from the
candidate's or adapter's `executable`, an account launcher such as the
hostctl `cursor-<acct>` link that exports `CURSOR_API_KEY` from its own secret
and execs `$CURSOR_ACCOUNT_REAL` (agentctl sets it to itself). Without an
executable, agentctl uses `CURSOR_API_KEY` from its own environment. The key
never appears in config, argv, output or the journal. `windows` names the
capacity-facts windows the model draws on: Grok on Cursor bills the
first-party `cursor` window.

```json
{
  "capacity": {"pools": {"cloud-cursor": {"candidates": [
    {"harness": "cursor-cloud", "model": "grok-4.7", "account": "cursor-2", "executable": "/abs/cursor-2", "windows": ["cursor"]},
    {"harness": "cursor-cloud", "model": "grok-4.7", "account": "cursor-1", "executable": "/abs/cursor-1", "windows": ["cursor"]}
  ]}}}
}
```

The model is a Cloud Agents model ID (`GET /v1/models`), optionally with
`[key=value,...]` parameters (`grok-4.7[effort=high]`), which agentctl sends
as `model.params`. A model flag records the requested model. Cloud model
availability and effective model are unverified by agentctl.
