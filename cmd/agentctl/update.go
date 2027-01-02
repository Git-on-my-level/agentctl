package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/portableasset"
	"github.com/Git-on-my-level/agentctl/internal/skillpack"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/updatecheck"
	"github.com/Git-on-my-level/agentctl/scripts"
)

func startUpdateWorker(c common) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	command := updateWorkerCommand(executable, c)
	command.Stdin, command.Stdout, command.Stderr = nil, nil, nil
	command.Env = os.Environ()
	prepareDetachedCommand(command)
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

func updateWorkerCommand(executable string, c common) *exec.Cmd {
	args := []string{"_update-worker"}
	if c.configPath != "" {
		args = append(args, "--config", c.configPath)
	}
	return exec.Command(executable, args...)
}

// The packaged installer calls this only after committing the executable and
// its manifest. It is silent because installer stdout has its own contract.
func (a *app) updateInstalled(args []string) int {
	if len(args) != 0 {
		return 2
	}
	statePath, _, err := updatecheck.DefaultPaths(a.getenv)
	if err == nil {
		err = updatecheck.ReconcileInstalledVersion(statePath, version)
	}
	if err != nil {
		_, _ = fmt.Fprintln(a.stderr, "agentctl: installed version state reconciliation failed")
		return 1
	}
	return 0
}

// A running release asks a staged candidate this before replacing the binary.
func (a *app) journalCompat(args []string) int {
	if len(args) != 0 {
		return 2
	}
	_, _ = fmt.Fprintf(a.stdout, "{\"journal_compat_epoch\":%d}\n", store.CompatEpoch)
	return 0
}

// Self-updates invoke this on the already signature-verified candidate binary
// so installation executes only installer scripts sealed inside the signed
// binary rather than unauthenticated shell scripts from the release archive.
func (a *app) installSelf(ctx context.Context, args []string) int {
	var prefix, name string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--prefix":
			if i+1 >= len(args) {
				_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
				_, _ = fmt.Fprintln(a.stderr, "error: --prefix requires a value")
				return 2
			}
			prefix = args[i+1]
			i++
		case "--name":
			if i+1 >= len(args) {
				_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
				_, _ = fmt.Fprintln(a.stderr, "error: --name requires a value")
				return 2
			}
			name = args[i+1]
			i++
		default:
			_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
			_, _ = fmt.Fprintf(a.stderr, "error: unknown option: %s\n", args[i])
			return 2
		}
	}
	if prefix == "" || name == "" {
		_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
		_, _ = fmt.Fprintln(a.stderr, "error: --prefix and --name are required")
		return 2
	}
	selfPath, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
		_, _ = fmt.Fprintf(a.stderr, "error: resolve executable: %v\n", err)
		return 2
	}
	// Stage alongside the already-executable candidate binary rather than
	// os.TempDir(), so self-updates keep working when /tmp is mounted noexec.
	tmpDir, err := os.MkdirTemp(filepath.Dir(selfPath), ".agentctl-self-install.*")
	if err != nil {
		_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
		_, _ = fmt.Fprintf(a.stderr, "error: prepare embedded installer: %v\n", err)
		return 2
	}
	defer os.RemoveAll(tmpDir)
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
		_, _ = fmt.Fprintf(a.stderr, "error: secure embedded installer directory: %v\n", err)
		return 2
	}
	installPath := filepath.Join(tmpDir, "install.sh")
	supervisorPath := filepath.Join(tmpDir, "install-supervisor.sh")
	if err := os.WriteFile(installPath, scripts.InstallScript, 0o700); err != nil {
		_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
		_, _ = fmt.Fprintf(a.stderr, "error: write embedded install.sh: %v\n", err)
		return 2
	}
	if err := os.WriteFile(supervisorPath, scripts.InstallSupervisorScript, 0o700); err != nil {
		_, _ = fmt.Fprintln(a.stderr, "AGENTCTL_INSTALL_STAGE=validation")
		_, _ = fmt.Fprintf(a.stderr, "error: write embedded install-supervisor.sh: %v\n", err)
		return 2
	}
	cmd := exec.CommandContext(ctx, installPath, "--binary", selfPath, "--prefix", prefix, "--name", name)
	cmd.Env = append(os.Environ(), "AGENTCTL_UPDATE_MODE=off")
	cmd.Stdout = a.stdout
	cmd.Stderr = a.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
}

func (a *app) updateWorker(parent context.Context, c common) int {
	statePath, policyPath, err := updatecheck.DefaultPaths(a.getenv)
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	mode, modeErr := updatecheck.ResolveMode(policyPath, a.getenv)
	initialStatus, initialErr := updatecheck.ReadStatus(statePath, policyPath, a.getenv)
	hadPending := initialErr == nil && initialStatus.Pending != nil
	// Only the detached worker waits for draining owners or competing applies.
	// A short bounded retry also lets the spawning owner exit before the scan.
	for modeErr == nil {
		result, resumeErr := updatecheck.Resume(ctx, updatecheck.ApplyOptions{Check: updatecheck.Options{CurrentVersion: version, StatePath: statePath, Getenv: a.getenv}, OwnerIDs: a.liveOwnerIDs, JournalCompatEpoch: store.CompatEpoch}, mode)
		if result.Updated {
			return 0
		}
		var failure *updatecheck.ApplyError
		if !errors.As(resumeErr, &failure) || failure.Code != "live_owners_deferred" {
			break
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0
		case <-timer.C:
		}
		mode, modeErr = updatecheck.ResolveMode(policyPath, a.getenv)
	}

	status, statusErr := updatecheck.ReadStatus(statePath, policyPath, a.getenv)
	if modeErr == nil && mode == updatecheck.ModeAuto && !hadPending && statusErr == nil && status.Pending == nil {
		_, _ = updatecheck.Apply(ctx, updatecheck.ApplyOptions{Check: updatecheck.Options{CurrentVersion: version, StatePath: statePath, Getenv: a.getenv}, OwnerIDs: a.liveOwnerIDs, JournalCompatEpoch: store.CompatEpoch})
	}
	_, _ = a.updateSkillsAutoClean(ctx, c, false)
	return 0
}

func (a *app) updateCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	statePath, policyPath, err := updatecheck.DefaultPaths(a.getenv)
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve update state", false, err).WithDetail("update_error_code", "state_path_invalid").WithDetail("safe_cause", "update state path could not be resolved")
	}
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl update status|now [--allow-live-owners]|policy auto|notify|off", false)
	}
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return output.NewError(output.CodeUsage, "usage: agentctl update status", false)
		}
		status, err := updatecheck.ReadStatus(statePath, policyPath, a.getenv)
		if err != nil {
			return output.Wrap(output.CodeInternal, "read update status", false, err).WithDetail("update_error_code", "status_unavailable").WithDetail("safe_cause", "update status could not be read")
		}
		status = projectUpdateStatus(status, version)
		if status.Pending != nil {
			owners, scanErr := a.liveOwnerIDs()
			if scanErr == nil {
				status.Pending.WaitingOn = owners
			}
		}
		skills := a.skillsUpdateStatus(ctx, c)
		observed := map[string]any{"version": version, "bookkeeping_matches": status.InstalledVersion == version}
		if path, err := os.Executable(); err == nil {
			if digest, err := fileSHA256Digest(path); err == nil {
				observed["sha256"] = digest
			}
		}
		if skill, err := portableasset.Skill(); err == nil {
			observed["expected_portable_skill_sha256"] = skill.Digest
		}
		_ = renderer.Success(output.Success{Result: map[string]any{"binary": status, "skills": skills, "observed_binary": observed, "compatibility_actions": []output.NextAction{{Label: "Inspect installed portable skills", Argv: []string{"agentctl", "bootstrap", "status"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}, {Label: "Inspect running supervisor", Argv: []string{"agentctl", "supervisor", "status"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}}}, Lines: []output.Line{{Lead: "update.binary", Fields: []output.Field{{Name: "pending", Value: status.Pending}, {Name: "mode", Value: status.Mode}, {Name: "update_check", Value: status.UpdateCheck}, {Name: "checked_on", Value: status.CheckedOn}, {Name: "latest_version", Value: status.LatestVersion}, {Name: "installed_version", Value: status.InstalledVersion}}}, {Lead: "update.skills", Fields: []output.Field{{Name: "policy", Value: skills["policy"]}, {Name: "configured", Value: skills["configured"]}, {Name: "checked_on", Value: skills["checked_on"]}, {Name: "healthy", Value: skills["healthy"]}, {Name: "last_attempt", Value: skills["last_attempt"]}}}}})
		return nil
	case "policy":
		if len(args) != 2 {
			return output.NewError(output.CodeUsage, "usage: agentctl update policy auto|notify|off", false)
		}
		mode := updatecheck.Mode(args[1])
		if err := updatecheck.SetMode(policyPath, mode); err != nil {
			return output.Wrap(output.CodeUsage, "set update policy", false, err)
		}
		_ = renderer.Success(output.Success{Result: map[string]any{"mode": mode, "policy_path": policyPath}, Lines: []output.Line{{Lead: "update", Fields: []output.Field{{Name: "mode", Value: mode}, {Name: "policy_path", Value: policyPath}}}}})
		return nil
	case "now":
		allowLive := len(args) == 2 && args[1] == "--allow-live-owners"
		if len(args) != 1 && !allowLive {
			return output.NewError(output.CodeUsage, "usage: agentctl update now [--allow-live-owners]", false)
		}
		result, err := updatecheck.Apply(ctx, updatecheck.ApplyOptions{Check: updatecheck.Options{CurrentVersion: version, StatePath: statePath, Getenv: a.getenv, Force: true}, AllowLiveOwners: allowLive, Explicit: true, OwnerIDs: a.liveOwnerIDs, JournalCompatEpoch: store.CompatEpoch})
		if err != nil {
			return mapUpdateApplyError(err)
		}
		skills, skillsErr := a.updateSkillsAutoClean(ctx, c, true)
		if skillsErr != nil {
			problem := mapSkillpackError("apply Skill Hub update", skills, skillsErr)
			if problem.Code == output.CodeInternal {
				problem.WithDetail("update_error_code", "skill_update_failed").WithDetail("safe_cause", "optional skill update failed")
			}
			return problem
		}
		applied := map[string]any{"binary": result, "skills": skills}
		if len(skills.Pruned) != 0 {
			applied["skills_pruned"] = skills.Pruned
		}
		_ = renderer.Success(output.Success{Result: applied, Lines: append([]output.Line{{Lead: "update.binary", Fields: []output.Field{{Name: "current_version", Value: result.CurrentVersion}, {Name: "installed_version", Value: result.InstalledVersion}, {Name: "updated", Value: result.Updated}}}, {Lead: "update.skills", Fields: []output.Field{{Name: "healthy", Value: skills.Healthy}, {Name: "applied", Value: skills.Applied}, {Name: "conflicts", Value: skills.Conflicts}}}}, prunedLines(skills.Pruned)...)})
		return nil
	default:
		return output.NewError(output.CodeUsage, "usage: agentctl update status|now [--allow-live-owners]|policy auto|notify|off", false)
	}
}

func projectUpdateStatus(status updatecheck.Status, current string) updatecheck.Status {
	if !updatecheck.DevBuildVersion(current) {
		return status
	}
	status.LatestVersion = ""
	status.UpdateCheck = "skipped_dev_build"
	return status
}

func mapUpdateApplyError(err error) *output.Error {
	var applyError *updatecheck.ApplyError
	if errors.As(err, &applyError) {
		code := output.CodeConflict
		if applyError.Code == "release_check_failed" || applyError.Code == "checksum_download_failed" || applyError.Code == "archive_download_failed" {
			code = output.CodeDependencyUnavailable
		}
		return output.Wrap(code, "apply agentctl update", applyError.Retryable, err).
			WithDetail("update_error_code", applyError.Code).
			WithDetail("safe_cause", applyError.SafeCause).
			WithDetail("stage", applyError.Stage).
			WithDetail("upstream_exit_code", applyError.ExitCode).
			WithActions(output.NextAction{Label: "Inspect update state", Argv: []string{"agentctl", "update", "status"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	return output.Wrap(output.CodeInternal, "apply agentctl update", false, err).
		WithDetail("update_error_code", "unexpected_update_failure").
		WithDetail("safe_cause", "update failed without a classified cause")
}

func (a *app) skillsUpdateStatus(ctx context.Context, c common) map[string]any {
	result := map[string]any{"configured": false, "policy": "unconfigured", "healthy": false}
	path, err := configPath(c)
	if err != nil {
		result["error"] = err.Error()
		return result
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Skills == nil {
		if err != nil {
			result["error"] = err.Error()
		}
		return result
	}
	result["policy"] = cfg.Skills.UpdatePolicy
	home, err := os.UserHomeDir()
	if err != nil {
		result["error"] = err.Error()
		return result
	}
	selection := skillpack.HubSelection{Remote: cfg.Skills.Source.Remote, Ref: cfg.Skills.Source.Ref, ManifestPath: cfg.Skills.Source.ManifestPath}
	status, err := skillpack.HubSourceStatusReadOnly(ctx, home, selection)
	if err != nil {
		result["error"] = err.Error()
		return result
	}
	healthy := status.InSync
	result["configured"], result["checked_on"], result["commit"], result["drift"] = status.Configured, status.CheckedOn, status.AppliedCommit, status.Drift
	if attempt, attemptErr := skillpack.ReadUpdateAttempt(home); attemptErr != nil {
		result["last_attempt_error"] = attemptErr.Error()
	} else if attempt != nil {
		result["last_attempt"] = attempt
		matchesSelection := attempt.SelectionDigest == skillSelectionDigest(status.Selection)
		if attempt.SelectionDigest != "" {
			result["last_attempt_matches_selection"] = matchesSelection
		}
		if attempt.SelectionDigest == "" || matchesSelection {
			healthy = healthy && attempt.Succeeded
		}
	}
	if status.InSync && status.Configured {
		detected, problem := parseBootstrapHarnesses(home, "", "", a.getenv)
		if problem != nil {
			result["healthy"], result["error"] = false, problem.Message
			return result
		}
		report, planErr := skillpack.Plan(skillpack.Options{Source: skillpack.SourceFromHubStatus(status), Home: home, DetectedHarnesses: detected})
		if planErr != nil {
			result["healthy"], result["error"] = false, planErr.Error()
			return result
		}
		healthy = healthy && report.Healthy
		result["conflicts"], result["changed"], result["unsupported"] = report.Conflicts, report.Changed, report.Unsupported
	}
	result["healthy"] = healthy
	return result
}

func (a *app) skillsAutoDue(c common) bool {
	path, err := configPath(c)
	if err != nil {
		return false
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Skills == nil || cfg.Skills.UpdatePolicy != "auto-clean" {
		return false
	}
	home, err := os.UserHomeDir()
	return err == nil && skillpack.HubUpdateDue(home, a.currentTime())
}

func (a *app) updateSkillsAutoClean(ctx context.Context, c common, force bool) (skillpack.Report, error) {
	path, err := configPath(c)
	if err != nil {
		return skillpack.Report{}, err
	}
	cfg, err := config.Load(path)
	// Binary-only installations need no Skill Hub selection. An explicitly
	// selected missing config remains an error, as do malformed or unsafe files.
	if errors.Is(err, config.ErrNotFound) && c.configPath == "" && strings.TrimSpace(os.Getenv("AGENTCTL_CONFIG")) == "" {
		return skillpack.Report{}, nil
	}
	if err != nil || cfg.Skills == nil || cfg.Skills.UpdatePolicy != "auto-clean" {
		return skillpack.Report{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return skillpack.Report{}, err
	}
	if !force && !skillpack.HubUpdateDue(home, a.currentTime()) {
		return skillpack.Report{}, nil
	}
	selection := skillpack.HubSelection{Remote: cfg.Skills.Source.Remote, Ref: cfg.Skills.Source.Ref, ManifestPath: cfg.Skills.Source.ManifestPath}
	report, err := a.applySkillsAutoClean(ctx, home, selection)
	a.recordSkillsUpdateAttempt(ctx, home, selection, force, report, err)
	return report, err
}

func (a *app) applySkillsAutoClean(ctx context.Context, home string, selection skillpack.HubSelection) (skillpack.Report, error) {
	detected, problem := parseBootstrapHarnesses(home, "", "", a.getenv)
	if problem != nil {
		return skillpack.Report{}, fmt.Errorf("detect skill harnesses: %s", problem.Message)
	}
	updated, err := skillpack.UpdateHubSource(ctx, home, selection, a.currentTime())
	if err != nil {
		return skillpack.Report{}, err
	}
	return skillpack.ReconcileAutoClean(skillpack.Options{Source: skillpack.SourceFromHubStatus(updated.Status), Home: home, DetectedHarnesses: detected, AutoPruneRetired: true, Now: a.currentTime()})
}

// recordSkillsUpdateAttempt makes the daily worker's outcome durable. The
// worker has no terminal, so an unrecorded failure is invisible: a drifted
// cache once refused every update for a day while nothing said so. Recording
// is best effort and never changes the update result.
func (a *app) recordSkillsUpdateAttempt(ctx context.Context, home string, selection skillpack.HubSelection, explicit bool, report skillpack.Report, err error) {
	attempt := skillpack.UpdateAttempt{AttemptedAt: a.currentTime(), Trigger: "auto", Succeeded: err == nil, Healthy: err == nil && report.Healthy, Conflicts: report.Conflicts, Pruned: report.Pruned}
	if normalized, selectionErr := skillpack.NormalizeHubSelection(selection); selectionErr == nil {
		attempt.SelectionDigest = skillSelectionDigest(normalized)
	}
	if explicit {
		attempt.Trigger = "explicit"
	}
	if err != nil {
		attempt.ErrorCode = string(mapSkillpackError("apply Skill Hub update", report, err).Code)
		attempt.Error = err.Error()
		if status, statusErr := skillpack.HubSourceStatusReadOnly(ctx, home, selection); statusErr == nil {
			attempt.Drift = status.Drift
		}
	}
	_ = skillpack.RecordUpdateAttempt(home, attempt)
}

func skillSelectionDigest(selection skillpack.HubSelection) string {
	// Normalized selections cannot contain NUL, so it separates the fields unambiguously.
	return sha256Digest([]byte(selection.Remote + "\x00" + selection.Ref + "\x00" + selection.ManifestPath))
}

func fileSHA256Digest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (a *app) liveOwnerIDs() ([]string, error) {
	if a.liveOwners != nil {
		return a.liveOwners()
	}
	return liveOwnerProcessIDs()
}

// Called after work releases its journal and ownership. The no-pending path
// only reads local state; downloads and drain/lock waits belong to the worker.
func (a *app) resumePendingUpdate(c common) {
	statePath, policyPath, err := updatecheck.DefaultPaths(a.getenv)
	if err != nil {
		return
	}
	status, err := updatecheck.ReadStatus(statePath, policyPath, a.getenv)
	if err != nil || status.Pending == nil || status.Mode == updatecheck.ModeOff || (status.Mode != updatecheck.ModeAuto && !status.Pending.Explicit) {
		return
	}
	start := a.startUpdateWorker
	if start == nil {
		start = startUpdateWorker
	}
	_ = start(c)
}
