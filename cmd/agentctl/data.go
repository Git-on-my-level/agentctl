package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

func (a *app) dataCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "data requires inventory or cleanup", false)
	}
	switch args[0] {
	case "inventory":
		if len(args) != 1 {
			return output.NewError(output.CodeUsage, "usage: agentctl data inventory", false)
		}
		return a.dataInventory(ctx, renderer, c)
	case "cleanup":
		return a.dataCleanup(ctx, renderer, c, args[1:])
	default:
		return output.NewError(output.CodeUsage, "data requires inventory or cleanup", false).WithDetail("operation", args[0])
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
	warnings := []output.Warning{{Code: "journal_not_compacted", Message: "logical bytes describe selected records; the journal file is not compacted automatically"}}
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
