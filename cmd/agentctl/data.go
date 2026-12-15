package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

func (a *app) dataCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "data requires inventory, cleanup or compact", false)
	}
	switch args[0] {
	case "compact":
		return a.dataCompact(ctx, renderer, c, args[1:])
	case "inventory":
		if len(args) != 1 {
			return output.NewError(output.CodeUsage, "usage: agentctl data inventory", false)
		}
		return a.dataInventory(ctx, renderer, c)
	case "cleanup":
		return a.dataCleanup(ctx, renderer, c, args[1:])
	default:
		return output.NewError(output.CodeUsage, "data requires inventory, cleanup or compact", false).WithDetail("operation", args[0])
	}
}

func (a *app) dataInventory(ctx context.Context, renderer output.Renderer, c common) *output.Error {

	path, pathErr := a.journalPath(c)
	if pathErr != nil {
		return output.Wrap(output.CodeInternal, "resolve journal path", false, pathErr)
	}
	reader := store.Reader{Open: func(ctx context.Context, readOnly bool) (*store.Journal, error) {
		return openDataJournal(ctx, path, readOnly, c.journalBusyBudget)
	}}
	inventory, err := reader.Inventory(ctx)
	if err != nil {
		return mapStoreError("inventory journal data", err)
	}
	now := time.Now().UTC()
	if a.now != nil {
		now = a.now().UTC()
	}
	cutoff := now.Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	action := output.NextAction{
		Label:   "Preview terminal execution cleanup before a cutoff",
		Argv:    []string{"agentctl", "data", "cleanup", "--before", cutoff, "--plan"},
		Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"choose an appropriate retention cutoff"},
	}
	lines := []output.Line{
		{Lead: "data.inventory", Fields: []output.Field{{Name: "journal", Value: inventory.JournalPath}, {Name: "file_bytes", Value: inventory.FileBytes}, {Name: "logical_bytes", Value: inventory.LogicalBytes}}},
		{Lead: "executions", Fields: []output.Field{{Name: "total", Value: inventory.Executions.Total}, {Name: "terminal", Value: inventory.Executions.Terminal}, {Name: "nonterminal", Value: inventory.Executions.NonTerminal}, {Name: "events", Value: inventory.Executions.Events}, {Name: "outcomes", Value: inventory.Executions.Outcomes}, {Name: "result_bytes", Value: inventory.Executions.ResultBytes}}},
	}
	if err := renderer.Success(output.Success{Result: inventory, Lines: lines, NextActions: []output.NextAction{action}}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func (a *app) dataCleanup(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	var beforeRaw, planDigest string
	var planOnly, apply, includeUnreconciled bool
	limit := 0
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--include-unreconciled":
			includeUnreconciled = true
		case "--before":
			i++
			if i >= len(args) {
				return output.NewError(output.CodeUsage, "--before requires an RFC3339 timestamp", false)
			}
			beforeRaw = strings.TrimSpace(args[i])
		case "--limit":
			i++
			if i >= len(args) {
				return output.NewError(output.CodeUsage, "--limit requires an execution count", false)
			}
			value, err := strconv.Atoi(strings.TrimSpace(args[i]))
			if err != nil || value < 1 || value > store.MaxCleanupLimit {
				return output.NewError(output.CodeUsage, fmt.Sprintf("--limit must be 1 through %d executions", store.MaxCleanupLimit), false).WithDetail("limit", args[i])
			}
			limit = value
		case "--plan":
			planOnly = true
		case "--apply":
			apply = true
		case "--plan-digest":
			i++
			if i >= len(args) {
				return output.NewError(output.CodeUsage, "--plan-digest requires the digest returned by --plan", false)
			}
			planDigest = strings.TrimSpace(args[i])
		default:
			return output.NewError(output.CodeUsage, "unknown data cleanup flag", false).WithDetail("flag", args[i])
		}
	}
	if beforeRaw == "" {
		return output.NewError(output.CodeUsage, "data cleanup requires --before with an RFC3339 timestamp", false)
	}
	if planOnly == apply {
		return output.NewError(output.CodeUsage, "data cleanup requires exactly one of --plan or --apply", false)
	}
	if planOnly && planDigest != "" {
		return output.NewError(output.CodeUsage, "--plan-digest is only valid with --apply", false)
	}
	if apply && planDigest == "" {
		return output.NewError(output.CodeUsage, "data cleanup --apply requires --plan-digest from the reviewed plan", false)
	}
	before, err := time.Parse(time.RFC3339, beforeRaw)
	if err != nil {
		return output.Wrap(output.CodeUsage, "invalid --before timestamp; use RFC3339", false, err).WithDetail("before", beforeRaw)
	}
	before = before.UTC()
	var plan store.CleanupPlan
	path, pathErr := a.journalPath(c)
	if pathErr != nil {
		return output.Wrap(output.CodeInternal, "resolve journal path", false, pathErr)
	}
	// Maintenance never creates a missing journal, including on apply.
	if _, statErr := os.Stat(path); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return output.Wrap(output.CodeNotFound, "open journal", false, store.ErrNotFound)
		}
		return output.Wrap(output.CodeInternal, "stat journal", false, statErr)
	}
	// Keep the command's normal lock budget between pages; a short supervisor
	// poll would make default-budget cleanup fail under transient writers.
	cleanup := store.Cleanup{Open: func(ctx context.Context, readOnly bool) (*store.Journal, error) {
		return openDataJournal(ctx, path, readOnly, c.journalBusyBudget)
	}}
	links, linkErr := a.anxRetentionLinks(c)
	if linkErr != nil {
		return output.Wrap(output.CodeInternal, "read ANX retention references", false, linkErr)
	}
	options := store.CleanupOptions{IncludeUnreconciled: includeUnreconciled, ANXRunLinks: links, Limit: limit}
	if planOnly {
		plan, err = cleanup.Plan(ctx, before, options)
	} else {
		plan, err = cleanup.Apply(ctx, before, planDigest, options)
	}

	if err != nil {
		problem := mapStoreError("cleanup journal data", err)
		var interrupted *store.CleanupInterrupted
		if errors.As(err, &interrupted) {
			problem.WithDetail("cleanup_progress", interrupted.Progress).WithDetail("next_action", "re-plan before retrying; committed batches are not rolled back")
		}
		return problem
	}
	lines := []output.Line{
		{Lead: "data.cleanup", Fields: []output.Field{{Name: "mode", Value: cleanupMode(planOnly)}, {Name: "before", Value: before}, {Name: "eligible_executions", Value: len(plan.Eligible)}, {Name: "protected_executions", Value: len(plan.Protected)}, {Name: "protected_unreconciled", Value: plan.ProtectedUnreconciled}, {Name: "pre_tracking_unreconciled", Value: plan.PreTrackingUnreconciled}, {Name: "include_unreconciled", Value: plan.IncludeUnreconciled}, {Name: "records", Value: plan.Records.Total()}, {Name: "logical_bytes", Value: plan.LogicalBytes}, {Name: "diagnostic_files", Value: plan.DiagnosticFiles}, {Name: "diagnostic_bytes", Value: plan.DiagnosticBytes}, {Name: "has_more", Value: plan.HasMore}, {Name: "plan_digest", Value: plan.PlanDigest}}},
	}
	warnings := []output.Warning{{Code: "journal_not_compacted", Message: "logical bytes describe selected records; the journal file is not compacted automatically (see agentctl data compact)"}}
	if plan.IncludeUnreconciled {
		warnings = append(warnings, output.Warning{
			Code:    "uncollected_results_included",
			Message: "--include-unreconciled deletes terminal results that no caller has collected with result or await",
		})
	}
	actions := []output.NextAction{}
	if planOnly {
		applyArgv := []string{"agentctl", "data", "cleanup", "--before", before.Format(time.RFC3339), "--apply", "--plan-digest", plan.PlanDigest}
		if includeUnreconciled {
			applyArgv = append(applyArgv, "--include-unreconciled")
		}
		if limit != 0 {
			applyArgv = append(applyArgv, "--limit", strconv.Itoa(limit))
		}
		preconditions := []string{"review eligible execution IDs", "journal references may change; apply revalidates each batch and may stop after committed progress"}
		if limit != 0 {
			preconditions = append(preconditions, "the reviewed digest is bound to the selected executions; apply must repeat --limit")
		}
		if includeUnreconciled {
			preconditions = append(preconditions, "the reviewed digest is bound to --include-unreconciled; apply must repeat the flag")
		}
		actions = append(actions, output.NextAction{
			Label:   "Apply this cleanup policy after reviewing eligible IDs",
			Argv:    applyArgv,
			Mutates: true, SideEffectClass: output.LocalOperationalWrite,
			Preconditions: preconditions,
		})
	}
	if !planOnly && plan.HasMore {
		argv := []string{"agentctl", "data", "cleanup", "--before", before.Format(time.RFC3339), "--plan"}
		if includeUnreconciled {
			argv = append(argv, "--include-unreconciled")
		}
		if limit != 0 {
			argv = append(argv, "--limit", strconv.Itoa(limit))
		}
		actions = append(actions, output.NextAction{Label: "Plan the next bounded cleanup batch", Argv: argv, Mutates: false, SideEffectClass: output.ReadOnly})
	}
	if planOnly && plan.ProtectedUnreconciled > 0 {
		actions = append(actions, output.NextAction{
			Label:   "Collect the retained uncollected results before reclaiming their space",
			Argv:    []string{"agentctl", "result", "--unreconciled"},
			Mutates: true, SideEffectClass: output.LocalOperationalWrite,
			Preconditions: []string{"collected results become eligible for a later cleanup"},
		})
	}
	if err := renderer.Success(output.Success{Result: plan, Warnings: warnings, Lines: lines, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func cleanupMode(planOnly bool) string {
	if planOnly {
		return "plan"
	}
	return "apply"
}

// dataCompact rewrites the journal in place into a dense, txid-preserving
// image (#170). It is two-phase: a shared-lock clone, an offline compaction
// verified record for record, and an exclusive write-back only when nothing
// committed in between.
func (a *app) dataCompact(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	var dryRun, apply bool
	options := store.CompactOptions{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dry-run":
			dryRun = true
		case "--apply":
			apply = true
		case "--work-dir":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return output.NewError(output.CodeUsage, "--work-dir requires a directory on the journal's filesystem", false)
			}
			options.WorkDir = strings.TrimSpace(args[i])
		case "--attempts":
			i++
			if i >= len(args) {
				return output.NewError(output.CodeUsage, "--attempts requires a count", false)
			}
			value, err := strconv.Atoi(strings.TrimSpace(args[i]))
			if err != nil || value < 1 || value > 20 {
				return output.NewError(output.CodeUsage, "--attempts must be 1 through 20", false).WithDetail("attempts", args[i])
			}
			options.Attempts = value
		case "--lock-wait":
			i++
			if i >= len(args) {
				return output.NewError(output.CodeUsage, "--lock-wait requires a duration", false)
			}
			value, err := time.ParseDuration(strings.TrimSpace(args[i]))
			if err != nil || value < 100*time.Millisecond || value > 5*time.Minute {
				return output.NewError(output.CodeUsage, "--lock-wait must be a duration from 100ms through 5m", false).WithDetail("lock_wait", args[i])
			}
			options.LockWait = value
		default:
			return output.NewError(output.CodeUsage, "unknown data compact flag", false).WithDetail("flag", args[i])
		}
	}
	if dryRun == apply {
		return output.NewError(output.CodeUsage, "data compact requires exactly one of --dry-run or --apply", false)
	}
	if dryRun && options.Attempts > 1 {
		return output.NewError(output.CodeUsage, "--attempts is only valid with --apply", false)
	}
	options.Apply = apply
	path, pathErr := a.journalPath(c)
	if pathErr != nil {
		return output.Wrap(output.CodeInternal, "resolve journal path", false, pathErr)
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	// Emitted commands pin the resolved journal and any explicit work dir, so
	// replaying them from another directory or environment targets the same file.
	scope := []string{"agentctl", "--journal", path, "data", "compact", "--apply"}
	if options.WorkDir != "" {
		workDir := options.WorkDir
		if absolute, err := filepath.Abs(workDir); err == nil {
			workDir = absolute
		}
		scope = append(scope, "--work-dir", workDir)
	}
	if options.LockWait != 0 {
		scope = append(scope, "--lock-wait", options.LockWait.String())
	}
	result, err := store.Compact(ctx, path, options)
	if err != nil {
		var writeBack *store.CompactError
		switch {
		case errors.Is(err, store.ErrCompactChanged):
			return output.Wrap(output.CodeConflict, "compact journal", true, err).
				WithDetail("diagnostic_code", "journal_changed_during_compaction").
				WithDetail("offline_ms", result.OfflineMS).
				WithDetail("recovery", "the journal is unchanged; retry when no agentctl writer commits for the offline phase").
				WithActions(output.NextAction{Label: "Retry compaction in a quieter window", Argv: append(append([]string{}, scope...), "--attempts", "20"), Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"no agentctl writer commits for the offline phase (offline_ms)"}})
		case errors.As(err, &writeBack):
			return output.Wrap(output.CodeInternal, "compact journal", false, err).
				WithDetail("diagnostic_code", "journal_compaction_write_back_failed").
				WithDetail("backup_path", writeBack.BackupPath).
				WithDetail("recovery", "stop every agentctl client, then restore the backup over the journal with cp -c -p (or cp -p)")
		case errors.Is(err, store.ErrCompactUnsupported):
			return output.Wrap(output.CodeCapabilityUnavailable, "compact journal", false, err)
		default:
			return mapStoreError("compact journal", err)
		}
	}
	mode := "dry_run"
	if result.Applied {
		mode = "apply"
	}
	lines := []output.Line{{Lead: "data.compact", Fields: []output.Field{{Name: "mode", Value: mode}, {Name: "journal", Value: result.JournalPath}, {Name: "file_bytes", Value: result.FileBytes}, {Name: "compacted_bytes", Value: result.CompactedBytes}, {Name: "reclaimable_bytes", Value: result.ReclaimableBytes}, {Name: "txid", Value: result.TxID}, {Name: "buckets", Value: result.Buckets}, {Name: "keys", Value: result.Keys}, {Name: "shared_lock_ms", Value: result.SharedLockMS}, {Name: "offline_ms", Value: result.OfflineMS}, {Name: "exclusive_lock_ms", Value: result.ExclusiveLockMS}, {Name: "attempts", Value: result.Attempts}}}}
	actions := []output.NextAction{}
	warnings := []output.Warning{}
	if result.Applied {
		lines = append(lines, output.Line{Lead: "backup", Fields: []output.Field{{Name: "path", Value: result.BackupPath}}})
		warnings = append(warnings, output.Warning{Code: "compaction_backup_retained", Message: "the pre-compaction backup keeps the old journal's blocks until you delete it"})
		if result.ExclusiveLockMS > 10_000 {
			warnings = append(warnings, output.Warning{Code: "compaction_exclusive_lock_long", Message: "the write-back held the journal lock longer than 10s; clients that waited past their lock budget reported journal_busy and can retry"})
		}
	} else {
		actions = append(actions, output.NextAction{Label: "Compact the journal in place", Argv: scope, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"no agentctl writer commits for about offline_ms, or the apply is refused with the journal unchanged", "the write-back holds the exclusive lock for seconds per GiB of compacted_bytes; run it in a quiet window"}})
	}
	if err := renderer.Success(output.Success{Result: result, Warnings: warnings, Lines: lines, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}
