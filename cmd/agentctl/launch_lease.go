package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

const launchNeverRecorded = "launch_never_recorded"

type launchLease struct {
	ChildAbsent bool                  `json:"child_absent,omitempty"`
	Owner       *model.LaunchIdentity `json:"owner"`
	Child       *model.LaunchIdentity `json:"child"`
}

func launchLeasePath(journal string, id ids.ExecutionID) string {
	return filepath.Join(filepath.Dir(journal), "launch-leases", id.String()+".json")
}

func (l launchLease) write(path string) error {
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return store.ErrPermission
	}
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return writePrivateExclusiveAtomic(path+".tmp", path, data)
}

// Publish the intent before Start. If the owner dies between Start and
// OnStarted, an incomplete lease blocks recovery instead of guessing a PID.
func guardNativeStart(req *adapter.LaunchRequest, path string) {
	before, started := req.BeforeStart, req.OnStarted
	lease := launchLease{Owner: queuedNativeOwnerLaunch(os.Getpid())}
	req.BeforeStart = func(ctx context.Context) error {
		if before != nil {
			if err := before(ctx); err != nil {
				return err
			}
		}
		return lease.write(path)
	}
	req.OnStarted = func(pid int) error {
		observed := queuedProcessStart(pid)
		lease.Child = nativeOwnerLaunch(pid, observed)
		// Distinguish confirmed absence from a failed probe or an interrupted Start.
		lease.ChildAbsent = observed.err == nil && !observed.present
		if err := lease.write(path); err != nil {
			return err
		}
		if started != nil {
			return started(pid)
		}
		return nil
	}
}

func unfinishedStart(e model.Execution) bool {
	return e.Authority == model.AuthorityNative && e.State == model.StateStarting && e.Launch == nil && len(e.SourceBindings) == 0 && !e.ProviderQueued() && !e.RemoteForwarded() && !e.NativeRecoveryParked()
}

func launchProof(id *model.LaunchIdentity, prove func(processIdentity) processProof) processProof {
	if id == nil || id.Validate() != nil {
		return processProof{}
	}
	return prove(processIdentity{PID: id.PID, StartedAt: id.StartedAt, StartTicks: id.StartTicks, PIDNamespaceIno: id.PIDNamespaceIno, ProcfsPIDNamespaceIno: id.ProcfsPIDNamespaceIno, exactStart: true})
}

// A lease is independent of the journal's writer lock. An ambiguous read,
// a live owner or a live child vetoes every repair, including legacy repair.
func lostStart(path string, e model.Execution, now time.Time, prove func(processIdentity) processProof) (string, processProof) {
	if path == "" || !unfinishedStart(e) || runnerLeaseActive(e, now) {
		return "", processProof{}
	}
	age := observationAge(e, now)
	if age < 5*time.Minute {
		return "", processProof{}
	}
	file, err := openRegularBelow(filepath.Dir(path), launchLeasePath(path, e.ID))
	if err == nil {
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 4097))
		var l launchLease
		if err != nil || len(data) > 4096 || json.Unmarshal(data, &l) != nil {
			return "", processProof{}
		}
		if e.OwnerLaunch != nil && !launchProof(e.OwnerLaunch, prove).Gone {
			return "", processProof{}
		}
		owner := launchProof(l.Owner, prove)
		if !owner.Gone || !(l.ChildAbsent && l.Child == nil || launchProof(l.Child, prove).Gone) {
			return "", processProof{}
		}
		return reconcileOwnerLost, owner
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", processProof{}
	}
	if e.OwnerLaunch != nil {
		if proof := launchProof(e.OwnerLaunch, prove); proof.Gone {
			return reconcileOwnerLost, proof
		}
	} else if e.SourceState == nil && e.StartedAt == nil && age >= queuedWorkerStartupBudget(e.Adapter) {
		// Only apply the age rule where native owners can be identified.
		if queuedNativeOwnerLaunch(os.Getpid()) != nil {
			return launchNeverRecorded, processProof{Proof: reconcileHeartbeatAbsent}
		}
	}
	return "", processProof{}
}

func commitLostStart(ctx context.Context, j *store.Journal, e model.Execution, reason string, proof processProof, now time.Time) (model.Execution, error) {
	if reason == reconcileOwnerLost {
		return commitOwnerLost(ctx, j, e, proof, observationAge(e, now), now)
	}
	return commitNativeOrphan(ctx, j, e, launchNeverRecorded, "startup budget elapsed without a recorded launch", map[string]any{"proof": proof.Proof}, now)
}
