package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
)

// maintainJournalCursor reports more=true when a pass stopped at its commit
// budget with frozen candidates left, so the supervisor resumes sooner.
// Policy reloads each maintenance pass; the kill switch needs no restart. No read-only command invokes this hook.
func (a *app) maintainJournalCursor(ctx context.Context, c common, path string, cursor *store.MaintenanceCursor) (more bool, err error) {
	defer func() {
		if err != nil && a.stderr != nil {
			fmt.Fprintf(a.stderr, "agentctl: journal retention deferred: %v\n", err)
		}
	}()
	var policy *config.Journal
	resolution, err := configResolution(c)
	if err == nil {
		policy = resolution.Config.Journal
	} else if !errors.Is(err, config.ErrNotFound) {
		return false, fmt.Errorf("journal retention config: %w", err)
	}
	enabled, age := policy.RetentionPolicy()
	if !enabled {
		return false, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	links, err := a.anxRetentionLinks(c)
	if err != nil {
		return false, fmt.Errorf("journal retention ANX references: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cleanup := store.Cleanup{Open: func(ctx context.Context, readOnly bool) (*store.Journal, error) {
		return openJournalWithBusyBudget(ctx, path, store.Options{ReadOnly: readOnly}, true, 250*time.Millisecond)
	}}
	progress, err := cleanup.MaintainNext(ctx, a.now().UTC().Add(-age), cursor, links...)
	if err != nil {
		return false, fmt.Errorf("journal retention: %w", err)
	}
	if (progress.Batches > 0 || progress.Deferred > 0) && a.stderr != nil {
		fmt.Fprintf(a.stderr, "agentctl: journal retention committed %d batches: removed %d acknowledged terminal executions and %d events, deferred %d newly protected; pages reusable\n", progress.Batches, progress.Executions, progress.Events, progress.Deferred)
	}
	return progress.HasMore(), nil
}

// journalMaintenanceInterval paces idle passes; journalMaintenanceDrain paces
// the next pass while a frozen candidate set still has work.
const (
	journalMaintenanceInterval = 5 * time.Minute
	journalMaintenanceDrain    = 15 * time.Second
)

// Rate-limit attempts, including failures. Preserve an unsuccessful pass in
// supervisor health until a later pass succeeds, instead of clearing it on the
// next five-second cycle that performs no maintenance.
type journalMaintenance struct {
	next         time.Time
	lastError    error
	cursor       store.MaintenanceCursor
	remoteOffset int
}

func (m *journalMaintenance) run(ctx context.Context, a *app, c common, path string) error {
	if a.now().Before(m.next) {
		return m.lastError
	}
	m.next = a.now().Add(journalMaintenanceInterval)
	more, err := a.maintainJournalCursor(ctx, c, path, &m.cursor)
	if err == nil {
		m.collectRemote(ctx, a, c, path)
	}
	m.lastError = err
	if more && err == nil {
		m.next = a.now().Add(journalMaintenanceDrain)
	}
	if m.lastError != nil {
		m.lastError = &supervisor.MaintenanceFailure{Err: m.lastError, OccurredAt: a.now().UTC()}
	}
	return m.lastError
}

// Rotate the first observation so a slow host cannot starve the rest.
// Never hold a journal lock across SSH or acknowledge on a caller's behalf.
func (m *journalMaintenance) collectRemote(ctx context.Context, a *app, c common, path string) {
	ctx, cancel := context.WithTimeout(ctx, remoteReplayCollectionTimeout)
	defer cancel()
	c.journalPath = path
	j, problem := a.openReadContext(ctx, c)
	if problem != nil {
		return
	}
	rows, err := j.ListExecutions(ctx, false)
	if err != nil {
		j.Close()
		return
	}
	pending := rows[:0]
	for _, e := range rows {
		needed, err := j.RemoteCollectionPending(ctx, e)
		if err != nil {
			j.Close()
			return
		}
		if needed {
			pending = append(pending, e)
		}
	}
	j.Close()
	for range pending {
		if ctx.Err() != nil {
			return
		}
		i := m.remoteOffset % len(pending)
		m.remoteOffset = i + 1
		e := pending[i]
		receipt, problem := remoteObservation(ctx, e, "status", nil)
		if problem == nil && receipt.State.Terminal() {
			// A failed or cancelled remote execution may also have a stored
			// outcome. Unavailable hosts remain pending for a later pass.
			_, _ = a.collectRemoteResult(ctx, c, e, receipt, nil, true)
		}
	}
}
