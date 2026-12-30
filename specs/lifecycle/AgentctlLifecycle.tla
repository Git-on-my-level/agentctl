------------------------- MODULE AgentctlLifecycle -------------------------
EXTENDS Integers, FiniteSets

CONSTANTS Lease, Grace, AwaitLimit, SupervisorLimit, Interval, Budget, Fault
VARIABLES run, proof, probe, history
vars == <<run, proof, probe, history>>

Terminal == {"completed", "failed", "cancelled", "orphaned"}
Active == run.state \in {"running", "attention"}
Native == run.mode = "native"
QuietCap == IF AwaitLimit > SupervisorLimit THEN AwaitLimit ELSE SupervisorLimit
Inc(n, cap) == IF n < cap THEN n + 1 ELSE cap
Due == run.mode = "multica" /\ run.since = Interval
Live == {i \in 1..2 : run.leases[i] > 0}
Dead == Active /\ Native /\ ~run.alive
Eligible == Dead /\ Live = {}
Idle == probe = -1
Ready == Idle /\ ~Due /\ proof = "idle"
AwaitDue == Active /\ run.quiet >= AwaitLimit
SupervisorDue == Active /\ run.quiet >= SupervisorLimit

Init ==
    /\ run = [mode |-> "native", state |-> "queued", alive |-> FALSE,
              leases |-> <<0, 0>>, observation |-> 0, quiet |-> 0,
              since |-> 0, remoteDone |-> FALSE, result |-> FALSE,
              responsive |-> TRUE,
              collection |-> "unreconciled"]
    /\ proof = "idle"
    /\ probe = -1
    /\ history = [first |-> "none", stored |-> FALSE, newCount |-> 0,
                   age |-> 0, awaited |-> FALSE, emitted |-> FALSE,
                   badReport |-> FALSE, badOrphan |-> FALSE]

Start ==
    /\ run.state = "queued"
    /\ \E m \in {"native", "multica"} :
        run' = [run EXCEPT !.mode = m, !.state = "running", !.alive = TRUE,
                  !.leases = IF m = "native" THEN <<Lease, 0>> ELSE <<0, 0>>,
                  !.since = IF m = "multica" THEN Interval ELSE 0]
    /\ UNCHANGED <<proof, probe, history>>

Tick ==
    /\ Active
    /\ probe < Budget
    /\ run' = [run EXCEPT !.quiet = Inc(@, QuietCap),
                  !.observation = Inc(@, Grace),
                  !.leases = [i \in 1..2 |-> IF run.leases[i] > 0
                                              THEN run.leases[i] - 1 ELSE 0],
                  !.since = IF Native THEN 0 ELSE Inc(@, Interval)]
    /\ history' = [history EXCEPT !.age = Inc(@, QuietCap)]
    /\ probe' = IF Idle THEN probe ELSE Inc(probe, Budget)
    /\ UNCHANGED proof

\* One verified writer. A takeover represents a successful recovery claim.
Acquire(i) ==
    /\ Native /\ Active /\ run.alive /\ Live = {}
    /\ run' = [run EXCEPT !.leases[i] = Lease, !.observation = 0]
    /\ UNCHANGED <<proof, probe, history>>

Heartbeat(i) ==
    /\ run.alive /\ i \in Live
    /\ run' = [run EXCEPT !.leases[i] = Lease, !.observation = 0]
    /\ UNCHANGED <<proof, probe, history>>

Poll ==
    /\ Active /\ run.alive /\ Idle /\ ~run.remoteDone
    /\ run' = [run EXCEPT !.observation = 0]
    /\ UNCHANGED <<history, proof, probe>>

Progress ==
    /\ Active /\ run.alive /\ ~run.remoteDone
    /\ \E s \in {"running", "attention"} :
        run' = [run EXCEPT !.state = s, !.quiet = 0, !.observation = 0]
    /\ history' = [history EXCEPT !.age = 0, !.awaited = FALSE, !.emitted = FALSE]
    /\ proof' = IF proof = "idle" THEN proof ELSE "stale"
    /\ UNCHANGED probe

Disappear ==
    /\ Native /\ Active /\ run.alive
    /\ run' = [run EXCEPT !.alive = FALSE]
    /\ UNCHANGED <<history, proof, probe>>

Finish(s, withResult) ==
    /\ Active
    /\ run' = [run EXCEPT !.state = s, !.result = withResult,
                  !.alive = FALSE, !.leases = <<0, 0>>]
    /\ history' = [history EXCEPT
                    !.first = IF @ = "none" THEN s ELSE @,
                    !.stored = @ \/ withResult,
                    !.badOrphan = @ \/ (s = "orphaned" /\ ~Eligible)]
    /\ proof' = IF proof = "candidate" /\ s # "orphaned" THEN "stale" ELSE "idle"
    /\ probe' = -1

\* A runner may still commit a result after the process has exited.
Commit ==
    /\ Native
    /\ ~run.remoteDone
    /\ \E s \in {"completed", "cancelled", "failed"} :
        Finish(s, Native /\ s # "cancelled")

\* The read and locked recheck are distinct. A stale proof retries the read.
ReadProof ==
    /\ Eligible /\ run.observation = Grace /\ proof = "idle"
    /\ proof' = "candidate"
    /\ UNCHANGED <<run, probe, history>>

Recheck ==
    /\ proof = "candidate" /\ Eligible
    /\ Finish("orphaned", FALSE)

Retry ==
    /\ proof = "stale"
    /\ proof' = "idle"
    /\ UNCHANGED <<run, history, probe>>

\* A replacement launch invalidates a proof for the old process. The
\* revision change forces a fresh read even when the new lease expires.
ReplaceLaunch ==
    /\ proof = "candidate" /\ Eligible
    /\ run' = [run EXCEPT !.alive = TRUE, !.leases = <<0, Lease>>,
                  !.observation = 0, !.quiet = 0]
    /\ history' = [history EXCEPT !.age = 0, !.awaited = FALSE, !.emitted = FALSE]
    /\ proof' = "stale"
    /\ UNCHANGED probe

CancelIfGone == Eligible /\ Finish("orphaned", FALSE)

\* Issue completion and its local observation are independent.
IssueDone ==
    /\ ~Native /\ Active /\ ~run.remoteDone
    /\ run' = [run EXCEPT !.remoteDone = TRUE,
                  !.responsive = IF Idle THEN FALSE ELSE @]
    /\ UNCHANGED <<proof, probe, history>>

\* A silent authority cannot confirm completion. A successful probe can.
StartProbe ==
    /\ Active /\ Due /\ Idle
    /\ probe' = 0
    /\ \E replies \in BOOLEAN : run' = [run EXCEPT !.responsive = replies]
    /\ UNCHANGED <<proof, history>>

EndProbe ==
    /\ ~Idle
    /\ (run.responsive \/ probe = Budget)
    /\ IF run.remoteDone /\ run.responsive THEN Finish("completed", FALSE)
          ELSE /\ run' = [run EXCEPT !.since = 0,
                                 !.observation = IF run.responsive THEN 0 ELSE @]
               /\ probe' = -1
               /\ UNCHANGED <<proof, history>>

Report(isAwait) ==
    /\ Ready
    /\ (~run.remoteDone \/ ~run.responsive)
    /\ IF isAwait THEN AwaitDue /\ ~history.awaited
                   ELSE SupervisorDue /\ ~history.emitted
    /\ history' = [history EXCEPT
                    !.awaited = @ \/ isAwait, !.emitted = @ \/ ~isAwait,
                    !.badReport = @ \/ (history.age < (IF isAwait THEN AwaitLimit
                                                                 ELSE SupervisorLimit))
                                    \/ (run.remoteDone /\ run.responsive)
                                    \/ Due \/ ~Idle]
    /\ UNCHANGED <<run, proof, probe>>

\* Optional negative controls reproduce the two pre-fix orderings.
\* The production configuration disables both actions.
StaleDiagnostic ==
    /\ Fault = "stale-read" /\ proof = "stale"
    /\ run.state = "completed" /\ run.quiet >= AwaitLimit
    /\ history' = [history EXCEPT !.badReport = TRUE]
    /\ UNCHANGED <<run, proof, probe>>

PrematureEvent ==
    /\ Fault = "early-event" /\ Due /\ Idle /\ AwaitDue
    /\ run.remoteDone
    /\ history' = [history EXCEPT !.badReport = TRUE]
    /\ UNCHANGED <<run, proof, probe>>

Collect ==
    /\ run.state \in Terminal /\ run.collection = "unreconciled" /\ proof = "idle"
    /\ run' = [run EXCEPT !.collection = "collected"]
    /\ history' = [history EXCEPT !.newCount = @ + 1]
    /\ UNCHANGED <<probe, proof>>

Replay == run.collection = "collected" /\ UNCHANGED vars

Next ==
    \/ Start \/ Tick \/ Poll \/ Progress \/ Disappear \/ Commit
    \/ \E i \in 1..2 : Acquire(i) \/ Heartbeat(i)
    \/ ReadProof \/ Recheck \/ Retry \/ ReplaceLaunch \/ CancelIfGone
    \/ IssueDone \/ StartProbe \/ EndProbe
    \/ Report(TRUE) \/ Report(FALSE) \/ Collect \/ Replay
    \/ StaleDiagnostic \/ PrematureEvent

\* Time continues, eligible observers run, and bounded probes return.
\* Strong fairness covers opportunities between recurring Multica probes.
Spec == Init /\ [][Next]_vars
        /\ WF_vars(Tick) /\ WF_vars(ReadProof) /\ WF_vars(Recheck)
        /\ WF_vars(Retry) /\ WF_vars(StartProbe) /\ WF_vars(EndProbe)
        /\ SF_vars(Report(TRUE)) /\ SF_vars(Report(FALSE))
        /\ WF_vars(Collect)
        /\ SF_vars(StartProbe /\ run'.responsive)

\* cmd/agentctl/stall.go:checkAwaitLocalDead and native_owner_failure.go:orphanNativeIfGone
SafeOrphan == ~history.badOrphan /\ (run.state = "orphaned" => Native /\ ~run.alive)

\* cmd/agentctl/runtime.go:appendNativeEvent, refreshRunnerLease;
\* internal/runtime/supervisor.go:ApplyProbe
ProgressClock == run.quiet = history.age

\* cmd/agentctl/main.go:await and supervisor_command.go:checkAndEmitStall
SafeStall == ~history.badReport /\ (history.awaited => history.age >= AwaitLimit)

\* cmd/agentctl/reconcile.go:runnerLeaseActive and runtime.go:refreshRunnerLease
ExclusiveLease == Cardinality(Live) <= 1 /\ (Live # {} => Native /\ Active)

\* cmd/agentctl/reconcile.go:runnerLeaseActive, runtime.go:applySession
\* Check availability of an abstract handoff, not a mandatory relaunch.
TakeoverPossible == (Native /\ Active /\ run.alive /\ Live = {}) =>
                       ENABLED Acquire(2)

\* internal/model/execution.go:ValidateTransition
TerminalStable == (history.first # "none" => run.state = history.first)

\* internal/store/store.go:CommitTerminalOutcome
ResultRetained == history.stored => run.result /\ run.state \in Terminal

\* internal/store/acknowledgement.go:AcknowledgeExecution, Unreconciled
CollectedOnce == /\ history.newCount <= 1
                 /\ (run.collection = "collected" <=> history.newCount = 1)
                 /\ (history.newCount = 1 => run.state \in Terminal)

\* cmd/agentctl/main.go:await, supervisor_command.go:reprobeAwaitedMultica
BoundedProbe == Idle \/ (~Native /\ Active /\ probe \in 0..Budget)
ProbeReturns == ~Idle ~> Idle

\* cmd/agentctl/stall.go:checkAwaitLocalDead, reconcile.go:commitOwnerLost
DeadEventuallyTerminal == Dead ~> (run.state \in Terminal \/ run.alive)

\* cmd/agentctl/main.go:await and supervisor_command.go:checkAndEmitStall
AwaitReports == (AwaitDue /\ run.alive) ~> (history.awaited \/ ~AwaitDue \/ ~run.alive)
SupervisorReports == (SupervisorDue /\ run.alive) ~>
                       (history.emitted \/ ~SupervisorDue \/ ~run.alive)

\* cmd/agentctl/main.go:await, internal/runtime/supervisor.go:ApplyProbe
CompletionObserved == (Active /\ run.remoteDone) ~> (run.state \in Terminal)

\* cmd/agentctl/main.go:acknowledgeRecoveredExecution
EventuallyCollected == (run.state \in Terminal) ~> (run.collection = "collected")
=============================================================================
