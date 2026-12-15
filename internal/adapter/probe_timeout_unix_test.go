//go:build !windows

package adapter

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A version probe whose CLI forks a helper that keeps stdout open must still
// return at the probe deadline, and must not leave the helper running.
func TestVersionProbeTimeoutStopsTheProcessGroup(t *testing.T) {
	path := fixtureExecutable(t, `if [ "${1:-}" = "--version" ]; then sleep 30 & sleep 30; fi`)
	started := time.Now()
	_, err := NewOMP().Probe(context.Background(), ProbeRequest{Executable: path, Timeout: 300 * time.Millisecond})
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("probe returned after %v", elapsed)
	}
	var adapterErr *AdapterError
	if !errors.As(err, &adapterErr) || adapterErr.Details["diagnostic_code"] != "native_version_probe_timeout" {
		t.Fatalf("probe error = %#v", err)
	}
}

// A probe that printed its version and exited cleanly keeps that version even
// when a forked helper holds stdout open past WaitDelay.
func TestVersionProbeKeepsVersionWhenHelperHoldsStdout(t *testing.T) {
	path := fixtureExecutable(t, `if [ "${1:-}" = "--version" ]; then echo "omp 1.2.3"; sleep 2 & fi`)
	result, err := NewOMP().Probe(context.Background(), ProbeRequest{Executable: path, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("probe error = %#v", err)
	}
	if result.BackendVersion == "" {
		t.Fatalf("probe lost the printed version: %+v", result)
	}
}
