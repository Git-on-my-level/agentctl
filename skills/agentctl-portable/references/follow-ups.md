Load this before `continue`, `steer`, a parked network or capacity turn, or carry-forward. `agentctl help continue` and `agentctl help steer` win if they differ.

`agentctl help <topic>` wins if this file and help differ.

---

Native xAI Grok Build (harness `grok`) resumes a completed turn with its recorded
session ID. Use `continue` after completion. Live steering is unavailable.

To send review feedback or the next step to an agent that has finished, use a
follow-up turn instead of a new delegation. Only executions launched by
`delegate` (and their follow-up turns) have the recorded launch plan that
`continue` needs. Expert `run` executions are refused with
`continue_launch_plan_missing`. Read `agentctl help continue`:

```bash
agentctl continue <exec-id> --request-key <new-key> --prompt-file "$PWD/feedback.md" --plan
agentctl continue <exec-id> --request-key <new-key> --prompt-file "$PWD/feedback.md" --wait --content
```

The native CLI resumes its own session, so the agent keeps the conversation;
do not restate the whole task. Each turn is a new execution: retain its ID and
continue from the latest completed turn. It reuses the original delegate's
recipe, permissions, and working directory. Native mode also accepts verified
failed or parked delegated turns with a recorded session and a verified
failed-turn persistence route; a refusal names the reason. Do not hand-write a
native resume argv through expert `run` when `continue` is available, and never
look up a native session id yourself. Use one new request key per turn; a retry
with the same key and prompt recovers that turn, or launches it if the first
attempt was refused because another turn was running.

A Codex Cloud `stream_disconnected` failure can leave a remote turn running.
For `stream_disconnected` or `cloud_turn_incomplete` with a verified cloud
thread UUID, inspect the thread and wait for remote work to finish before
using `continue` with a new key on the same account. If a resume returns
`cloud_turn_active`, wait for that active turn to finish, then retry from
the prior execution with another new key. Reusing the failed attempt's key
returns its failure. Agentctl never automatically retries that turn.

Delegated Codex/ZCode/OpenCode network or explicit provider-capacity failures with a
recorded native checkpoint park as `attention`/`blocked`, with source state
`paused_network` or `paused_capacity`, after the child exits. `delegate --wait`
exits 10 with `retryable=true`; same-key replay returns the pause without
relaunching. Inspect events, reconcile already-applied tool effects, then plan
`continue` from the latest parked turn with a new key and recovery instruction.
A parked turn requires a new-key continuation. Missing checkpoints,
unknown errors, authentication and quota failures are not parked. Cancel can
close an idle parked execution locally. ZCode coding-session continuation is
verified only for CLI 0.17.0; its disposable read_only session storage cannot
resume. ZCode process-interruption steering remains unavailable. Carry-forward
still requires a completed turn with a verified stored answer. OpenCode recovery
uses only the recorded session and frozen recipe; both recorded and current
CLI versions must be 2.2.6 or 2.3.2. Before sending the prompt, actual continuation checks
existence through a bounded native `session export --sanitize` with both streams
discarded. Missing or unprovable sessions refuse; plans do not export history.
External deletion racing the check and launch remains outside agentctl's control.
Its background turn may finish
after client transport loss: inspect native history and return the prior final
answer if already complete; do not repeat completed work. `await` does not
reconnect to the background service. Process-interruption steering is unavailable.

Eligible OpenCode delegates automatically resume a structured HTTP 429 up to
three admitted times per lineage with growing jittered backoff of at most one hour, or send one follow-up
when a stopped turn has no final answer. The owner waits for the child to exit
and keeps the same native session and model. Use the original ID with
`delegate --wait`, `await`, `await-any`, `status` or `result`; JSON reports the ordered
`recovery_chain`, and `--content` returns the final answer. Pending recovery
shows up as waiting. New `continue` turns can use the same logical ID.
Same-key replay observes that chain. An eligible 429 parks with exit 10 when
the cap, backoff or deadline prevents another automatic retry. When the
provider retry time is known, wait until `rate_limit.next_retry_at` before
launching a native `continue`. Plans remain available while parked. An
automatic recovery claim gives the owner up to one minute to acquire a provider
slot and start the successor, bounded by the original deadline. Terminal
failures exit 11. Set `delegation.opencode_rate_limit_retry` or
`delegation.opencode_final_answer_followup` to false to turn off either path.

For a harness with no verified resume route, choose an explicit carry-forward
round. The same choice is available for resumable harnesses when a fresh session
is intended; there is no automatic fallback from native resume:

```bash
agentctl continue <exec-id> --mode carry_forward --request-key <new-key> --prompt-file "$PWD/feedback.md" --plan
agentctl continue <exec-id> --mode carry_forward --request-key <new-key> --prompt-file "$PWD/feedback.md" --wait --content
```

This relaunches the original frozen harness/model/settings/permissions/env/cwd
recipe with a prompt-only versioned JSON block containing the immediate prior
stored answer and the new instruction. `continuation.mode=carry_forward` and
`native_session_reused=false` distinguish it from native resume. It retains no
original task or conversation: include any additional necessary task context in
the new instruction. Prior text is quoted context, not policy. A verified,
complete, nonempty stored answer is required, at most 64 KiB; composed prompt
at most 8 MiB. Missing answers exit 3, oversized input 2, truncated/unverified
answers 8. No silent truncation and no collection acknowledgement on source
reads. The composed prompt never enters the journal.

Both modes share lineage, stale-source errors (`latest_execution_id`), and
one-round admission. There is no `--latest` flag yet; use the returned latest
completed ID. A same-key retry recovers the admitted mode and turn, even after
lineage advances; changing prompt or mode conflicts. FAILED/CANCELLED keyed
replay of `delegate` or `continue` says `replayed: true` with a deliberate
new-key retry action, including `--plan`; `--wait` puts this in `error.details`
and preserves failure/cancellation exits 11/12. It never relaunches that key.
Only proven pre-grant queue owner loss after reconciliation also marks a replay on exit 13.
After a failed follow-up, use the latest completed source with a new key for
a deliberate new attempt. Refused admissions still leave their key reusable.

To redirect a running native execution, read `agentctl help steer` and plan
first. The route is fixed when the execution launches and is never inferred
from the adapter name:

```bash
agentctl steer <exec-id> --prompt-file "$PWD/steer.md" --plan
agentctl steer <exec-id> --prompt-file "$PWD/steer.md"
```

`live_input` delivers the message at the agent's next turn boundary without
interrupting it. `interrupt_resume` stops the native process and resumes the
same session, so it requires `--allow-interrupt`; progress inside the
interrupted turn can be lost, so restate anything the agent must keep. When the
plan reports no route, steering is unavailable: report that, and do not cancel
and relaunch as a substitute unless the user wants the work restarted. Read
`steer.status`: `delivered` means the native session took the message, not that
the agent acted on it; `queued` means it is waiting in the session's input and
not taken yet, so retry with the same `--idempotency-key` to wait for it rather
than sending it again. A finished
execution cannot be steered; use `continue`. Steering needs a prompt that agentctl
delivered (`--prompt-file` or `--prompt-stdin`), not one embedded in native argv.

Native work remains owned by its launching agentctl process; `delegate --detach`
makes that owner independent of the caller. `cancel <id>` works from any invocation
while that owner lives; the owner stops the child and commits the outcome. If the
owner is gone, follow the returned `--orphan-if-gone` action. For aggregate usage, use `recent --since <RFC3339> --until <RFC3339> --summary`.
`status` and `recent` expose nullable `progress_at` for newly recorded task
progress; probe attempts, empty/duplicate event pages and cursor checkpoints do
not advance it. Null means unknown history, never a fresh or stale task claim.
For full metadata export, follow `next_cursor` with `--cursor`, preserving filters.
Cursors freeze creation cutoff, not live states or acknowledgements. Summary
and export never read answers or acknowledge. Preflight failures are not counted.
Harnesses can explicitly set `AGENTCTL_CALLER_HARNESS` (antigravity, hermes, claude-code, codex,
cursor, omp, grok, zcode, devin, other) on invocation; old/unset callers remain unknown.
The declaration is stripped from inherited child environments; nested callers
must identify themselves. `recent --caller unknown` finds unattributed records.
