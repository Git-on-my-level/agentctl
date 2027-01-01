//go:build !darwin && !linux

package store

import (
	"context"

	"github.com/Git-on-my-level/agentctl/internal/ids"
)

// Unsupported lock platforms remain conservative: no live waiter evidence.
type Waiter struct{}

func (*Waiter) Close() error                                                   { return nil }
func RegisterWaiter(context.Context, string, ids.ExecutionID) (*Waiter, error) { return nil, nil }
func RegisterAwait(context.Context, string, ids.ExecutionID, ids.ExecutionID) (*Waiter, error) {
	return nil, nil
}
func probeWaiters(context.Context, string, ids.ExecutionID, ids.ExecutionID) (waiterCoverage, error) {
	return waiterCoverage{}, nil
}
