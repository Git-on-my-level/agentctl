//go:build !darwin && !linux

package main

import (
	"errors"
)

func processStart(int) processObservation {
	return processObservation{err: errors.New("process start time is not available on this platform")}
}

func queuedProcessStart(pid int) processObservation {
	return processStart(pid)
}

func inspectProcessPlatform(id processIdentity) processProof {
	return processProof{Proof: "start_unproven"}
}

func inspectLegacyAbsentPlatform(id processIdentity) processProof {
	return processProof{PID: id.PID, Proof: "unproven"}
}
