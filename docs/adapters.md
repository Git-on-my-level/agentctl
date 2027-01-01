# Adapter contract

## Principle

Adapters observe and invoke native tools without replacing them. Model routing,
permissions, authentication, session semantics, and backend-specific arguments
remain owned by the native backend.

## Required adapter interface

An adapter declares metadata and implements the capabilities it actually
supports:

```text
probe       installation, version, auth/readiness, supported features
launch      execute an argv array and discover the native session reference
attach      bind to an existing native reference
snapshot    obtain current state with observation freshness
events      stream or poll normalized events from a cursor
result      retrieve the backend's terminal state/result metadata
result_content retrieve bounded final answer content when the adapter proves it
resume      optional; resume the same native session
steer       optional; deliver a new instruction to a running session
cancel      optional; request native cancellation
artifacts   optional; enumerate references without copying content
```

Unsupported capabilities return a stable `capability_unavailable` error. They
never silently degrade into a different mutating action.

The interface is transport-neutral. An in-process adapter, subprocess plugin,
Multica runtime adapter, and remote read-only observer must expose the same
manifest/probe shapes; core code does not assume Hermes, a shared home
directory, or access to a harness session database.

## Capability negotiation

The static manifest declares what an adapter implementation knows how to do.
`probe` produces an instance-specific result for the exact executable, backend
version, profile, host, and authority endpoint. Dispatch uses the intersection
of requested semantics, manifest support, successful probe evidence, and caller
policy. It never infers support from adapter name alone.

Registered version-1 capability names are:

```text
launch attach snapshot events result resume steer cancel artifacts history
context_injection promotion durable_idempotency durable_events remote_callback
```

`resume` and `steer` are negotiated from the exact argv and prompt delivery,
like `result_content`. `resume` means a later invocation can continue the
native session once its turn has completed; see
[Follow-up turns](follow-up-turns.md). `supported` means a live input stream; `degraded` means the
session is interrupted and resumed. See [Steering](steering.md) for the routes
each adapter has and the evidence behind them.

Each capability reports:

```json
{
  "name": "events",
  "status": "degraded",
  "source": "bounded_poll",
  "semantics_version": 1,
  "constraints": {
    "history": false,
    "ordering": "observation",
    "minimum_poll_seconds": 15
  },
  "reason": "Backend has exact status lookup but no durable event stream"
}
```

`supported` means all versioned semantics are available under the stated
constraints. `degraded` is usable only when the caller explicitly permits the
reported weaker semantics. `unavailable` is not silently converted to another
operation. Unknown capability names are preserved by readers; unknown semantics
fail closed for mutations.

Probe results include adapter/backend versions, executable digest/path
sensitivity, profile/endpoint fingerprint, probe time, freshness, and whether
each probe action was read-only. A change to any of those inputs invalidates the
cached result. Critical dispatch and promotion require a fresh probe; ordinary
status may show a stale snapshot explicitly.

The manifest's version action declares its timeout. Version-probing adapters
use five seconds by default; OpenCode gets 20 seconds because its v2 binary can
start slowly under host load, and ZCode gets 30 seconds because its Electron CLI
can be delayed by host load. A timeout reports the adapter, configured timeout,
elapsed time, and that the host may be overloaded; it does not classify the
executable as missing.

## Capability order

Observation uses the strongest available source in this order:

1. Durable backend event stream/outbox
2. Live structured event stream
3. Structured status API
4. Structured native state files
5. Bounded polling of authoritative CLI/API output
6. Process exit plus result-file inspection

The selected source is reported in every snapshot. Fallback is observable and
may emit a `degraded` health event.

Fallback never upgrades guarantees. Polling cannot advertise durable history,
source ordering, or cross-restart wakeup merely because it reconstructs current
state. The event contract records `observation` or `reconciled` ordering.

## Native pass-through

Launch receives an argv array after `--`; no shell re-parsing is permitted:

```bash
agentctl run -- codex exec --json -m gpt-5.6-sol "task"
```

For known executable names, `run` infers the adapter (`agy`, `codex`, `cursor-agent`,
`claude`, `devin`, `devin-cloud`, `omp`, `openclaw`, `opencode`, and `zcode`). `--adapter <name>` remains an explicit override when an
executable is ambiguous or the caller has a reviewed authority mapping. The
argv after `--` is preserved through admission; OpenClaw adds an isolated
local session key at launch.

When the caller explicitly selects `run --prompt-file` or `--prompt-stdin`,
prompt transport is a separate reviewed operation. `--prompt-delivery argv`
appends one exact UTF-8 positional argument; `--prompt-delivery stdin` attaches
the exact bounded bytes as child stdin; `--prompt-delivery stream` sends the
prompt as the first message of the adapter's live input protocol and keeps
stdin open for steering, and fails before launch unless the argv selects that
protocol. Adapters do not infer the mechanism
from a backend name, and prompt bytes are not persisted in the execution
envelope. Without a prompt source, child stdin remains disconnected and argv is
unchanged.

The adapter may add only the minimum flags required to obtain structured events
when this is safe and documented. It must report added flags in `--explain`
output.

Capability negotiation is invocation-scoped. Backend probing establishes what
an installed adapter can support; the exact argv establishes what this launch
actually supports. When stored result content is required, Codex and ZCode require
`--json`, Cursor and Claude require `--output-format stream-json`, OMP
requires `--mode json`, Antigravity requires headless `--output-format stream-json`, OpenCode requires `run --format json`, OpenClaw requires
`agent --local --json -m <nonempty prompt>`, and Devin accepts ACP (`devin acp`) or expert print mode (`-p`). A missing or conflicting mode fails before dependency
probing, journal creation, or child launch. agentctl reports the required mode
but never silently rewrites the caller's argv.

If an existing native flag conflicts with supervision, launch fails with a
structured explanation instead of overriding the caller silently.

ZCode discovery checks `zcode` on PATH, then the legacy
`~/.zcode/server/agents/glm/zcode-agent`. Current ZCode.app builds bundle the
CLI (`Contents/Resources/glm/zcode.cjs`) but install neither of those. In that
case the probe fails with `diagnostic_code: zcode_launcher_missing`. Its
details list the searched paths and, when the bundled CLI exists, name it in
`app_bundled_cli` and give a remediation. The remediation is a PATH launcher
that runs the bundle under `ELECTRON_RUN_AS_NODE=1` with both provider-config
environment variables set. agentctl does not launch the app bundle itself,
because the model default lives in a provider config that the operator owns.

Context injection is separately negotiated. An adapter declares one or more
reviewed mechanisms (`environment_path`, `native_argument`,
`native_instruction_file`, `authority_artifact_ref`) and whether the harness
actually guarantees delivery to the worker. If required context cannot be
delivered, launch fails before starting the native command. The generic process
adapter may provide `AGENTCTL_CONTEXT` and
`AGENTCTL_CONTEXT_FINGERPRINT` environment handles but cannot claim the child
model read them. Native child execution metadata is defined in the
[execution envelope](execution-envelope.md#native-child-environment).

## Initial adapters

### Antigravity

- The canonical adapter is `antigravity` (`agy` is an alias). Discovery checks
  PATH and then `~/.local/bin/agy`. The read-only version probe runs
  `agy --version`. Sign in once in an interactive Antigravity CLI session
  before running headless. The probe reports installation and version.
- An expert one-shot invocation can use
  `agentctl run -- agy --output-format stream-json -p "Summarize this change"`.
  Managed delegation uses `--input-format stream-json --output-format stream-json`
  and submits the prompt as an NDJSON user message. Configure the exact
  `model` and optionally `effort` (`low`, `medium`, `high`, `xhigh`, or `max`).
- Coding delegates disable slash expansion and use the native permissions
  policy unless `delegation.unattended_coding_permissions` grants
  `--dangerously-skip-permissions`. `read_only` access is unavailable because
  `--mode plan` applies a planning instruction without enforcing write
  restrictions under the native permission policy.
  [Google Antigravity execution modes](https://antigravity.google/docs/cli/modes/)
- Only a structured `result` with `status: SUCCESS` and a clean process exit
  can complete the execution. The terminal response takes precedence. An
  empty response can use the bounded text deltas of the latest assistant
  response step, labeled `assistant_message_fallback`. Progress events carry
  metadata. The result carries the numeric native
  usage counters, which can be cumulative within an open stream.
- Managed streaming supports queued live input and acknowledges it when the
  native CLI finishes the corresponding `user_input` step. A completed
  managed execution can be continued with `--conversation <recorded-id>`.
  A new turn uses the recorded conversation and original recipe. Native
  observations and control are limited to the owned process.
  [Google Antigravity headless mode](https://antigravity.google/docs/cli/headless/)
- Bootstrap and managed skill packs use `~/.gemini/config/skills`.
  [Google Antigravity customization discovery](https://antigravity.google/docs/customization-discovery/)

### Codex

- Discover `thread_id` from structured events.
- Preserve Codex sandbox, model, effort, and worktree behavior.
- Support attach/resume only when the installed CLI exposes a verified route.
- Treat parent process exit and turn completion separately.

### Cursor

Thinking, assistant, and tool envelopes describe phases within a task. Their
`completed`, `done`, or failed subtypes/statuses do not terminate the task, and
tool results are never assistant answers. The task's explicit result envelope
owns completion. If the process exits or reaches its deadline without that
result, phase completion cannot turn the outcome into success. This rule is
specific to Cursor's native stream; Multica lifecycle statuses keep their own
meaning.

- Consume `stream-json`.
- Use `result.is_error`, not process exit code alone.
- Prefer terminal `result` content, but retain the last bounded assistant text
  as a fallback when a successful terminal envelope has no result body. Tool,
  reasoning, and user content are never eligible fallback sources.
- Report `empty_terminal_result` and `assistant_message_fallback` as
  metadata-only diagnostics when that fallback is required.
- Classify a locked macOS login keychain during the read-only version probe as
  authentication-required with an actionable diagnostic, without copying raw
  native stderr into the error envelope.
- Preserve workspace trust and approval-mode semantics visibly.
- Treat omitted `--mode` as Cursor's normal Agent behavior and `--mode ask` as
  read-only Q&A. Reject `--plan` and `--mode plan` by default because Cursor can
  emit an intermediate assistant message followed by a successful terminal
  envelope without a completed plan body; the explicit
  `--allow-unreliable-result` escape hatch records caller acceptance.
- Emit metadata-only progress phases (`initializing`, `thinking`, `assistant`, `tool`,
  and `completing`) without tool output or reasoning.
- Preserve a bounded, redacted stderr diagnostic in explicit failed outcomes
  when no structured error is available; events and callbacks remain
  metadata-only.
- Label stored content provenance (`assistant_terminal_result` or
  `assistant_message_fallback`) so callers can assert an assistant source.
- Retain Cursor session ID for attach/resume. Resume is supported after a
  completed turn only; an interrupted turn loses its prompt.

### Claude Code

- Consume structured streaming output when available.
- Pass configured effort after the model as `--effort <level>` for `low`,
  `medium`, `high`, `xhigh`, and `max`; other values such as Codex-only
  `ultra` fail recipe validation.
- Pass `settings.auto_compact_window` as `CLAUDE_CODE_AUTO_COMPACT_WINDOW`, a bare
  token count from 100000 to 1000000, for that launch only. It outranks every
  settings file and never writes the host default. Other harnesses refuse it.
- Reject explicit service speed and fast model variants as before.
- Preserve native permission mode and hooks.
- Do not read unrelated Claude project/session history during attachment.

### OpenCode

- Launch `opencode run --format json`; `--model` takes an exact `provider/model`
  ID. Prompt delivery is one positional argument (use `--` before the prompt).
- Prefer completed `text` parts (`part.type: "text"` with `part.time.end`)
  from the final step. Require exit 0, an answer, and that step's
  `step_finish` event (`part.type: "step-finish"`, `part.reason: "stop"`).
  Missing or non-stop finishes fail with `incomplete_terminal_result`; a
  stopped step without an answer fails with `empty_terminal_result`. Neither stores
  partial answer content. Error events and nonzero exits remain failures. An
  exit before any OpenCode event, including a zero exit, fails with
  `opencode_exited_before_any_event` unless stderr carried a recognized cause
  (authentication, network, capacity), which keeps its own classification. The
  outcome retains the native exit code and any content-free stderr fingerprint.
- Morph DeepSeek V4.1 Flash delegations (`morph/morph-dsv41flash` and
  dated snapshots such as `morph/morph-dsv41flash-1214`) add `--thinking` to expose completed
  `reasoning` parts in the JSON stream. Recovery and ordinary text precedence
  were exercised with OpenCode 1.17.13, 2.2.6, and 2.3.2. The managed recipe
  omits the display flag when the existing probe reports a version older than
  1.17.13, preserving the ordinary text path. Expert `run` supports
  recovery with one of those exact model IDs, selected with `--model` or `-m`.
  Put one of `--thinking`, `--thinking=true`, or `--thinking true` before the
  native `--` prompt separator. Conflicting or repeated flags disable fallback
  negotiation. When there is no
  completed text, the adapter can recover the answer after the model's literal
  `</think>` marker in a completed reasoning part from the same session and
  assistant message as the stopped step. The marker must immediately follow
  sentence-ending punctuation. The answer can start immediately or on the
  next line. Split usage with positive visible output and reasoning counts
  disqualifies recovery. An unsplit completion total may count reasoning as
  output. If the start omitted a message ID, a candidate remains provisional
  until a typed stop confirms its session and message. Repeated candidates
  with the same answer are idempotent. Each candidate must contain the marker and answer suffix
  in one frame. The CommonMark parser excludes markers inside code spans,
  blockquotes, fenced or indented code, and verbatim HTML. Prose quotes within
  the current paragraph also exclude a marker. A code span crossing the marker
  makes the boundary ambiguous even when the suffix parses on its own. Conflicting marked
  candidates or later unmarked parts with content leave the answer ambiguous.
  An unclosed fence makes a marker inside its Markdown container ineligible.
  Blank and punctuation-only suffixes are ineligible. Another thinking tag
  in the answer is accepted only as a literal inside CommonMark code.
  With reasoning recovery enabled, a first completed text part reconciled after
  the stop takes precedence when it has the stopped part's session and
  `messageID`, as emitted by the verified OpenCode versions. When a message ID has
  been reused across steps, a reasoning part cannot establish which step owns
  the answer. A first text part reconciled after the stop is also ambiguous.
  A same-session stop without a message ID can confirm already bound ordinary
  text. It cannot confirm a reasoning-derived answer. Text with ambiguous
  identity cannot supply an answer. An ambiguous late suffix in a bound text
  part leaves the turn incomplete.
  Text from a known foreign session is ignored in that mode. Ordinary invocations
  retain the legacy completed-text and stopped-step contract.
  Stored JSON results identify recovered content with
  `outcome.content.source: "assistant_reasoning_fallback"`. Callers may assert
  that source with `--require-result-source` or omit the flag to accept either
  answer form. `assistant_terminal_result` still selects normal text. Capability
  negotiation reports whether the exact invocation enables the optional fallback.
  Static declarations without an invocation omit that evaluation.
- Bound cumulative answer buffering to a 1 MiB UTF-8 prefix (including part
  separators) and mark truncated results. Discard excess text while retaining
  final step controls; observations retain metadata rather than another text copy.
  Repeatable reasoning and tool-progress metadata coalesce to one event.
  Completed parts needed for answer extraction and the `retry`, `step_start`,
  and `step_finish` controls can still be processed beyond the stdout budget.
  Reasoning recognition accepts at most 16 MiB of extra candidate frames per
  execution. If that allowance is exhausted, the fallback cannot use an
  incomplete set of reasoning parts.
- Reset answer and completion evidence on a new `step_start`. With recovery
  enabled, a retry also resets the answer and a repeated start for the same
  message and native part preserves the current answer.
  Non-stop finishes discard earlier narration. Tool payloads and the reasoning
  before the answer boundary are discarded. Events carry metadata only.
- Structured `retry` events emit metadata-only progress and update the latest
  `rate_limit` record with attempt, retry delay/time, provider error type and
  explicit numeric HTTP status. Provider messages never enter these events.
  The error type is kept only from the short `provider.` classifier namespace
  (`^[a-z0-9][a-z0-9._-]{0,63}$`); any other or credential-shaped value is
  recorded as `unclassified` rather than persisted verbatim.
  `status` and `await` outcome details expose the same numeric retry metadata.
  A terminal failure is retryable `provider_capacity` only when the unresolved
  cause is the structured provider error itself and an event supplies numeric
  HTTP `status: 429`; a provider/native code `429`, a string status, or
  rate-limit wording alone does not qualify. When the run ends with a local
  completion/extraction diagnostic (for example `incomplete_terminal_result`
  after a retry), that diagnostic is kept and the retry stays separate
  `rate_limit` metadata. OpenCode's `provider_capacity` message identifies HTTP
  429 and advises waiting before retrying with the same model. A reconciled
  stop can retain the pending failure in the execution state. The retry and
  error events carry its HTTP evidence, and the internal reconciliation flag
  is consumed before the stop event is journaled. This failure classification
  applies with or without reasoning recovery.
- Sum `step_finish.part.tokens` counters across the execution into numeric
  `token_usage` metadata: input, output, cache read/write, and reasoning when
  present. Cost, text, reasoning content, and raw token objects are not retained.
- Native continuation and failed-turn parking support CLI 2.2.6 and 2.3.2.
  Both the recorded and freshly probed CLI versions must be allowlisted.
  Explicit `--server` and `--standalone` recipes remain unverified and refused.
- Delegated completed and exited failed turns continue with the frozen recipe
  plus `--session <recorded-id>` before `--`. Only the recorded binding selects
  the session: an unknown OpenCode id would silently create a new session.
  Argv prompt delivery and `run --format json` are required; recipes that
  already select/fork a session or create a worktree are refused.
  On execution, before admission or prompt delivery, the same executable checks
  the exact session using `session export --sanitize -- <recorded-id>` in the
  frozen environment and working directory. Both streams are discarded; a
  nonzero exit or timeout fails closed as `continue_opencode_session_unverified`.
  Plans probe the version but do not export history. Concurrent external deletion
  between this check and launch is outside agentctl's control.
- Known-session network failures and capacity failures that have no eligible automatic retry park as
  `attention`/`blocked` with `paused_network`/`paused_capacity` after client exit.
  Same-key replay never relaunches. Use a new-key `continue` instruction to
  inspect native history, reconcile prior tool effects, and return the previous
  final answer if the background turn already finished. Eligible native
  delegates recover structured 429s and stopped turns without an answer through
  [bounded automatic continuation](follow-up-turns.md#automatic-opencode-recovery).
  A late answer after transport loss remains in native history until a
  continuation can retrieve it.
- Cancellation and observation are limited to the owned local process. A
  shared background turn can outlive that process, so interruption and live
  steering remain unavailable. Recovery was verified with OpenCode 2.2.6 native
  history (read-only disposable database copy, 2026-11-11): two clients emitted
  error events and exited 1, then restarted server turns finished successfully.
  A concurrent `models` command reported an unresponsive background service
  before replacement `serve --service` startup. The cause of unresponsiveness
  was not established. `--standalone` is not added: private-server recovery has
  not been verified. On 2026-11-24, the installed 2.3.2 Morph wrapper exported
  and resumed a completed turn and a failed turn from a disposable SQLite
  copy. Both answers recalled a synthetic value from the earlier turn under
  the exact recorded session ID. The failed source exited 1 with
  `provider.no-route` for a deliberately unavailable model, then resumed
  using the configured DeepSeek model. Unknown-session export exited 1 with
  empty stdout and the session count stayed at two. An isolated managed
  service used a separate localhost port and was stopped after each stage.
  Expert `run` adds no permission flag.
  Granted coding delegation adds OpenCode v2 `--auto` and reports
  `permissions: constrained` because explicitly denied permissions remain denied.
  `read_only` delegation remains unavailable rather than inferring an enforcement
  mode. Multica retains its own issue/run and result authority; this native
  parser does not establish Multica OpenCode runtime support.

#### OpenCode provider admission

Configure an optional `admission.buckets` map on the active profile. This
example starts a Morph DeepSeek bucket at two host-local slots, with a one-slot
fallback and a ceiling of four:

```json
{
  "admission": {
    "buckets": {
      "morph-deepseek": {
        "harness": "opencode",
        "model_prefix": "morph/morph-dsv41flash",
        "enabled": true,
        "initial_window": 2,
        "min_window": 1,
        "max_window": 4,
        "static_fallback_window": 1,
        "target_throttle_rate": 0.08,
        "decrease_factor": 0.7,
        "increase_interval_seconds": 60,
        "sample_window_seconds": 300,
        "max_wait": "5m"
      }
    }
  }
}
```

Use `model` for an exact ID or `model_prefix` for a prefix. An exact selector
wins, then the longest prefix wins. Set `enabled: false` to disable a bucket,
including when it shadows a broader rule. An absent block leaves launches
unchanged. Deploy the compatible binary before adding the block. Remove the
block before rolling a binary back to a version that rejects it.

The controller increases by one when the observed throttle rate is below the
target and all slots were occupied. Above target it multiplies the window by
the decrease factor, rounds down, and clamps at the minimum. Zero observations
and a rate exactly at target leave the window unchanged. It evaluates on
admission and observation writes, at most once per interval. Attempts count
OpenCode `step_start` events plus structured 429 `retry` and `error` events.
Goodput is successful step starts divided by the lookback in minutes. This
telemetry is a proxy for provider requests and does not measure the shared
provider key's output-token budget.

Every launcher on a host must use the same profile bucket and journal
directory. The owner-only sidecar under `<journal directory>/admission/` holds
controller state and leases separately from the execution journal. Native
leases and waiting tickets hold per-ticket flocks. Each native grant records
the child's PID and kernel start identity as soon as it launches. If agentctl
crashes before recording that identity, the grant remains counted until the
one-minute launch lease expires. Once the identity is recorded, the grant
remains counted through child cleanup, including after agentctl crashes or
process inspection becomes unavailable. A missing PID or a different kernel
start identity proves the recorded child has exited. External grants verify
the recorded owner across CLI calls and expire one minute after their last
verification if inspection is unavailable. Linux launchers sharing a bucket
use the same PID namespace and procfs view. The reservation covers the local
client process.

The defaults are an 8% target, a 0.7 decrease factor, a 60-second adjustment
interval, a five-minute sample window and a five-minute maximum wait. The
static fallback defaults to the initial window. If the controller file is
missing or corrupt, acquisitions use the static cap while rebuilding state
under the bucket lock. At `max_wait`, a native invocation takes a counted
lease even if the window is full. It records an `admission_max_wait` warning.
Those leases contribute to controller demand and `in_use`. Status marks each
such holder with `over_window: true` and reports the number of these holders.
If the slot state is unusable, a native launch proceeds without a lease and
records an `admission_state_unavailable` warning. The
external CLI reports denied or a typed error, so the external claimant can
defer its claim. Each host owns its window independently.

- `admission match --harness opencode --model ID` returns the bucket and enabled
  flag. With no match, `matched` is false and `bucket` is empty.
- `admission acquire --bucket B --holder ID --pid PID --no-wait` is the claim-loop
  interface. A successful reply may contain `granted: false`. Launch only on a
  grant. Use a stable holder for each claim and pass the long-lived owner PID.
  Without `--pid`, the immediate parent owns the grant. Retry with the same
  holder and owner generation to recover a grant or observe its existing queue
  position. Omit `--no-wait` to queue up
  to `max_wait`, or set `--wait DURATION` for a shorter wait. Priority defaults
  to background. `--priority interactive` moves the ticket ahead of background
  waiters. Each priority uses FIFO. A holder owned by another process returns
  `admission_holder_conflict` (exit 8).
- `admission release --bucket B --holder ID` releases an external reservation.
  Repeat release is safe. Release after a failed claim, cancellation, or
  terminal outcome. Native leases are managed by the native owner.
- `admission observe --bucket B --attempts N --throttled M [--at RFC3339] [--idempotency-key ID]`
  accepts one batch of counts within the sample window. For retries, reuse
  the same key, counts, and explicit timestamp if supplied. Accepted keys are
  retained for one hour per bucket. A repeat returns `recorded: false` and
  `duplicate: true`. Changing the inputs for a retained key returns
  `admission_observation_key_conflict` (exit 8). Disabled buckets still check
  retained keys before applying the sample window, and ignore new valid
  observations. Keys have 1–128 characters,
  start with a letter or digit, and can also contain `._:/-`. If all 4,096
  key entries are still retained, a new keyed observation returns a
  retryable `admission_observation_keys_full` error. Every unkeyed call adds
  its counts. Observe adjusts the sidecar controller. When the execution
  journal is available, native adjustments also produce a content-free
  `admission.window_adjusted` health event on the observing execution.
- `admission status [--bucket B]` reads the bucket without updating it. It
  reports active holders, queue depth by priority, rate, goodput, and the last
  adjustment. `--format prom` emits duration-window gauges and lifetime
  counters with bucket and host labels only. Counters reset if controller state
  is rebuilt. See the [result schema](../schemas/admission-result.schema.json).


### ZCode

- Consume the final `--json` result document when present.
- On terminal failure, classify provider code `1308` or HTTP `429` as retryable
  capacity and preserve a valid reset time when present. Other diagnostic text
  stays available to the shared classifier: `usage limit reached` is capacity,
  while generic quota/rate-limit wording is `quota_exceeded`.
- Replace unknown provider stderr with a bounded generic failure reason. Raw
  stderr, request identifiers, and trace identifiers are not stored.

### ACP client

One ACP v1 client (`internal/adapter/acp.go`) drives every adapter whose exact
invocation selects an ACP server. A reviewed per-adapter profile names how argv
selects ACP and which explicit plan environment entry grants approval; adding an
ACP adapter is a profile entry plus live verification, not a new transport.
Today the profiles are `devin` (`devin acp`) and `devin-cloud`
(`devin acp --cloud`).

Two agentctl-private argv descriptors are stripped before exec:
`--agentctl-acp-session <id>` selects `session/load`, and each
`--agentctl-acp-config <id>=<value>` names a session config option that must
hold before the prompt. After `session/new` or `session/load` the client reads
the session's `configOptions` (from the response, or a `config_option_update`
for a loaded session). For each requested option, in order:

- an option id the session does not list fails with `acp_config_option_unavailable`;
- a value the option does not list fails with `acp_config_value_unavailable`, so
  a native fuzzy match never stands in for the configured id;
- a different current value is sent with `session/set_config_option`, and the
  response's `currentValue` must then equal the request (`acp_config_unverified`
  otherwise; a JSON-RPC error is `acp_config_rejected`).

A current value equal to the request is verified as is, even when a loaded
session no longer lists it (Devin cloud keeps a session's repository but lists
none after `session/load`). No prompt is sent until every option is verified. The verified values are
recorded as `acp_config` on an `acp.config` progress event and on the terminal
event and result; a refusal records `acp_config_mismatch` (`config_id`,
`requested`, `current`). These are operational identifiers (model and
repository ids), never prompt or transcript content. A continuation keeps the
same descriptors, so the loaded session is verified again.

### Devin

Delegation launches `devin acp --model <configured-model>
--agentctl-acp-config model=<configured-model>` as an ACP v1 client
over newline-delimited JSON-RPC 2.0 stdio. The configured id must be one of the
session's `model` option values: Devin resolves `--model` fuzzily (for example
`gemini-4-argon-high` silently ran `gemini-4-argon-medium`), and verification
turns that into a refusal. A configured `settings.effort` adds
`--agentctl-acp-config thought_level=<effort>`, Devin's separate reasoning
option (it lists `medium`, `high`, `max`), verified the same way; `devin-cloud`
refuses effort. The `devin` adapter refuses any `--cloud` argv
(`devin_cloud_requires_cloud_adapter`). ACP requires a nonempty, valid UTF-8
prompt delivered through agentctl-managed stdin. Both plans and launches reject
argv/stream delivery or missing prompt evidence before any ACP server starts;
`--no-store-result` and `--allow-missing-result` do not bypass this validation.
Invalid UTF-8 fails with usage diagnostic `acp_prompt_invalid_utf8` before
probing, execution admission, or JSON encoding, preserving the admitted bytes.
Wrong delivery reports `acp_prompt_delivery_required`; an empty prompt reports
`acp_prompt_required` (the CLI prompt loader can reject empty input earlier).
Capability negotiation requires content-free delivery and byte-count evidence.
The adapter also validates direct launches before exec. These checks do not
change Multica dispatch or expert print-mode prompt handling. The flow is `initialize` (version 1,
empty `clientCapabilities`) → `session/new` (`cwd`, `mcpServers: []`) →
`session/prompt` (`sessionId`, `prompt: [{type: "text", text: ...}]`). The returned
`sessionId` binds the execution's native session. `agent_message_chunk` text
forms the result. A `tool_call` or `tool_call_update` marks a boundary: the
next assistant message chunk discards earlier narration, and subsequent chunks
of that message are joined. A trailing tool update alone does not erase the
buffer. This uses tool activity as the message boundary, without assuming
provider-specific message IDs. Message and tool updates emit only bounded phase metadata.
Prompts, replayed history, tool input/output, and raw RPC errors never enter the
journal. The native session store remains Devin's authority.

Only `stopReason: "end_turn"` succeeds. `cancelled` cancels; `refusal`,
`max_tokens`, `max_turn_requests`, and unknown reasons fail. JSON-RPC errors
fail with `acp_rpc_error` and their numeric code, without their message/data.
Invalid messages, oversized streams, missing session IDs, and premature EOF
fail with explicit `acp_*` diagnostics. Cancel sends the `session/cancel`
notification, waits for the prompt result, then escalates to process termination
within the caller's grace period. EOF closes a finished server; a two-second
shutdown bound prevents unreaped children.

`delegation.unattended_coding_permissions` maps to the frozen native plan's
`AGENTCTL_DEVIN_ACP_APPROVE=1` environment entry (`0` without the grant).
Only an explicit launch environment entry counts; ambient values do not grant
permissions. Permission requests for the current session select the first
`allow_once` option only with that grant. Otherwise the client selects the first
offered `reject_once` option, emits attention, and fails the turn with
`acp_permission_denied`. If no reject option is offered, it falls back to the
ACP `cancelled` outcome. An actually client-cancelled turn always receives the
`cancelled` outcome, even when reject options exist.
No persistent `allow_always` grant is inferred. File-system and terminal client
services are not advertised; all unsupported client requests receive JSON-RPC
`-32601`, without accessing files. Read-only access remains refused because ACP
read-only enforcement has not been verified.

Follow-up turns require `agentCapabilities.loadSession: true`, checked at each
initialization, before sending `session/load` with the recorded ID, cwd, and
empty MCP list. Missing support fails with `acp_load_session_not_advertised`;
there is no fallback to a new session. Load replay is excluded from the answer.
The internal argv descriptor `--agentctl-acp-session <id>` is removed before
exec and converted into `session/load`; it is not a Devin flag. Public continue
plans redact its ID. Existing request-key admission and replay semantics apply;
transport errors never trigger an automatic new session or prompt retry.

Real Devin verification covered initialization, a tool-free prompt, and loading
the same session to recover a marker from the prior turn. Permission, tool,
error, and cancellation cases are covered by the fixture. Steering remains
unavailable because real cancel plus reprompt was not verified for this adapter.
Multica continues to own its issue/run lifecycle; this transport changes only
direct native execution, not Multica dispatch or continuation guarantees.

Expert `run -- devin -p ...` retains the plain-text parser and process-exit
result behavior. A welcome banner is stripped. Print mode still cannot report
a session ID or continue. Delegation no longer selects print-mode flags.

### Devin cloud

`devin-cloud` is a separate adapter with manifest `placement: "cloud"`. It runs
only `devin acp --cloud` (`devin_cloud_requires_acp` otherwise), the local relay
Devin's own REPL uses to drive a cloud session over ACP. The relay ignores
`--model`, so the recipe selects the cloud agent through the session's
`devin_version` config option (for example `devin-swe-2-high`) and never passes
`--model`. Delegate adds `repos=<owner>/<name>` from the GitHub `origin` of
`--cwd` (credentials in the URL are discarded); a checkout without a GitHub
origin fails with `delegate_cloud_repository_unavailable`, and a repository
not connected to the Devin account fails before the prompt with
`acp_config_value_unavailable`. The session clones that repository on Devin's
machines, so the base branch must already be pushed; results land on a remote
branch or PR, not in the local worktree.

The cloud relay can answer `session/prompt` with `end_turn` before it delivers
the turn's final assistant message, so a successful cloud turn settles: the
client keeps reading for up to 20 seconds, and once a trailing
`agent_message_chunk` arrives it ends after two quiet seconds, so a message
split across chunks is kept whole. If no trailing message arrives the turn keeps
the answer it already had; a turn with no answer at all fails with
`acp_answer_missing` instead of completing. A cancellation recorded during the
settle window ends the turn as cancelled. The `app.devin.ai/sessions/<id>`
link from the prompt result's `_meta` is recorded as `session_url` on the
terminal event; any other URL is discarded.

A cloud execution records no workspace identity, so `workspace owners` never
counts it. The relay is still an owner-process child: events, cancel, and the
result follow the same ACP contract as local Devin while that process lives.
The cloud session survives the relay, and `continue` loads it by id. No route
or family alias reaches `devin-cloud`; a selector must name the `devin-cloud`
harness, or delegate fails with `delegate_cloud_harness_required` even when
the selector resolves only to a cloud entry. A family shared by local and
cloud entries is ambiguous. Read-only
access is refused, and the permission label is `unsupported` because Devin's
cloud tool policy is provider-owned.

Protocol references: [initialization](https://agentclientprotocol.com/protocol/v1/initialization),
[session setup](https://agentclientprotocol.com/protocol/v1/session-setup),
[prompt turns](https://agentclientprotocol.com/protocol/v1/prompt-turn), and
[permissions](https://agentclientprotocol.com/protocol/v1/tool-calls).

### OMP

- Consume `--mode json` session events for direct one-shot runs. Retain bounded
  assistant text from authoritative `message_end` records and prefer the last
  assistant message in `agent_end` as the terminal source. Thinking, tool,
  user, and provider payloads are never eligible result content.
- Require `--mode json` when stored result content is expected; preserve native
  argv exactly and fail before launch unless the caller explicitly permits a
  missing result.
- Label stored content provenance (`assistant_terminal_result` or
  `assistant_message_fallback`) so callers can assert an assistant source.
- Prefer ACP/session events for future attach or resume support.
- Keep provider/model routing in OMP.
- Treat OMP statistics commands as potentially mutating local caches and do not
  use them for a read-only probe unless explicitly documented.

### OpenClaw

OpenClaw 2026.6.10 exposes a gateway-free one-shot command:
`openclaw agent --local --agent main --model provider/model --json -m <prompt>`.
Admission consumes option values and requires a nonblank `-m`/`--message`.
Unknown options, duplicate value options, and positional or delimited prompt
forms are refused before launch. Flag-looking option values cannot supply
`--local` or `--json`. Prompts beginning with `-` remain message option
values; agentctl does not insert a positional delimiter before them. Nonblank
payload text retains its original whitespace; multiple text payloads are joined
with two newlines, and whitespace-only payloads are skipped.

The CLI requires a session selector; agentctl adds a unique
`--session-key agent:main:agentctl-…` per local process so independent runs do
not share the default transcript. The response is one JSON object with
`payloads[].text`. A nonzero process exit, an error envelope, or an empty text
payload fails the run. The CLI's `--deliver` flag is omitted, so no channel
delivery occurs. `openclaw acp` requires a gateway and is not used.

Launch, same-process result and result content, and cancellation of the owned
process are supported. Snapshot and events expose only process-local
observations. Attach and resume are unavailable because agentctl has no
verified continuation binding to a prior local run. Context injection remains
degraded because OpenClaw does not guarantee delivery of agentctl's environment
handle to the model. A version probe establishes CLI presence, not provider
authentication; a local run can fail with an OAuth refresh error.

### Multica (optional)

- Bind to exact workspace, issue, and run IDs.
- Read exact issue state through bounded polling (`issue get`). Never read the
  Multica workspace event stream: the Multica workspace event stream is retired (ruling R24, 2026-11-16; capture disabled 2026-09-13 by fork migration 9015).
- Treat run state as primary liveness and issue state as secondary workflow.
- Re-fetch authoritative state before emitting a terminal success package.
- Never create a Multica issue unless the caller explicitly selects Multica or
  invokes promotion.
- Advertise promotion/durable idempotency only if an exact promotion key can be
  stored and queried in Multica-owned metadata after local-state loss.
- Report separately whether context can be passed as a runtime file, artifact,
  or structured reference; do not assume a Hermes profile exists in the worker.

### Generic process

- Observe PID, process group, exit status, stdout/stderr/result paths.
- Never interpret successful exit as domain success without an explicit result
  contract.
- The direct child is the process-group leader. Its exit status is the only
  exit status agentctl records. A grandchild's exit code is not that status.
- Stdout and stderr are pipes drained before the direct child is reaped, so a
  structured terminal record a child writes on the inherited stdout is kept.
- Plain text is not a result. Exit 0 with no structured terminal record is
  `orphaned` and `result_extraction_failed`, with empty stored content. A
  non-zero exit is `failed` and `native_execution_failed`; unstructured stdout
  is not stored.
- Legacy Hermes plain-text launches through this generic adapter cannot prove an
  answer. Use the reviewed `hermes` adapter and `chat --format stream-json`
  with a managed stdin query instead.

### Hermes

The native adapter uses JSONL from `hermes chat --format stream-json
--query-file -`. Stdin reaches EOF after one UTF-8 query. Only terminal
`result.text` with explicit zero `exit_code`, no error, and process exit 0
becomes a stored answer. Deltas, tool results, stderr and incomplete output
never count. The real gateway failure fixture pins the observed event shape;
success records are synthesized from the inspected installed emitter contract.
The exact configured model is passed through; `--reasoning` is optional, and
`--yolo` requires the coding grant and still reports constrained permissions.
Read-only access and explicit service speed fail closed. Native continuation
strips creation overrides and passes `--resume` only with transport/query flags.
It is degraded because provider-backed continuation is not verified on the audit
host. Interrupt steering is unavailable. See the [approval audit](unattended-approvals.md)
for evidence and limitations.

## Adapter manifests

Each adapter publishes a machine-readable manifest containing:

- adapter version and schema version;
- executable discovery rules;
- compatible backend version ranges;
- capabilities;
- structured-output requirements;
- read-only probe commands and whether they update caches;
- known failure classifications;
- sensitivity of source references and artifacts.

The draft machine contract is
[`schemas/adapter-manifest.schema.json`](../schemas/adapter-manifest.schema.json).
Manifests include their semantics/schema versions and a compatibility policy;
they do not use a single unqualified boolean `capabilities` list.

`agentctl doctor` validates every detected installed adapter/backend pair by
default and answers whether each can launch, be observed, and return a result.
`--adapter <name>` narrows the check; `--static` reports
manifest/configuration evidence without live probes. Version skew is a
first-class warning rather than an unstructured runtime surprise.

`agentctl capabilities <name>` returns a concise live viability projection by
default. `--full` exposes the static manifest and `--static` suppresses probing;
`--require launch,result_content` makes readiness for a specific operation
machine-checkable. A live probe is read-only and its freshness is reported in
the result.

## Testing

Every adapter requires fixture tests for:

- session ID discovery;
- successful and failed terminal results;
- malformed/truncated output;
- process crash and orphan detection;
- reconnect/poll fallback;
- cancellation;
- event deduplication across reconnect;
- source reset, out-of-order, and duplicate event handling;
- capability downgrade and stale probe invalidation;
- context-injection failure before child launch;
- promotion crash recovery and authority-key lookup;
- secret redaction;
- unsupported-version behavior.

Live smoke tests are optional and separately gated because they may consume
provider resources or mutate session caches.

### Codex Cloud and Cursor Cloud

Name the cloud harness in `selector.harness`, or choose a configured
`selector.pool` that contains it. Both stay out of local workspace
ownership. Cloud access and model availability are resolved by the
provider. Structured Multica delegation remains unavailable.

| Harness | Native authority | How to collect |
| --- | --- | --- |
| `codex-cloud` | `codex exec --cloud --env ID --skip-git-repo-check --json -m MODEL -` with the prompt on stdin (Codex 0.175 or later) | `--wait` returns the cloud thread ID and the turn's final answer after the cloud turn ends; prefer `--detach` then `agentctl await <id> --content` for long turns. Send a follow-up turn with `agentctl continue`, which runs `codex exec resume --cloud --skip-git-repo-check --json ID -` with the same account's launcher. Open the thread with `codex resume --cloud ID`. |
| `claude-cloud` | `claude --settings '{"remote":{"defaultEnvironmentId":"env_..."}}' --model MODEL --cloud PROMPT` in a pseudo-terminal, from a checkout with a GitHub origin | The launch returns a `cloud_receipt` (`session_id`, `session_url`, `collection: "async_cloud_session"`) once the session exists; the remote work continues. Watch its pushes with `agentctl await <id> --watch-remote --until done`, send a follow-up turn with `agentctl continue`, which runs `claude -p --cloud SESSION --output-format json PROMPT` without a terminal, and teleport the branch with `<launcher> --teleport SESSION`. See [Claude Cloud](#claude-cloud). |
| `antigravity-cloud` | `agy --remote-agent --model SLUG [--project NAME_OR_ID] -i PROMPT` in a pseudo-terminal, from a checkout with a GitHub origin | Submission receipt once the cloud microVM starts. Watch pushes with `agentctl await <id> --watch-remote`. See [Antigravity Cloud](#antigravity-cloud). |
| `cursor-cloud` | The Cursor Cloud Agents API (`https://api.cursor.com/v1`), called by agentctl's own helper: `<launcher> --agentctl-cursor-cloud launch --repo https://github.com/OWNER/REPO --ref BRANCH --model MODEL -` with the prompt on stdin | `--wait` returns the `cloud_receipt` (agent, run, branch, PR) and the run's final reply after the run ends; prefer `--detach` then `agentctl await <id> --content`. Watch the run with `agentctl await <id> --watch-remote`, send a follow-up run with `agentctl continue`, cancel the remote run with `agentctl cancel`. See [Cursor Cloud](#cursor-cloud). |

Codex 0.175 removed `codex cloud exec`, `status`, `diff` and `apply`.
`codex exec --cloud` starts a thread in a saved environment and streams
JSONL until the cloud turn ends. A saved environment ID has the form
`<owner>~asenvcfg_<hex>`. The legacy `ccarenv_` IDs that a running cloud
task prints are runtime IDs, and `thread/start` rejects them with gRPC
code 3 (`INVALID_ARGUMENT`). The saved environment pins its repository
and ref. `codex exec --cloud` has no `--branch` and refuses reasoning-effort
and speed overrides. Omit `selector.settings.effort`, `selector.settings.speed`
and `selector.settings.branch`. A branch override fails with
`delegate_cloud_branch_unavailable`. A `ccarenv_` ID fails at launch with `cloud_runtime_environment`; a stored one still loads, so `config set-profile --replace` can fix it.

Codex Cloud mounts `.git` read-only. The default first-turn footer discourages
relying on `git push` or `gh pr create` and requests a concise summary, test
results and any patch guidance in the final assistant message. Read it with
`agentctl result <id> --content` or `--wait --content`. Set
`selector.settings.handoff_contract` to `none` for unchanged prompt bytes.
`--plan` shows `handoff_contract` and, for `default`, the exact `handoff_footer`.
New default launches record `progress_reminder: true` in the frozen cloud
target and SSH launch receipt. Replayed default plans without that flag use
the earlier footer without the three-minute reminder.
Follow-ups never append this footer.

Codex Cloud plans show prompt-free argv, launch environment and the
resolved `cloud` target (`repo`, `environment_id`, `environment_key`,
and the pool `account`). A plan runs no provider CLI. With `--detach`, use
`agentctl await <id>` or `agentctl status <id>` for the local launcher's
`cloud_receipt`, which repeats the resolved environment, repository and
account. The adapter keeps the JSONL lifecycle lines (`thread.started`,
`turn.*`, `error`) and the text of the last `agent_message` of the last
turn, cut to 1 MiB; it drains everything else. A long turn's command
output never reaches the journal or the output limit. Item lines longer
than 4 MiB are drained without retaining their payload. A lifecycle record
over 64 KiB, exhausted lifecycle storage or an unclassified oversized line
yields `cloud_lifecycle_dropped`. The launcher keeps a verified thread UUID
for inspection, but lost evidence cannot authorize native resume. The answer
requires a completion after the last turn start and the last message.

`agentctl continue <id>` resumes a completed Codex Cloud turn on the same
thread with `codex exec resume --cloud --skip-git-repo-check --json
THREAD -`. It reuses the frozen launcher, so a pooled turn stays on its
account, and omits `--env` and `-m`, which Codex 0.176 and later refuse
on resume because the thread keeps its environment and model. After a
verified `stream_disconnected` or `cloud_turn_incomplete` with a cloud thread
UUID, inspect the remote thread and wait for any active turn to finish before
explicitly continuing with a new key. Without a verified thread receipt,
that execution cannot be continued even after the turn finishes. A resume that reports `cloud_turn_active`
before a receipt is retryable from the prior execution with another new key
once remote work ends. Neither error triggers an automatic retry. Authentication failures, explicit turn failures and
cancellations remain ineligible. Live steering is unavailable.
A completed local execution
means the launcher reported `turn.completed` and exited successfully.
A failed, cancelled or interrupted launch still records the cloud
thread ID when `thread.started` arrived. The thread can hold work, so
open it before using a new request key. Replaying the original key
recovers the journaled launch.


### Claude Cloud

`claude-cloud` submits a Claude Code cloud session from the local checkout
and returns once the session exists. `claude --cloud` clones the
checkout's GitHub `origin`, so delegation refuses a working directory
without one (`delegate_cloud_repository_unavailable`) and a
`selector.settings.repo` that names another repository
(`delegate_cloud_repo_mismatch`; a bare name matches the repository part).
The session pushes its own `claude/...` branch, so
`selector.settings.branch` is refused (`delegate_cloud_branch_unavailable`).

Environment IDs are Anthropic-hosted `env_<id>` values matching
`^env_[A-Za-z0-9]{8,64}$`, saved per account and per repository in
`environments` maps exactly as for `codex-cloud` (see
[configuration](configuration.md#cloud-delegation-settings)). A self-hosted
`ccpool_` ID fails with `cloud_self_hosted_environment` and a `ccarenv_`
runtime ID with `cloud_runtime_environment`; config validation refuses
both. The environment reaches the CLI through
`--settings '{"remote":{"defaultEnvironmentId":"env_..."}}'`, so the
profile's own settings are never edited. Pool candidates are filtered by
repository before capacity picks an account, as for `codex-cloud`.

The first turn runs the interactive launcher in a pseudo-terminal (macOS
or Linux, standard library and `golang.org/x/sys/unix` only; other
platforms report the launch capability unavailable). agentctl answers the
folder-trust prompt once with Down then Enter, strips ANSI escape
sequences, and waits up to 90 seconds (or the launch deadline, if sooner)
for `Created cloud session` followed by a
`View: https://claude.ai/code/session_...` line. Session IDs already in
the launch prompt are ignored to exclude echoed receipts. It then closes the terminal;
the remote session keeps running. The launcher's own exit status after the
hang-up does not decide the outcome. Failures are typed:
`claude_cloud_auth_required` (no stored claude.ai login for the account;
see [Cloud login readiness](#cloud-login-readiness)),
`claude_cloud_env_invalid`, `claude_cloud_pty_timeout` and
`cloud_receipt_missing`. Terminal text is never stored: it can echo the
prompt.

The execution's `completed` state proves submission only. Both `delegate --wait`
and `continue --wait` can return quickly with exit 0 and the non-fatal
`claude_cloud_async_submission` warning. Run
`agentctl await <id> --watch-remote --until done` to check remote progress.
The receipt
says so with `collection: "async_cloud_session"`, and carries the
environment, repository, account, `run_tag` and the launch-time `watch`
baseline. `result --content` and `delegate --content` are unavailable
(`delegate_cloud_content_unavailable`).

Before the PTY starts, agentctl snapshots the target profile's
`settings.json`: `$CLAUDE_CONFIG_DIR/settings.json` from the child
environment, else `$HOME/.claude-<N>/settings.json` for a launcher named
`claude-<N>` or `claude-<N>-cloud`, else `$HOME/.claude/settings.json`.
The interactive launcher can rewrite `permissions.defaultMode` (for
example from `bypassPermissions` to `auto`); after the launcher exits,
changed bytes are restored atomically (temporary file, original mode,
rename). An unchanged or missing file is never written. The account's
launcher, not agentctl, owns sign-in: agentctl stores no credentials.

#### Handoff contract

By default the initial prompt gets a short footer before launch, shown in
`--plan` as `handoff_footer` with `handoff_contract` and `run_tag`. It
asks the session to push only to its assigned `claude/...` branch (never
`feat/...`, never relying on `gh pr create`), to push a WIP commit within
3-5 minutes with the trailers `Agentctl-Run: <run_tag>` and
`Agentctl-Status: wip`, and to finish (or stop when blocked) with a commit
whose message holds a summary and test results and the trailers
`Agentctl-Run: <run_tag>` and `Agentctl-Status: done` or `blocked`. The
`run_tag` is the first 8 hex characters of
`sha256("claude-cloud:" + profile + ":" + request_key)`, so a plan and its
launch agree. `selector.settings.handoff_contract: "none"` launches the
prompt as given. Only Claude Cloud and Codex Cloud accept this setting.
Other harnesses return `delegate_handoff_contract_unavailable`. Follow-up turns
get no footer.

Instead, `continue` appends a one-line reminder to push to the assigned
`claude/...` branch and end the final commit with the original
`Agentctl-Run: <run_tag>` and `Agentctl-Status: done` or `blocked`.
A new turn's `--plan` shows the exact text in `native.handoff_reminder`.
The reminder is omitted if the caller opted out or the session has no run tag.
If the reminder puts the prompt over 8 MiB, `continue_cloud_prompt_too_large`
(exit 2) leaves the same request key available for a shorter prompt.

#### Watching pushes

At launch agentctl runs one bounded (5 second) `git ls-remote origin
'refs/heads/claude/*'` and stores the tips as `watch.baseline_refs`
(`baseline_status: "unavailable"` when the origin is offline). The launch
never waits longer for it. Each live follow-up attempts a fresh snapshot
so the watcher can exclude the previous turn’s final push.

`agentctl await <id> --watch-remote [--cwd <path>] [--poll-interval 30s]
[--first-push-timeout 10m] [--stall-timeout 20m] [--until
first-push|update|done]` waits for the launch receipt, then polls `git
ls-remote` from the execution's recorded working directory. If the worktree
is gone, use `--cwd <path>` to watch from another checkout of the same
repository. A missing or inaccessible directory fails before polling with
`watch_remote_cwd_missing` (exit 8). A missing or mismatched GitHub
`origin` fails with `watch_remote_repo_mismatch` (exit 2). The override
applies only to the watch and leaves the execution's directory unchanged.

For a new or moved `claude/*` tip the watcher reads the last 50 commit
messages in a throwaway bare repository (`git init --bare` in a temporary directory, a shallow
`git fetch` of that tip, `git log`), which is deleted afterwards: the
caller's checkout, branches, `HEAD` and `FETCH_HEAD` are never written.

A branch is this session's when its recent history carries
`Agentctl-Run: <run_tag>` (`correlation: "agentctl_run_trailer"`), so
concurrent sessions on one repository stay apart. Only with a captured
baseline, and only when exactly one `claude/*` branch is new or moved and
no commit on it carries any `Agentctl-Run` trailer, does the watch infer
it (`correlation: "inferred_single_branch"`). The result reports
`watch_state` (`first_push`, `commit_update`, `done`, `blocked`), the
`branch`, `commit_sha`, `commit_subject`, the tip's `agentctl_status`, and
up to 20 `events` ([schema](../schemas/await-watch-remote-result.schema.json)).
`--until first-push` returns at the first matched push, `update` at the
first tip that differs from the one present when the watch started, and
`done` (default) at `Agentctl-Status: done` or `blocked`. No matched push
within `--first-push-timeout`, or no new commit within `--stall-timeout`,
returns a `timeout` error with `diagnostic_code:
"cloud_watch_stall_timeout"`, the watch in `error.details.watch`, and next
actions to send a follow-up turn. Both deadlines bound the poll interval
and in-flight Git commands. Results arriving at or after the deadline are ignored.

Next actions after a launch are, in order: `agentctl await <id>
--watch-remote`, `agentctl continue <id> --request-key <key>
--prompt-file <path>`, and `<launcher> --teleport <session_id>` (needs a
clean local checkout). `agentctl continue` reuses the frozen launcher,
so a pooled session stays on its account, and records the follow-up as a
new execution in the same lineage with its own receipt. Steering is
unavailable: no route to interrupt a running remote turn is verified.

### Antigravity Cloud

`antigravity-cloud` submits an Antigravity Remote Agent from a local checkout
with the unmodified `agy` CLI (verified against `agy` 1.6.4). Like
`claude-cloud`, a completed execution is a submission receipt
(`collection: "async_cloud_session"`), never the remote job's outcome.

```text
agy --remote-agent --model SLUG [--project NAME_OR_ID] --log-file TMP -i PROMPT
```

- `--print` and `-p` are never passed; `agy --remote-agent` rejects them.
  `agy` is found on `PATH`, else at `~/.local/bin/agy`.
- `selector.settings.effort` composes `SLUG-<effort>`. A slug that already ends
  in an effort, and any orchestrator slug, is passed verbatim, so the requested
  effort then has no effect. `ultra`, `speed`, `branch` and `read_only` access
  are refused.
- The command runs in a 30x120 pseudo-terminal (macOS and Linux) with
  `TERM=xterm-256color`. agentctl answers the folder-trust prompt once with
  Enter. It never answers sign-in or first-run screens. Terms of Service and
  Data Use are yours to accept.
- The receipt comes from three lines in the private `--log-file`: the cloud
  project, the created conversation and `cloudproxy: starting on ACE uVM`.
  Two seconds after the last one, agentctl closes the terminal and ends the
  local process group. The microVM keeps running.

| Failure | Meaning and recovery |
| --- | --- |
| `antigravity_cloud_auth_required` | Not signed in: run `agy login` on this host. |
| `antigravity_cloud_onboarding_required` | Complete `agy`'s interactive first-run onboarding on this host. |
| `antigravity_cloud_quota_exhausted` | Remote agent daily environment allowance is exhausted (`resource_exhausted`); wait for the quota reset before retrying with a new request key. |
| `antigravity_cloud_pty_timeout` | No microVM was reported within 90 seconds. |
| `cloud_receipt_missing` | `agy` exited without reporting a microVM. |

The prompt, handoff footer included, is one argument of at most 100 KiB; a larger
one is refused before planning (`delegate_cloud_prompt_too_large`).

A `--timeout` that ends first reports the ordinary `timeout` error without this
recovery text; check for a remote agent in that case too.

A launch is never retried automatically. After a timeout or a missing receipt,
check for a running remote agent before you use a new request key. The log is
removed after a successful parse and kept on failure as
`agentctl-antigravity-cloud-*.log` in the temporary directory; it can contain
task text. There is no login preflight: `agy` has no status command.

The receipt records `uvm_id`, `cloud_project_id`, `cloud_project_name` and
`client_conversation_id` (also `session_id`). The conversation UUID is generated
by the local client. It does not retrieve results; they arrive through Git
pushes and pull requests. agentctl reads no Antigravity database. `continue`,
`steer`, `--content` and a session URL are unavailable.

Unless `handoff_contract` is `none`, the prompt gets a footer that asks for a
branch named `antigravity/agentctl-<run_tag>`, an early WIP push and a final
push with `Agentctl-Run` and `Agentctl-Status` trailers. `run_tag` is
`sha256("antigravity-cloud:" + profile + ":" + request_key)[:8]`.
`agentctl await <id> --watch-remote` watches `refs/heads/antigravity/*` with
the same correlation and stall rules as [Claude Cloud](#claude-cloud). With
`handoff_contract: none`, pushes outside `antigravity/` are not seen.

### Cursor Cloud

`cursor-agent` has no flag that submits a cloud agent, so the native
authority is the Cursor Cloud Agents API (v1, public beta), and the native
process is agentctl itself in a hidden helper mode
(`--agentctl-cursor-cloud`). Every API call uses
`Authorization: Bearer $CURSOR_API_KEY`.

**Target.** The repository is the GitHub `origin` of `--cwd` (read without
starting Git, including linked worktrees); `selector.settings.repo` must name
it (`delegate_cloud_repo_mismatch` otherwise). The agent starts from
`selector.settings.branch`, else the checked-out branch, which must already
be pushed. Outside a GitHub checkout delegation refuses with
`delegate_cloud_repository_unavailable`. The agent pushes its own
`cursor/...` branch. `selector.settings.effort`, `speed`, `environment` and
`handoff_contract` are refused; parameters go in the model ID instead
(`grok-4.7[effort=high]` becomes `model.params`).

**Key.** A pool candidate's or the adapter's `executable` is the account
launcher. agentctl runs `<launcher> --agentctl-cursor-cloud ...` with
`CURSOR_ACCOUNT_REAL` set to its own binary; the hostctl `cursor-<acct>`
launcher exports the account's key from its own secret
(`cursor-<acct>-api-key`) and execs that binary, and exits 78 when the key
is missing. The option-shaped first argument makes any launcher that execs
`cursor-agent` instead fail with "unknown option" rather than start a local
agent. Without an `executable`, agentctl runs the helper directly with
`CURSOR_API_KEY` from its own environment. agentctl never reads a key file,
never puts the key in argv, output or the journal, and redacts it from API
error text.

**Launch and receipt.** The helper creates the agent with a random,
client-chosen `agentId` (`bc-<uuid>`), retrying a transport failure, 5xx or
rate limit up to four times with the same ID: a repeat returns
`409 agent_id_conflict` and the helper adopts the agent it created, so a
retry never makes a second agent. A `2xx` whose body is empty or not the
documented JSON counts as accepted-but-unknown: the helper reads the agent
back by its chosen ID, and if it cannot, the failure message names that ID.
The receipt is fresh only when the response names that ID and a run. The agent ID is journaled as the native
session as soon as the agent exists, so `status` and `await --watch-remote`
see it while the run works. The helper then reads the run every 10 seconds
until it is `FINISHED`, `ERROR`, `CANCELLED` or `EXPIRED`, tolerating
unreadable status for up to 10 minutes
(`cursor_cloud_status_unavailable`). It prints `codex exec --json`-shaped
lifecycle lines and the run's `result` as the final `agent_message`; the
adapter keeps those lines and the answer only. A completed execution's
`cloud_receipt` holds `session_id`, `session_url`, `run_id`, `run_status`,
`branch` and `pr_url` with the pool `account` and `repo`. The run's final
reply is `result --content` and `--wait --content`.

**Failures** are typed in the execution's `diagnostic_code`:

| Code | Cause |
| --- | --- |
| `cursor_cloud_auth_required` | Missing, invalid or revoked key (401, or the launcher's exit 78) |
| `cursor_cloud_repo_not_connected` | `repository_access`, `integration_not_connected`: Cursor's GitHub integration cannot reach the repository |
| `cursor_cloud_quota_exhausted` | `usage_limit_exceeded` |
| `cursor_cloud_rate_limited` | `rate_limit_exceeded` after retries |
| `cursor_cloud_access_unavailable` | `plan_required`, `feature_unavailable` and other account refusals |
| `cursor_cloud_model_invalid` | `invalid_model` |
| `cursor_cloud_run_failed` | The run ended `ERROR` or `EXPIRED` |
| `cursor_cloud_run_cancelled` | The run ended `CANCELLED` |
| `cursor_cloud_agent_busy` | A follow-up while a run is still active |
| `cursor_cloud_follow_up_uncertain` | A follow-up failed ambiguously and no new run was confirmed |

A failed run keeps its receipt, so the agent can be opened or continued:
the API accepts a follow-up run on an agent whose run ended `ERROR`,
`EXPIRED` or `CANCELLED`.

**Continue, cancel, steer.** `agentctl continue <id>` runs
`<launcher> --agentctl-cursor-cloud follow-up --agent <agent> -` with the
frozen launcher, so a pooled agent stays on its account. A follow-up is not
idempotent: after an ambiguous failure the helper reads the agent's latest
run instead of resending. `agentctl cancel <id>` (or an interrupted
`--wait`) stops the helper, which cancels the active run within 3 seconds
and records `remote_cancel` (`requested`, `already_ended` or `failed`) in
the cancelled execution's `cloud_receipt` and the interrupted `--wait`
error. When Cursor did not confirm the cancel, `agentctl cancel` adds the
warning `cursor_cloud_cancel_unconfirmed`: the run may still be working.
A cancel that lands during a follow-up POST reads the new run back within
1.5 seconds and cancels it.
Steering is unavailable: the API's steer delivery is not mapped.

**Watching.** `agentctl await <id> --watch-remote` waits for the agent ID,
then reads the agent's run through the execution's own launcher
(`--agentctl-cursor-cloud snapshot`), with no Git access. It reports
`done` when the run is `FINISHED`, `blocked` on `ERROR`, `CANCELLED` or
`EXPIRED`, `first_push` when the agent's branch first appears and
`commit_update` when its branch or PR changes, with `run_id`,
`run_status`, `agent_status`, `branch` and `pr_url`
(`correlation: "cursor_agent_api"`, `baseline_status: "not_applicable"`).
An active run is progress: `--stall-timeout` trips only when no snapshot
succeeds for that long, `--first-push-timeout` applies only to `--until
first-push`, and `--cwd` is ignored. A run-status change alone is not a
`commit_update`. While a turn runs with no `run_id` in its receipt, a
continuation's agent can still point at the previous, ended run, so a
terminal status counts only once the journal names this turn's run. A turn
that ended without recording a run of its own (a refused follow-up, say)
has nothing to watch and fails with `cursor_cloud_run_unrecorded`. An auth refusal returns the `cursor_cloud_auth_required` key
guidance.

### Cloud login readiness

`claude-cloud` needs a stored claude.ai login in the launcher's config
directory, `codex-cloud` a ChatGPT login in its Codex home, and
`cursor-cloud` a Cursor user API key that its launcher exports. agentctl
never reads any credential store; it asks the launcher itself, with no
stdin, a 5 second bound and 64 KiB of output kept per stream:

| Harness | Probe | Signed in when |
| --- | --- | --- |
| `claude-cloud` | `<launcher> auth status --json`; only `loggedIn`, `authMethod`, `storedClaudeAiLogin` and `loginExpiresAt` are read | `loggedIn` is true and `authMethod` is `claude.ai` or `storedClaudeAiLogin` is true. `authMethod: "oauth_token"` (a `CLAUDE_CODE_OAUTH_TOKEN` launcher) is refused: `claude --cloud` needs the stored login. A `loginExpiresAt` at or before now is `expired`; within 7 days, `expiring_soon`. Exit 78 without JSON is `logged_out`. |
| `codex-cloud` | `<launcher> login status` (stdout and stderr) | Exit 0 naming ChatGPT. An API-key login is `wrong_auth_method_api_key`; exit 78, `Not logged in` or another sign-in phrase is `logged_out`. |
| `cursor-cloud` | `<launcher> --agentctl-cursor-cloud auth-status`: `GET /v1/me` with the key the launcher exports; only fixed words are printed (no e-mail or user ID) | The API accepts the key (`auth_method` `api_key_user` or `api_key_service_account`). A 401 is `invalid_api_key`; no key, or the launcher's exit 78, is `missing_api_key`. |

Each check is `ok`, `expiring_soon`, `auth_required` or `unverified`
(`executable_not_found` or `probe_failed`: output a future CLI changed).
The result holds fixed words and an expiry time only: no token, e-mail or
organization ID reaches output or the journal.

**Launch preflight.** `delegate` and `continue` probe the chosen launcher
(`native.argv[0]`, after pool selection) just before a real launch;
`--plan` never does, so plans stay offline. `auth_required` refuses the
launch before anything is journaled or started, and never fails over to
another pool account: the command exits 7 (`authentication_required`)
with `diagnostic_code` `claude_cloud_auth_required` or
`codex_cloud_auth_required` and details `harness`, `account`,
`executable`, `auth_state`, `reason`, `auth_method`, `expires_at`,
`refresh_command`, `refresh_argv`, `guardrail` and `isolated_target`,
plus a next action running `refresh_argv` (side effect
`external_side_effect`, precondition "interactive sign-in by the account
owner"). `expiring_soon` launches with a `cloud_auth_expiring_soon`
warning and `unverified` with `cloud_auth_unverified`; a real auth failure
is still caught at runtime.

**Runtime.** A Codex Cloud `error` or `turn.failed` event with a sign-in
phrase (expired or revoked token, `refresh_token_reused`, `401
Unauthorized`, ...) fails with `codex_cloud_auth_required`, even before
`thread.started`. The same applies to `cloud_receipt_missing`, `cloud_turn_failed`
or `cloud_turn_incomplete` when stderr names a sign-in problem or the CLI exits 78. Claude Cloud's
PTY and follow-up failures do the same with `claude_cloud_auth_required`.
The result carries the same refresh fields, and local `delegate --wait` and
`continue --wait` attach them and the next action to the
`execution_failed` error (`failure.code` keeps the auth code; remote SSH
preflight auth errors wrap their next action in `ssh -t -- <destination>`,
while remote `--wait` preserves `failure.code` without local launcher argv).

**Refresh guidance** is scoped to the launcher's own account; agentctl
never runs it:

| Launcher | `refresh_command` | Updates |
| --- | --- | --- |
| `claude-<acct>-cloud` | `claude-<acct>-cloud auth login --claudeai` | the stored claude.ai login in `~/.claude-<acct>` only; `~/.claude` and the long-lived hostctl OAuth token (`claude-<acct>-oauth-token`) are untouched |
| `claude-<acct>` (a local launcher wired to `claude-cloud`) | `claude-<acct>-cloud auth login --claudeai` when that launcher exists, else `env -u CLAUDE_CODE_OAUTH_TOKEN -u ANTHROPIC_API_KEY -u ANTHROPIC_AUTH_TOKEN CLAUDE_CONFIG_DIR=~/.claude-<acct> claude auth login --claudeai` | `~/.claude-<acct>`; the guardrail says to point `claude-cloud` at `claude-<acct>-cloud`, because `claude-<acct>` injects `CLAUDE_CODE_OAUTH_TOKEN`, which `claude --cloud` refuses |
| `claude` or a custom launcher | `<launcher> auth login --claudeai` | the active `CLAUDE_CONFIG_DIR` (`~/.claude` when unset) |
| `codex-<acct>` | `codex-<acct>-login` when it sits next to the launcher (or on `PATH` for a bare name), else `codex-<acct> login --device-auth` with `CODEX_HOME=~/.codex-<acct>` | `~/.codex-<acct>/auth.json` on this host only |
| `codex` or a custom launcher | `<launcher> login --device-auth` | `~/.codex/auth.json` (or `$CODEX_HOME`) on this host only |
| `cursor-<acct>` | `hostctl secrets set --ref cursor-<acct>-api-key --overwrite --attended`, with a new user API key created in the Cursor dashboard by that account | the launcher's key only; other accounts and the default `cursor-agent` login are untouched |
| none (agentctl itself) | `export CURSOR_API_KEY=<new key>` (no `refresh_argv`) | agentctl's own environment |

Every `guardrail` names what not to run instead: bare `claude auth login`
(overwrites `~/.claude`), `claude-<acct>-login` or `claude setup-token`
(they rotate the long-lived local OAuth token, not the cloud login), and
bare `codex login` (overwrites `~/.codex/auth.json`). Never copy
`auth.json` across Codex homes or hosts: copies share one refresh token
and revoke each other. Cursor guardrails forbid `cursor-agent login` (it
changes the default account's login, not the key) and putting a key in
config, request JSON, argv or a prompt.

**Doctor.** Plain `config doctor` starts no cloud probe. `config doctor
--live` adds `cloud_auth`
([schema](../schemas/cloud-auth-report.schema.json)): one entry per
standalone `claude-cloud`/`codex-cloud`/`cursor-cloud` adapter (configured in `adapters`
or named by `agent_preferences`) and per cloud pool candidate, with
`scope`, `pool`, `account`, `executable`, `status`, `reason`,
`auth_method`, `expires_at` and the refresh fields; each distinct
launcher is probed once. `status` is `ok` when every entry is `ok`.
It is `unavailable` when a cloud-only pool's candidates are all
`auth_required` (mixed pools that also have non-cloud candidates stay
`degraded`), or a standalone cloud adapter is `auth_required` and no
pool of its harness has an `ok` or `expiring_soon` candidate; the command
then exits 6 (`dependency_unavailable`, `diagnostic_code:
"cloud_auth_unavailable"`) with the report at `error.details.report` and
one refresh next action per signed-out launcher. Otherwise any other
entry makes it `degraded`: exit 0 with `cloud_auth_account_required`,
`cloud_auth_expiring_soon` or `cloud_auth_unverified` warnings carrying
each account's `refresh_command` and `guardrail`. Text output adds
`config.cloud_auth` and one `config.cloud_auth_check` line per entry.

## Subscription token accounting

Codex sums the numeric usage in `turn.completed` and `turn.failed` events,
including turns followed by a failed rollout check or a nonzero process exit.
Input subtracts cached input with a floor of zero. Cached input, cache writes,
output and reasoning output have separate counters. The adapter reads the last
rate limits in the bounded tail of the thread rollout for `usage_window`.
Missing or unreadable usage data leaves the run outcome unchanged. Cumulative
thread totals are excluded because a resumed thread can span executions.

Claude Code takes the last stream JSON `result` as the run total. Input and
output come directly from the result. Cache reads and cache creation populate
the respective cache counters. Usage metadata contains only counters.

Subscription runs have $0 marginal cost and are counted in tokens only.
