# agentctl run lifecycle

This finite model follows one journal execution from admission through terminal
state and acknowledgement. It covers direct native launches and Multica
issue-backed executions. The reference changes are #204 (`2f8c585`) and #205
(`27fd730`). The model uses elapsed ticks since the last meaningful progress
rather than wall-clock timestamps.

## Run TLC

Use a JRE and the official [TLA+ tools release](https://github.com/tlaplus/tlaplus/releases).
Set `TLA2TOOLS` to the absolute path of `tla2tools.jar`. From the repository root run

```sh
cd specs/lifecycle
java -cp "$TLA2TOOLS" tlc2.TLC -workers 2 -config AgentctlLifecycle.cfg AgentctlLifecycle.tla
```

The configuration enables safety and liveness checking. Keep deadlock checking
on. A collected terminal execution can be read again through `Replay`. The model
uses no state constraints or symmetry reduction. TLC may create a local
`states` directory. The check is independent of CI.

## State and transitions

- `run` holds the journal state, effective lease evidence, observation age,
  progress age and collection marker. A Multica issue has a separate authority
  state. `history` is an observer that remembers the first terminal decision,
  stored outcome, first acknowledgement, progress age and any unsafe report.
- `Start` abstracts admission and launch. `Progress` covers meaningful events
  such as repeated Codex `item.updated` frames and verified state changes between
  running and needs attention. `Heartbeat` and `Poll` refresh observation only.
  The model assumes a stable progress or start timestamp. On legacy rows
  missing both, `executionLastProgress` can fall back to a mutable observation.
- Two candidate writers share one abstract lease. The initial holder can renew
  until expiry. `Acquire` represents an authorized handoff after expiry.
  The Go journal records verified native-stream freshness and uses revision checks.
  It has no general runner identity or fencing token. Expiry permits recovery
  checks and does not itself authorize a second launch. Exclusivity here concerns
  the accepted lease, with a single-writer assumption for the runner.
- `Disappear` stops process progress and renewal. `ReadProof` takes an eligible
  snapshot after the grace period. `Recheck` represents the locked decision.
  A replacement launch or terminal commit can invalidate the proof. `Retry`
  models rereading the newer revision. Explicit `CancelIfGone` can bypass the
  grace period with proof and an expired lease. Await reports a proven orphan
  with exit 13. An ordinary stall returns exit 9.
- `Commit` may win even after process exit. The first terminal commit wins.
  `ValidateTransition` prevents a different terminal state, including late
  completion after orphaning. `CommitTerminalOutcome` stores native outcome
  and terminal state atomically. A forwarded terminal row can fill a missing
  outcome for the same state. Forwarding is outside this model.
- `StartProbe` runs when due, including the initial Multica observation.
  `EndProbe` applies a responsive issue snapshot or expires a silent request.
  Time cannot advance beyond the probe budget while the request is pending.
  A successful snapshot of a done issue completes the run before reporting.
  An unavailable authority can hide completion. A timeout can report a stall
  from the last known state, as in `await --stall-timeout`. A remote completion
  between probes remains unknown until refreshed. The model assumes a responsive
  probe samples the issue at its end. It does not model a separate overall
  `--timeout` expiring before a due probe.
- `Collect` models one durable acknowledgement of a tracked terminal execution.
  `Replay` leaves the acknowledgement and result intact. A direct `await` or
  `result` can print the same result again. Sequential unreconciled scans skip
  acknowledged rows. Output precedes the acknowledgement, so concurrent readers
  or a failed acknowledgement can repeat delivery. The guarantee is idempotent
  collection, with no exactly-once stdout guarantee.

The configuration uses two ticks of lease freshness, one tick of orphan grace,
two ticks for await, three for supervisor, two between Multica probes and one
for the probe budget. These are ordering abstractions. Ages saturate once all
relevant comparisons agree. The real native lease includes its expiry instant.
The model assumes a continuously observing await with attention ignored, a
supervisor, and a collector. It omits CLI parsing, recovery chains, OS-specific
PID proofs, foreign hosts, parked recoveries, journal failures, retention,
callback transport and remote forwarding.

## Checks and fairness

Each property in the module names its Go counterpart.

| Check | Meaning |
| --- | --- |
| SafeOrphan | Orphaning requires a dead native process and no live lease at the decision. |
| ProgressClock, SafeStall | Only progress resets quiet age. No early stall, pending or due probe bypass, or stall on a confirmed completion. |
| ExclusiveLease, TakeoverPossible | At most one effective owner. An eligible expired lease admits an abstract handoff. |
| TerminalStable, ResultRetained | The first terminal state and any stored result persist. |
| CollectedOnce | Acknowledgement changes the collection marker once. |
| BoundedProbe, ProbeReturns | The probe stays within budget and eventually leaves the pending state. |
| DeadEventuallyTerminal | A dead process leads to terminal state unless replaced by a live launch. |
| AwaitReports, SupervisorReports | Sustained silence leads to a report unless progress resumes, the process disappears or the run ends. |
| CompletionObserved | A completed issue eventually reaches a terminal journal state. |
| EventuallyCollected | A terminal execution is eventually acknowledged by a participating collector. |

Weak fairness requires time, persistent orphan checks, retries, probes and
collection to run when continuously enabled. Strong fairness allows reporting
between recurring probes and requires an eventually responsive probe if attempts
continue. No fairness forces a process to finish or produce progress. Dead-process
liveness assumes local proof is available and a dead runner stops renewing.
Unproven legacy PIDs can remain running indefinitely. Explicit cancellation has
a limited legacy absence check that unattended await lacks.

## Results

TLC 2.19 (tla2tools v1.7.4, Java 21) was run on 2026-12-30 against the runtime fixes proposed in #206. This change adds the model only; the runtime fixes are not included.

- `Fault = "none"`: no error. 4,648 states generated, 946 distinct states, search depth 15. Await and supervisor reports are tracked separately, and only native runs commit a local result. All nine invariants and six temporal properties hold.
- Negative control `Fault = "stale-read"`: `SafeStall` is violated (the historical stale-snapshot stall).
- Negative control `Fault = "early-event"`: `SafeStall` is violated (the historical stall event before a completion probe is applied).

Reproduce with `java -cp tla2tools.jar tlc2.TLC -workers auto -config AgentctlLifecycle.cfg AgentctlLifecycle.tla`.

Two manual traces were reproduced as failing Go tests before the fixes. Both
passed afterward. To exercise either historical ordering in TLC, copy the config
and change `Fault = "none"` to the indicated value. Each negative control is
intended to violate `SafeStall`.

- **`stale-read`**. `TestAwaitUsesNewerRowAfterDeadProcessProof` starts with a
  ten-minute-old running row and a five-minute stall threshold. The process proof
  hook commits completion before the locked recheck and returns PID absent.
  The recheck correctly rejected orphaning. Await then used revision 1 and
  returned exit 9 with `execution_stalled`. The proposed fix in #206 retries the state switch on
  a changed revision and returns completion. The timeout path shares the first
  dead-process check.
- **`early-event`**. `TestAwaitMulticaCompletionDoesNotEmitStall` uses a quiet
  running issue and a local fixture returning `status=done` on the initial due
  refresh. Await returned exit 0 but the journal contained a stall event.
  The shared supervisor bridge emitted before fetching issue state. The proposed
  fix in #206 makes successful probes apply evidence before checking the stall threshold. Failed probes
  can still check the last known row.

Focused lifecycle tests and the race run passed. `make ci` passed formatting
and vet, then failed in tests requiring TCP listeners or Unix socket options
denied by the sandbox.

The default configuration reaches the grace tick no later than lease expiry, so it does not separate explicit `cancel --orphan-if-gone` from unattended orphaning. The model still lets `CancelIfGone` run without the grace tick, and still requires dead-process proof and an expired lease.
