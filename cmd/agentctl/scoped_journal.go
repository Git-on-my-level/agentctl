package main

import (
	"context"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	agentruntime "github.com/Git-on-my-level/agentctl/internal/runtime"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// scopedJournal never retains a process-wide bbolt lock across adapter calls.
// Each mutation still uses the store's atomic CAS/event-deduplication contract.
// Engine reads are snapshots: a later mutation must tolerate a newer revision.
// busyBudget, when positive, retries lock contention within the caller's
// context; zero keeps the historical two short attempts.
type scopedJournal struct {
	path       string
	busyBudget time.Duration
	onCommit   func()
}

func (s scopedJournal) with(ctx context.Context, readOnly bool, fn func(*store.Journal) error) error {
	j, err := openJournalWithBusyBudget(ctx, s.path, store.Options{ReadOnly: readOnly, OnCommit: s.onCommit}, true, s.busyBudget)
	if err != nil {
		return err
	}
	defer j.Close()
	return fn(j)
}
func (s scopedJournal) HostID(ctx context.Context) (v ids.HostID, err error) {
	err = s.with(ctx, true, func(j *store.Journal) error { v, err = j.HostID(ctx); return err })
	return
}
func (s scopedJournal) GetExecution(ctx context.Context, id ids.ExecutionID) (v model.Execution, err error) {
	err = s.with(ctx, true, func(j *store.Journal) error { v, err = j.GetExecution(ctx, id); return err })
	return
}
func (s scopedJournal) ListExecutions(ctx context.Context, active bool) ([]model.Execution, error) {
	reader := store.Reader{Open: func(ctx context.Context, readOnly bool) (*store.Journal, error) {
		return openJournalWithBusyBudget(ctx, s.path, store.Options{ReadOnly: readOnly}, true, s.busyBudget)
	}}
	return reader.ListExecutions(ctx, active)
}

func (s scopedJournal) ListEvents(ctx context.Context, id ids.ExecutionID, q contracts.EventQuery) (v []model.Event, err error) {
	err = s.with(ctx, true, func(j *store.Journal) error { v, err = j.ListEvents(ctx, id, q); return err })
	return
}
func (s scopedJournal) CreateExecution(ctx context.Context, e model.Execution, k contracts.MutationKey) (v model.Execution, reused bool, err error) {
	err = s.with(ctx, false, func(j *store.Journal) error { v, reused, err = j.CreateExecution(ctx, e, k); return err })
	return
}
func (s scopedJournal) UpdateExecution(ctx context.Context, e model.Execution, revision uint64) (v model.Execution, err error) {
	err = s.with(ctx, false, func(j *store.Journal) error { v, err = j.UpdateExecution(ctx, e, revision); return err })
	return
}
func (s scopedJournal) AppendEvent(ctx context.Context, e model.Event, raw []byte) (v model.Event, reused bool, err error) {
	err = s.with(ctx, false, func(j *store.Journal) error { v, reused, err = j.AppendEvent(ctx, e, raw); return err })
	return
}
func (s scopedJournal) RecordStatusContact(ctx context.Context, id ids.ExecutionID, at time.Time) error {
	return s.with(ctx, false, func(j *store.Journal) error { return j.RecordStatusContact(ctx, id, at) })
}

var (
	_ agentruntime.Journal             = scopedJournal{}
	_ agentruntime.StatusContactWriter = scopedJournal{}
)
