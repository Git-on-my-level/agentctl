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
