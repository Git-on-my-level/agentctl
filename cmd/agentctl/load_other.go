//go:build agentctl_test_idle || (!darwin && !linux)

// The agentctl_test_idle tag is for binaries built by tests: a busy test host
// must not queue their launches. Release builds never set it.

package main

func localLoad5() float64 { return 0 }
