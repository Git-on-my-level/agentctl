# Steering

`agentctl steer` sends a new instruction to a native execution that is already
running. It exists for a parent agent that needs to redirect a child mid-task
without cancelling it and losing its context.

Steering does not add an authority. The native CLI still owns the session and
its conversation semantics; agentctl only carries a message to it through a
route that the native CLI itself provides.

```bash
agentctl steer exec-... --prompt-file steer.md --plan
agentctl steer exec-... --prompt-file steer.md
agentctl steer exec-... --prompt-file steer.md --allow-interrupt
```

## Ownership and the control channel

A native child belongs to the foreground `run` or `delegate` process that
launched it. `agentctl steer` is a separate invocation, so the two meet in an
owner-only spool directory beside the journal:

```text
<journal directory>/steer/<execution-id>/<time>-<request>.json
```

- The owner creates the directory when the launch negotiated a steering route
  and removes it when it returns. Its existence is the signal that requests
  will be serviced. No daemon or socket is involved.
- A request is written to a temporary name and renamed into place. The owner
  claims it by renaming it again, so claiming and withdrawal are exclusive:
  a caller that gives up either removes its unclaimed request, and knows
  nothing was delivered, or finds it already claimed.
- The owner applies requests in arrival order from its observation loop, so a
  delivery never races its own reads of the native session.
- The owner journals `progress` events per request with `source_state`
  `steer_delivered` or `steer_rejected`, preceded on a live route by
  `steer_queued`. The caller waits for the delivery or rejection.

The request file is the only place the message exists at rest. It is
owner-only, lives for the time between the two processes' polls, and is
deleted once applied or withdrawn. The journal, events, and callbacks carry
the message digest and size only.

## Routes

The route is negotiated from the exact invocation when the execution launches
and stored as the `steer` capability in its envelope. It is never inferred
from an adapter name.

| Delivery | Capability status | What happens |
| --- | --- | --- |
| `live_input` | `supported` | The native CLI was launched in a streaming-input mode and agentctl holds its stdin open. The message is written to that stream. The agent takes it at its next turn boundary: between tool calls when it is using tools, otherwise after its current reply. It is `delivered` once the native CLI acknowledges it. |
| `interrupt_resume` | `degraded` | The native CLI is one-shot. agentctl stops the process and relaunches the same native session with the message. The in-flight turn is discarded. |

`degraded` follows the usual rule: it is used only when the caller permits the
weaker semantics, here with `--allow-interrupt`.

With `live_input` an execution can span several native turns. A native
terminal record ends the execution only when no message is still queued;
otherwise it is journaled as `turn_completed` and the answer to the queued
message becomes the final result. Each message the native CLI takes is
journaled as `input_acknowledged`.

A write to the native input is not delivery. A native CLI reads its input only
at a turn boundary, and it can exit or fail before it gets there. The owner
therefore records a live request in two steps:

1. `steer_queued` when the message is handed to the native input stream, with
   its `input_sequence` in that stream (the launch prompt is 1).
2. `steer_delivered` when the native CLI acknowledges that sequence, or
   `steer_rejected` with `steer_unacknowledged` when the execution ends first.

If the native CLI exits after finishing a turn without taking the queued
message, that turn's answer is still the execution's result.

The write itself never blocks the owner. A full native stdin pipe would
otherwise stall event recording, lease renewal, timeouts, and cancellation for
as long as the turn lasts, so a writer hands messages to the pipe in order.
At most 16 unwritten messages are held; a request beyond that stays in the
spool and is retried or withdrawn.

`interrupt_resume` keeps the session but not necessarily the interrupted turn.
In a test where the agent read a file and was then steered, Claude Code still
knew the file's contents once that tool call had completed, while Codex kept
only the conversation up to the launch prompt. Files already written stay on
disk either way. Restate anything the agent must keep in the steering message.

With `interrupt_resume` the request waits until the native CLI has reported
its session id, because interrupting earlier would leave nothing exact to
resume. If the resume launch itself fails, the execution fails with
`steer_resume_failed`; it is not relaunched from scratch. An execution can be
steered more than once, and a follow-up turn started with `continue` can be
steered like any other execution on its route.

### What each adapter supports

Verified against the installed CLIs on 2026-10-01, except where dated below.

| Adapter | Route | Evidence |
| --- | --- | --- |
| Antigravity 1.5.25 | `live_input` with `--prompt-delivery stream` and `--input-format stream-json --output-format stream-json` | On 2026-12-05, a second prompt queued at the first `user_input` acknowledgement produced a second result in the same conversation. |
| Claude Code 2.1.286 | `live_input` with `--prompt-delivery stream` and `--input-format stream-json --output-format stream-json --replay-user-messages`; `interrupt_resume` for a one-shot argv | Live message queued mid-turn and injected between tool calls. `--resume <id>` after an interrupt kept the earlier context. |
| Codex 0.159.0 | `interrupt_resume` through `codex exec resume <thread>` | The resumed thread kept the earlier context. `--sandbox` is carried as `-c sandbox_mode=...` because `resume` has no such flag. An argv with a flag `resume` does not accept is not steerable. |
| Codex Cloud (`codex-cloud`) | none; completed turns and explicit recovery of verified `cloud_turn_incomplete` or `stream_disconnected` receipts through `codex exec resume --cloud --skip-git-repo-check --json <thread> -` | `exec --cloud` blocks until the cloud turn ends, and interrupting the local client is not verified to stop or keep the remote turn. On 2026-12-11, Codex 0.177.1 read the prompt from stdin for both `exec --cloud ... -` and `exec resume --cloud <thread> -`; `--env` and `-m` are omitted on resume, where the thread keeps its environment and model. A live follow-up cloud turn is not exercised by the test suite. |
| Claude Cloud (`claude-cloud`) | none; follow-up turns through `claude -p --cloud <session_id> --output-format json <prompt>` | `claude --cloud` submits an asynchronous session and exits; no route to interrupt a running remote turn is verified. Claude Code 2.1.345 help documents `--cloud [description\|session_id\|url]` (create, or attach by session ID) and `--teleport [session]`. The follow-up shape and its `{ok, session_id, url}` JSON come from the 2026-12-11 m5-mbp investigation; the test suite exercises it only against a fake CLI. |
| Cursor Cloud (`cursor-cloud`) | none; follow-up runs through `<launcher> --agentctl-cursor-cloud follow-up --agent <agent> -` after the run ends | The Cloud Agents API steer delivery is not mapped; `agentctl cancel` cancels the active run through the API |
| Cursor 2026.09.23 | none | `--resume <chat>` after an interrupt answers without the interrupted turn's prompt, so the task would be lost. `cursor-agent acp` behaves the same after `session/cancel` and is not mapped. |
| OMP 17.0.6 | none | A session interrupted during its first turn cannot be resumed. `--mode rpc` has a working `steer` command, and `omp acp` kept context across cancel and re-prompt; this adapter maps neither. |
| Devin ACP, Devin cloud ACP | none | Session loading after completed turns is implemented and verified live for both. Cancel plus reprompt steering has not been verified against real Devin; no steering route is advertised. |
| ZCode 0.17.0 | none | Exited coding turns can continue via `--resume <sessionId> --prompt`; interrupted-process steering remains unverified. Disposable read_only sessions cannot resume. |
| OpenCode 2.2.6 | none | Exited turns continue via `run --session <recorded-id>`. Read-only inspection of a disposable native-history copy on 2026-11-11 confirmed successful completion after two client transport failures and server recovery. Background turns can outlive clients, so interruption is not verified. |
| OpenCode 2.3.2 | none | Exited turns continue via `run --session <recorded-id>` after a sanitized export checks the recorded session. See [adapter evidence](adapters.md#opencode). |
| Generic process, Multica | none | No native steering route. Multica owns run input. |

`delegate` launches Claude Code in the streaming-input form, so delegated
Claude Code work is steerable without interruption. Expert `run` gets the same
route only when the caller passes those flags and `--prompt-delivery stream`.

A prompt that the caller embedded in native argv cannot be steered: agentctl
can only re-deliver a message through a channel it attached itself. Use
`--prompt-file` or `--prompt-stdin`.

Cloud follow-ups use the supplied prompt without the first-turn handoff footer.
For `codex-cloud` and `cursor-cloud`, prefer `--detach` then `agentctl await <id> --content` because
the launcher blocks until the cloud turn or run ends. For `claude-cloud`, both
`delegate --wait` and `continue --wait` can exit 0 as soon as submission succeeds.
The warning `claude_cloud_async_submission` and `collection=async_cloud_session`
identify that receipt. Watch the session's branch with
`agentctl await <id> --watch-remote --until done` and inspect the reported status.

A `continue` turn on `codex-cloud`, `claude-cloud` or `cursor-cloud` reruns the frozen
launcher, so it checks that launcher's cloud login first (never with
`--plan`): a signed-out account refuses the turn with exit 7 and its
launcher-scoped refresh command, without journaling it. See
[Cloud login readiness](adapters.md#cloud-login-readiness).

On `claude-cloud`, each follow-up refreshes the branch baseline and appends
a one-line reminder to push the original `Agentctl-Run` and a final
`Agentctl-Status: done` or `blocked` trailer. The original
`selector.settings.handoff_contract: "none"` disables this reminder.
Watch new pushes with `agentctl await <follow-up-id> --watch-remote --until done`.
If the launch worktree was removed, add `--cwd <path>` to watch from another
checkout with the same GitHub origin. This override applies only to `await`.

## Guarantees and failure semantics

- `delivered` is evidence from the native session, not from agentctl's own
  write: the session acknowledged the message (`live_input`) or was relaunched
  with it as its prompt (`interrupt_resume`). It is not proof that the agent
  acted on it.
- `queued` is a success result with a weaker meaning: the owner accepted the
  message for the native input stream and the session had not taken it when
  `--timeout` elapsed. It is not proof the bytes have reached the native CLI,
  and it cannot be withdrawn. If the write fails, the request is rejected as
  `steer_unacknowledged` when the execution ends. Its `steer_delivered` or `steer_rejected`
  event arrives later; a retry with the same `--idempotency-key` waits for it
  without writing the message again.
- A queued message the session never takes is rejected as
  `steer_unacknowledged` when the execution ends.
- If the execution is terminalized from outside the owner before it can record
  either outcome, the caller reports `execution_unknown` with
  `steer_outcome_unrecorded` rather than guessing.
- Terminal, Multica-authority, and route-less executions are rejected before
  anything is queued.
- A request the owner does not take before `--timeout` (default 60 seconds) is
  withdrawn and reported `timeout`, retryable, with nothing delivered.
- A request the owner took but never recorded is reported `execution_unknown`
  and is not retried.
- `--idempotency-key` with the same message returns the recorded outcome, even
  after the execution finished, instead of delivering twice. Concurrent retries
  of one keyed request are applied once by the owner. Without a key, each
  invocation is a new request.
- An execution that is still starting has no inbox yet; the request waits
  briefly for it instead of failing.
- A stale owner lease is reported `execution_unknown`; nothing is queued.
- Steering does not survive the owner. It has the same process-scoped
  lifetime as the native child.

`steer` result ([steer-result schema](../schemas/steer-result.schema.json)):

```json
{
  "id": "exec-...",
  "state": "running",
  "adapter": "claude-code",
  "replayed": false,
  "steer": {
    "status": "delivered",
    "delivery": "live_input",
    "input_sequence": 2,
    "request_id": "sha256:...",
    "event_id": "event-...",
    "message_bytes": 108,
    "message_sha256": "sha256:..."
  }
}
```

Rejections use the normal error envelope with a `diagnostic_code`:
`steer_interrupt_not_permitted`, `steer_inbox_missing`, `steer_expired`,
`steer_invalid_state`, `steer_capability_unavailable`, `steer_unacknowledged`,
`steer_outcome_unrecorded`, or `steer_resume_failed`.

## Not covered

- Stopping an execution. `agentctl cancel` has its own spool beside this one;
  see [architecture](architecture.md).
- A finished execution. Send the next instruction to its session with
  [`agentctl continue`](follow-up-turns.md), which is the more common need in
  practice and works on more harnesses, because a completed turn keeps its
  context where an interrupted one may not.
- An ACP client would give Devin and OMP a live route, because cancelling a
  turn and prompting again in the same ACP session kept their context. It does
  not help Cursor, which drops a cancelled turn over ACP too. It is a second
  adapter transport and is tracked in the roadmap.
