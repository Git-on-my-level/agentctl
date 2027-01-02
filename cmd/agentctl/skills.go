package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/skillpack"
)

func (a *app) skillsCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl skills plan|status|doctor|update|reconcile|prune|diff|restore|propose|source ...", false)
	}
	command := args[0]
	if command != "plan" && command != "status" && command != "doctor" && command != "update" && command != "reconcile" && command != "diff" && command != "restore" && command != "propose" && command != "prune" && command != "source" {
		return output.NewError(output.CodeUsage, "skills requires plan, status, doctor, update, reconcile, prune, diff, restore, propose, or source", false)
	}
	if c.configBundle != "" {
		return output.NewError(output.CodeUsage, "skills requires the live reviewed config and cannot use an invocation-scoped config bundle", false)
	}
	home, harnessValue, proposalRoot, expectedDigest, planOnly, apply := "", "", "", "", false, false
	skillName, start := "", 1
	if command == "source" {
		if len(args) < 2 || args[1] != "rebind" {
			return output.NewError(output.CodeUsage, "usage: agentctl skills source rebind [--plan | --apply --expected-digest sha256:...]", false)
		}
		start = 2
	}
	if command == "diff" || command == "restore" || command == "propose" {
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return output.NewError(output.CodeUsage, "skills "+command+" requires a skill name", false)
		}
		skillName, start = args[1], 2
	}
	for i := start; i < len(args); i++ {
		if args[i] == "--plan" && (command == "update" || command == "source" || command == "prune") {
			planOnly = true
			continue
		}
		if args[i] == "--apply" && (command == "restore" || command == "propose" || command == "source" || command == "prune") {
			apply = true
			continue
		}
		if args[i] != "--home" && args[i] != "--harness" && !(args[i] == "--worktree-root" && command == "propose") && !(args[i] == "--expected-digest" && (command == "source" || command == "prune")) {
			return output.NewError(output.CodeUsage, "unknown skills flag", false).WithDetail("flag", args[i])
		}
		if i+1 >= len(args) {
			return output.NewError(output.CodeUsage, args[i]+" requires a value", false)
		}
		i++
		switch args[i-1] {
		case "--home":
			home = args[i]
		case "--harness":
			harnessValue = args[i]
		case "--worktree-root":
			proposalRoot = args[i]
		case "--expected-digest":
			expectedDigest = args[i]
		}
	}
	if command == "source" {
		if planOnly && apply {
			return output.NewError(output.CodeUsage, "skills source rebind accepts --plan or --apply, not both", false)
		}
		if apply && expectedDigest == "" {
			return output.NewError(output.CodeUsage, "skills source rebind --apply requires --expected-digest", false)
		}
		if !apply {
			planOnly = true
		}
	}
	if command == "prune" {
		if planOnly && apply {
			return output.NewError(output.CodeUsage, "skills prune accepts --plan or --apply, not both", false)
		}
		if apply != (expectedDigest != "") {
			return output.NewError(output.CodeUsage, "skills prune --apply requires --expected-digest, and --expected-digest requires --apply", false)
		}
	}
	requestedHome := home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return output.Wrap(output.CodeDependencyUnavailable, "resolve home directory", false, err)
		}
	}
	if !filepath.IsAbs(home) {
		return output.NewError(output.CodeUsage, "skills home must be an absolute path", false).WithDetail("home", home)
	}
	home, err := filepath.Abs(filepath.Clean(home))
	if err != nil {
		return output.Wrap(output.CodeUsage, "resolve skills home", false, err)
	}
	detected, problem := parseBootstrapHarnesses(home, harnessValue, "", a.getenv)
	if problem != nil {
		return problem
	}
	path, err := configPath(c)
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve config path", false, err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return mapConfigError("load skill selection", err)
	}
	if cfg.Skills == nil {
		return output.NewError(output.CodeCapabilityUnavailable, "config does not select a Skill Hub pack", false).
			WithActions(output.NextAction{Label: "Add a reviewed Skill Hub selection to config", Argv: []string{"agentctl", "help", "skills"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	selection := skillpack.HubSelection{Remote: cfg.Skills.Source.Remote, Ref: cfg.Skills.Source.Ref, ManifestPath: cfg.Skills.Source.ManifestPath}
	hubStatus, err := skillpack.HubSourceStatusReadOnly(ctx, home, selection)
	if err != nil {
		return mapSkillpackError("inspect Skill Hub source", skillpack.Report{}, err)
	}
	if command == "source" {
		return a.rebindSkillSource(ctx, renderer, home, selection, planOnly, expectedDigest)
	}
	if command == "update" && planOnly {
		result := map[string]any{"operation": "update", "source": selection, "configured": hubStatus.Configured, "in_sync": hubStatus.InSync, "network_access": false, "apply_network_access": true, "apply_mutates": true, "update_policy": cfg.Skills.UpdatePolicy}
		return renderSkillResult(renderer, "skills.update.plan", result, nil, []output.Field{{Name: "configured", Value: hubStatus.Configured}, {Name: "in_sync", Value: hubStatus.InSync}, {Name: "policy", Value: cfg.Skills.UpdatePolicy}})
	}
	if command == "update" {
		updated, err := skillpack.UpdateHubSource(ctx, home, selection, a.currentTime())
		if err != nil {
			a.recordSkillsUpdateAttempt(ctx, home, selection, true, skillpack.Report{}, err)
			return mapSkillpackError("update Skill Hub source", skillpack.Report{}, err)
		}
		hubStatus = updated.Status
	}
	if !hubStatus.Configured {
		return output.NewError(output.CodeCapabilityUnavailable, "Skill Hub source is not initialized on this host", false).
			WithActions(output.NextAction{Label: "Fetch and reconcile the selected Skill Hub pack", Argv: []string{"agentctl", "skills", "update"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"reviewed non-secret Skill Hub selection"}})
	}
	if !hubStatus.InSync && command == "doctor" {
		var pruneHarnesses []string
		if strings.TrimSpace(harnessValue) != "" {
			pruneHarnesses = detected
		}
		return a.skillsDoctorDrifted(renderer, home, detected, pruneHarnesses, cfg.Skills.UpdatePolicy, hubStatus)
	}
	if !hubStatus.InSync {
		problem := output.NewError(output.CodeConflict, "skills refuse a drifted Skill Hub checkout", false).WithDetail("drift", hubStatus.Drift)
		if hubStatus.RecordedSelection != nil {
			reason := skillpack.SelectionDriftReason(*hubStatus.RecordedSelection, hubStatus.Selection)
			problem.WithDetail("reason", reason).
				WithDetail("recorded_remote", hubStatus.RecordedSelection.Remote).
				WithDetail("configured_remote", hubStatus.Selection.Remote).
				WithDetail("recorded_ref", hubStatus.RecordedSelection.Ref).
				WithDetail("configured_ref", hubStatus.Selection.Ref)
			if reason == "remote_changed" {
				problem.WithActions(output.NextAction{Label: "Plan a Skill Hub remote rebind", Argv: []string{"agentctl", "skills", "source", "rebind", "--plan"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"the new remote must contain the pinned commit"}})
			}
		}
		return problem
	}
	if proposalRoot == "" {
		proposalRoot = strings.TrimSpace(a.getenv("AGENTCTL_SKILL_PROPOSAL_ROOT"))
	}
	options := skillpack.Options{Source: skillpack.SourceFromHubStatus(hubStatus), Home: home, DetectedHarnesses: detected, ProposalRoot: proposalRoot}
	if strings.TrimSpace(harnessValue) != "" {
		options.PruneHarnesses = detected
	}
	if command == "prune" {
		scope := []string{}
		if len(options.PruneHarnesses) != 0 {
			scope = append(scope, "--harness", strings.Join(options.PruneHarnesses, ","))
		}
		if requestedHome != "" {
			scope = append(scope, "--home", home)
		}
		return a.pruneSkills(renderer, options, scope, apply, expectedDigest)
	}
	if command == "diff" {
		review, err := skillpack.ReviewDrift(options, skillName, harnessValue)
		if err != nil {
			return mapSkillpackError("review managed skill drift", skillpack.Report{}, err)
		}
		scope := []string{}
		if harnessValue != "" {
			scope = append(scope, "--harness", harnessValue)
		}
		actions := []output.NextAction{{Label: "Prepare a Skill Hub proposal", Argv: append([]string{"agentctl", "skills", "propose", skillName}, scope...), Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"review the changed-file inventory"}}, {Label: "Plan restoration from Skill Hub", Argv: append([]string{"agentctl", "skills", "restore", skillName}, scope...), Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"confirm the local edits are obsolete"}}}
		return renderSkillResult(renderer, "skills.diff", review, actions, []output.Field{{Name: "skill", Value: skillName}, {Name: "destination", Value: review.Destination}, {Name: "files", Value: len(review.Files)}})
	}
	if command == "restore" {
		result, err := skillpack.RestoreDrift(options, skillName, harnessValue, apply, a.currentTime())
		if err != nil {
			return mapSkillpackError("restore managed skill drift", skillpack.Report{}, err)
		}
		actions := []output.NextAction{}
		if !apply {
			argv := []string{"agentctl", "skills", "restore", skillName, "--apply"}
			if harnessValue != "" {
				argv = append(argv, "--harness", harnessValue)
			}
			actions = append(actions, output.NextAction{Label: "Back up and restore the Skill Hub version", Argv: argv, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"reviewed local drift is obsolete"}})
		}
		return renderSkillResult(renderer, "skills.restore", result, actions, []output.Field{{Name: "skill", Value: skillName}, {Name: "applied", Value: result.Applied}, {Name: "backup", Value: result.BackupPath}})
	}
	if command == "propose" {
		result, err := skillpack.ProposeDrift(ctx, config.NativeSourceGit{}, options, skillName, harnessValue, apply, a.currentTime())
		if err != nil {
			return mapSkillpackError("prepare Skill Hub proposal", skillpack.Report{}, err)
		}
		actions := []output.NextAction{}
		if !apply {
			argv := []string{"agentctl", "skills", "propose", skillName, "--apply"}
			if harnessValue != "" {
				argv = append(argv, "--harness", harnessValue)
			}
			actions = append(actions, output.NextAction{Label: "Create a local review branch and worktree", Argv: argv, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"local edits should be proposed to Skill Hub", "publishing remains a separate Git or PR action"}})
		}
		return renderSkillResult(renderer, "skills.propose", result, actions, []output.Field{{Name: "skill", Value: skillName}, {Name: "applied", Value: result.Applied}, {Name: "branch", Value: result.Branch}, {Name: "worktree", Value: result.WorktreePath}})
	}
	var report skillpack.Report
	if command == "reconcile" {
		report, err = skillpack.Reconcile(options)
	} else if command == "update" {
		// The manual policy leaves retired copies to the plan-bound prune.
		options.AutoPruneRetired, options.Now = cfg.Skills.UpdatePolicy == "auto-clean", a.currentTime()
		report, err = skillpack.ReconcileAutoClean(options)
		a.recordSkillsUpdateAttempt(ctx, home, selection, true, report, err)
	} else {
		report, err = skillpack.Plan(options)
	}
	if err != nil {
		return mapSkillpackError("evaluate managed Skill Hub pack", report, err)
	}
	lines := skillReportLines("skills."+command, report)
	actions := []output.NextAction{}
	if command != "reconcile" && command != "update" && report.Healthy && report.Changed > 0 {
		argv := []string{"agentctl", "skills", "reconcile"}
		if harnessValue != "" {
			argv = append(argv, "--harness", strings.TrimSpace(harnessValue))
		}
		actions = append(actions, output.NextAction{Label: "Reconcile pinned Skill Hub skills", Argv: argv, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"review the plan actions"}})
	}
	for _, action := range report.Actions {
		if action.State != "drifted" {
			continue
		}
		argv := []string{"agentctl", "skills", "diff", action.Skill}
		if len(action.Harnesses) == 1 {
			argv = append(argv, "--harness", action.Harnesses[0])
		}
		actions = append(actions, output.NextAction{Label: "Review preserved local skill " + action.Skill, Argv: argv, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"decide whether to restore or propose the local edits"}})
	}
	result := map[string]any{"source": hubStatus, "update_policy": cfg.Skills.UpdatePolicy, "report": report}
	if len(report.Pruned) != 0 {
		result["pruned"] = report.Pruned
		lines = append(lines, prunedLines(report.Pruned)...)
	}
	if command == "doctor" {
		found, findingLines := attachRetiredInstalled(result, options)
		if found {
			report.Healthy = false
			result["report"] = report
			lines = append(skillReportLines("skills.doctor", report), findingLines...)
			actions = append(actions, output.NextAction{Label: "Plan pruning of retired skills", Argv: []string{"agentctl", "skills", "prune", "--plan"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
		} else {
			lines = append(lines, findingLines...)
		}
		lines = append(lines, attachLastUpdateAttempt(result, home)...)
	}
	if err := renderer.Success(output.Success{Result: result, Lines: lines, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

// skillsDoctorDrifted reports checkout drift as a finding beside the per-skill
// table instead of refusing. Doctor is diagnostic: a refusal hid every skill's
// state exactly when the operator most needed it. Mutating commands still
// refuse a drifted checkout.
func (a *app) skillsDoctorDrifted(renderer output.Renderer, home string, detected, pruneHarnesses []string, policy string, hubStatus skillpack.HubStatus) *output.Error {
	drift := map[string]any{"drift": hubStatus.Drift, "applied_commit": hubStatus.AppliedCommit, "checkout_commit": hubStatus.CheckoutCommit, "checkout_clean": hubStatus.CheckoutClean, "skills_evaluated": false}
	checkoutStatus := hubStatus
	if hubStatus.RecordedSelection != nil {
		drift["reason"] = skillpack.SelectionDriftReason(*hubStatus.RecordedSelection, hubStatus.Selection)
		drift["configured_selection"] = hubStatus.Selection
		drift["recorded_selection"] = *hubStatus.RecordedSelection
		checkoutStatus.Selection = *hubStatus.RecordedSelection
	}
	report, evaluated := skillpack.Report{}, skillpack.Options{}
	// The installed copies are judged against the tree that is actually on
	// disk, which is the checkout HEAD, and the result says so.
	if hubStatus.CheckoutCommit != "" {
		source := skillpack.SourceFromHubStatus(checkoutStatus)
		source.Commit = hubStatus.CheckoutCommit
		evaluated = skillpack.Options{Source: source, Home: home, DetectedHarnesses: detected, PruneHarnesses: pruneHarnesses}
		planned, err := skillpack.Plan(evaluated)
		if err == nil {
			report = planned
			drift["skills_evaluated"], drift["evaluated_commit"] = true, hubStatus.CheckoutCommit
			if !hubStatus.CheckoutClean {
				drift["evaluated_tree"] = "dirty_checkout"
			}
		} else {
			drift["evaluation_error"] = err.Error()
		}
	}
	report.Healthy = false
	actions := []output.NextAction{}
	if len(hubStatus.Drift) == 1 && hubStatus.Drift[0] == "checkout_revision" && hubStatus.CheckoutClean && hubStatus.AppliedCommit != "" {
		actions = append(actions, output.NextAction{Label: "Return the derived Skill Hub cache to its recorded commit, then run agentctl skills update", Argv: []string{"git", "-C", hubStatus.CheckoutPath, "checkout", "--quiet", "--detach", hubStatus.AppliedCommit}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"something other than agentctl moved the cache checkout", "the checkout has no local edits"}})
	}
	if hubStatus.RecordedSelection != nil && drift["reason"] == "remote_changed" {
		actions = append(actions, output.NextAction{Label: "Plan a Skill Hub remote rebind", Argv: []string{"agentctl", "skills", "source", "rebind", "--plan"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"the new remote must contain the pinned commit"}})
	}
	result := map[string]any{"source": hubStatus, "update_policy": policy, "hub_drift": drift}
	lines := []output.Line{}
	if drift["skills_evaluated"] == true {
		result["report"] = report
		lines = skillReportLines("skills.doctor", report)
		_, findingLines := attachRetiredInstalled(result, evaluated)
		lines = append(lines, findingLines...)
	}
	lines = append(lines, output.Line{Lead: "skills.hub_drift", Fields: []output.Field{{Name: "drift", Value: hubStatus.Drift}, {Name: "applied_commit", Value: hubStatus.AppliedCommit}, {Name: "checkout_commit", Value: hubStatus.CheckoutCommit}, {Name: "skills_evaluated", Value: drift["skills_evaluated"]}}})
	lines = append(lines, attachLastUpdateAttempt(result, home)...)
	if err := renderer.Success(output.Success{Result: result, Lines: lines, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

// attachRetiredInstalled adds the doctor finding for copies whose name the
// manifest retired. It reports whether any of them is agentctl-managed; an
// unmarked copy is listed but is not agentctl's to call unhealthy.
func attachRetiredInstalled(result map[string]any, options skillpack.Options) (bool, []output.Line) {
	// Multica has no local root. Dropping it must not widen an explicit scope.
	scope := slices.DeleteFunc(slices.Clone(options.PruneHarnesses), func(name string) bool { return name == "multica" })
	if len(scope) == 0 && len(options.PruneHarnesses) != 0 {
		return false, nil
	}
	options.PruneHarnesses = scope
	plan, err := skillpack.PlanPrune(options)
	if err != nil {
		result["retired_installed_error"] = err.Error()
		return false, nil
	}
	retired := slices.DeleteFunc(plan.Entries, func(entry skillpack.PruneEntry) bool { return entry.Selection != skillpack.SelectionRetired })
	if len(retired) == 0 {
		return false, nil
	}
	result["retired_installed"] = retired
	managed := slices.ContainsFunc(retired, func(entry skillpack.PruneEntry) bool { return entry.State != skillpack.PruneUnmarked })
	return managed, pruneEntryLines("skills.retired_installed", retired)
}

func pruneEntryLines(lead string, entries []skillpack.PruneEntry) []output.Line {
	lines := make([]output.Line, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, output.Line{Lead: lead, Fields: []output.Field{{Name: "name", Value: entry.Skill}, {Name: "selection", Value: entry.Selection}, {Name: "state", Value: entry.State}, {Name: "harnesses", Value: entry.Harnesses}, {Name: "destination", Value: entry.Destination}}})
	}
	return lines
}

func prunedLines(pruned []skillpack.PrunedCopy) []output.Line {
	lines := make([]output.Line, 0, len(pruned))
	for _, copied := range pruned {
		lines = append(lines, output.Line{Lead: "skills.pruned", Fields: []output.Field{{Name: "name", Value: copied.Skill}, {Name: "destination", Value: copied.Destination}, {Name: "backup", Value: copied.BackupPath}}})
	}
	return lines
}

// pruneSkills plans or applies a prune. scope repeats the caller's --harness
// and --home so a suggested command evaluates the same plan.
func (a *app) pruneSkills(renderer output.Renderer, options skillpack.Options, scope []string, apply bool, expectedDigest string) *output.Error {
	if apply {
		report, err := skillpack.ApplyPrune(options, expectedDigest, a.currentTime())
		if err != nil {
			problem := mapSkillpackError("apply skills prune", skillpack.Report{}, err)
			if len(report.Pruned) != 0 || report.ReceiptPath != "" {
				problem.WithDetail("pruned", report.Pruned).WithDetail("receipt_path", report.ReceiptPath)
			}
			var conflict *skillpack.PruneConflict
			if errors.As(err, &conflict) {
				problem.Message = "apply skills prune: " + conflict.Reason
				problem.WithDetail("reason", conflict.Reason)
				if conflict.Digest != "" {
					problem.WithDetail("digest", conflict.Digest)
				}
				problem.WithActions(output.NextAction{Label: "Plan the prune again", Argv: append([]string{"agentctl", "skills", "prune", "--plan"}, scope...), Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
			}
			return problem
		}
		lines := []output.Line{{Lead: "skills.prune", Fields: []output.Field{{Name: "applied", Value: report.Applied}, {Name: "reason", Value: report.Reason}, {Name: "pruned", Value: len(report.Pruned)}, {Name: "receipt", Value: report.ReceiptPath}}}}
		if err := renderer.Success(output.Success{Result: report, Lines: append(lines, prunedLines(report.Pruned)...)}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	}
	report, err := skillpack.PlanPrune(options)
	if err != nil {
		return mapSkillpackError("plan skills prune", skillpack.Report{}, err)
	}
	actions := []output.NextAction{}
	if report.Clean > 0 {
		argv := append([]string{"agentctl", "skills", "prune", "--apply", "--expected-digest", report.Digest}, scope...)
		actions = append(actions, output.NextAction{Label: "Move the clean copies to the skill backup directory", Argv: argv, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"review every clean entry, including names that only left the selection"}})
	}
	for _, entry := range report.Entries {
		if entry.State == skillpack.PruneDrifted {
			argv := []string{"agentctl", "skills", "diff", entry.Skill, "--harness", entry.Harnesses[0]}
			actions = append(actions, output.NextAction{Label: "Review preserved local skill " + entry.Skill, Argv: argv, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"decide whether to restore or propose the local edits", "a restored copy is clean and can then be pruned"}})
		}
	}
	lines := []output.Line{{Lead: "skills.prune.plan", Fields: []output.Field{{Name: "clean", Value: report.Clean}, {Name: "drifted", Value: report.Drifted}, {Name: "unmarked", Value: report.Unmarked}, {Name: "skipped", Value: len(report.Skipped)}, {Name: "digest", Value: report.Digest}}}}
	lines = append(lines, pruneEntryLines("skill", report.Entries)...)
	for _, skipped := range report.Skipped {
		lines = append(lines, output.Line{Lead: "skills.prune.skipped", Fields: []output.Field{{Name: "path", Value: skipped.Path}, {Name: "reason", Value: skipped.Reason}}})
	}
	if err := renderer.Success(output.Success{Result: report, Lines: lines, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func attachLastUpdateAttempt(result map[string]any, home string) []output.Line {
	attempt, err := skillpack.ReadUpdateAttempt(home)
	if err != nil {
		result["last_update_error"] = err.Error()
		return nil
	}
	if attempt == nil {
		return nil
	}
	result["last_update"] = attempt
	return []output.Line{{Lead: "skills.last_update", Fields: []output.Field{{Name: "attempted_at", Value: attempt.AttemptedAt}, {Name: "trigger", Value: attempt.Trigger}, {Name: "succeeded", Value: attempt.Succeeded}, {Name: "error_code", Value: attempt.ErrorCode}, {Name: "consecutive_failures", Value: attempt.ConsecutiveFailures}}}}
}

func skillReportLines(lead string, report skillpack.Report) []output.Line {
	lines := []output.Line{{Lead: lead, Fields: []output.Field{{Name: "healthy", Value: report.Healthy}, {Name: "commit", Value: report.Source.Commit}, {Name: "changed", Value: report.Changed}, {Name: "applied", Value: report.Applied}, {Name: "conflicts", Value: report.Conflicts}, {Name: "unsupported", Value: report.Unsupported}}}}
	for _, action := range report.Actions {
		lines = append(lines, output.Line{Lead: "skill", Fields: []output.Field{{Name: "name", Value: action.Skill}, {Name: "harnesses", Value: action.Harnesses}, {Name: "state", Value: action.State}, {Name: "destination", Value: action.Destination}, {Name: "changed", Value: action.Changed}}})
	}
	return lines
}

func renderSkillResult(renderer output.Renderer, lead string, result any, actions []output.NextAction, fields []output.Field) *output.Error {
	if err := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: lead, Fields: fields}}, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func (a *app) rebindSkillSource(ctx context.Context, renderer output.Renderer, home string, selection skillpack.HubSelection, planOnly bool, expectedDigest string) *output.Error {
	if planOnly {
		plan, err := skillpack.PlanHubRebind(ctx, home, selection)
		if err != nil {
			return mapSkillpackError("plan Skill Hub source rebind", skillpack.Report{}, err)
		}
		actions := []output.NextAction{}
		if plan.Applicable {
			actions = append(actions, output.NextAction{Label: "Apply the reviewed Skill Hub remote rebind", Argv: []string{"agentctl", "skills", "source", "rebind", "--apply", "--expected-digest", plan.Digest}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"the pinned commit is an ancestor of the configured ref on the new remote"}})
		}
		return renderSkillResult(renderer, "skills.source.rebind.plan", plan, actions, []output.Field{{Name: "applicable", Value: plan.Applicable}, {Name: "reason", Value: plan.Reason}, {Name: "digest", Value: plan.Digest}})
	}
	applied, err := skillpack.ApplyHubRebind(ctx, home, selection, expectedDigest, a.currentTime())
	if err != nil {
		return mapSkillpackError("apply Skill Hub source rebind", skillpack.Report{}, err)
	}
	return renderSkillResult(renderer, "skills.source.rebind", applied, nil, []output.Field{{Name: "applied", Value: applied.Applied}, {Name: "reason", Value: applied.Reason}})
}

func mapSkillpackError(operation string, report skillpack.Report, err error) *output.Error {
	code := output.CodeUsage
	if errors.Is(err, skillpack.ErrConflict) || errors.Is(err, config.ErrConflict) {
		code = output.CodeConflict
	} else if errors.Is(err, skillpack.ErrUnsupportedSchema) {
		code = output.CodeUnsupportedSchema
	} else if errors.Is(err, os.ErrNotExist) {
		code = output.CodeNotFound
	} else if errors.Is(err, os.ErrPermission) {
		code = output.CodeAuthorizationDenied
	} else if errors.Is(err, config.ErrSourceAuth) {
		code = output.CodeAuthorizationDenied
	} else if errors.Is(err, config.ErrSourceGit) {
		code = output.CodeDependencyUnavailable
	} else if !errors.Is(err, skillpack.ErrInvalidInput) {
		code = output.CodeInternal
	}
	problem := output.Wrap(code, operation, false, err)
	var selection *skillpack.SelectionConflict
	if errors.As(err, &selection) {
		problem.Message = operation + ": " + selection.Reason
		problem.WithDetail("reason", selection.Reason).
			WithDetail("recorded_remote", selection.Recorded.Remote).
			WithDetail("configured_remote", selection.Configured.Remote).
			WithDetail("recorded_ref", selection.Recorded.Ref).
			WithDetail("configured_ref", selection.Configured.Ref)
		if selection.Digest != "" {
			problem.WithDetail("digest", selection.Digest)
		}
		if selection.Reason == "remote_changed" {
			problem.WithActions(output.NextAction{Label: "Plan a Skill Hub remote rebind", Argv: []string{"agentctl", "skills", "source", "rebind", "--plan"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"the new remote must contain the pinned commit"}})
		}
	}
	if report.SchemaVersion != 0 {
		problem.WithDetail("report", report)
	}
	return problem
}
