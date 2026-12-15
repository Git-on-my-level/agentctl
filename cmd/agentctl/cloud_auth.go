package main

import (
	"context"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

// cloudAuthTarget is the launcher a cloud launch would run and the account it
// is scoped to.
type cloudAuthTarget struct {
	harness, executable, account string
}

func cloudAuthTargetFor(harness string, binding *model.DelegationBinding) (cloudAuthTarget, bool) {
	if !cloudauth.Supported(harness) || binding == nil || binding.NativePlan == nil || len(binding.NativePlan.Argv) == 0 {
		return cloudAuthTarget{}, false
	}
	target := cloudAuthTarget{harness: harness, executable: binding.NativePlan.Argv[0]}
	if cloud := binding.NativePlan.Cloud; cloud != nil {
		target.account = cloud.Account
	}
	if target.account == "" && binding.Capacity != nil {
		target.account = binding.Capacity.Account
	}
	if target.account == "" {
		target.account = cloudauth.Account(harness, target.executable)
	}
	return target, true
}

// cloudAuthPreflight probes the chosen cloud launcher just before a real
// launch; plans never call it. A launcher that needs sign-in fails closed
// with no journaled run and no failover to another pool account. An expiring
// or unverifiable login launches with a warning: runtime classification
// still catches a real auth failure.
func (a *app) cloudAuthPreflight(ctx context.Context, harness, cwd string, binding *model.DelegationBinding) ([]output.Warning, *output.Error) {
	target, ok := cloudAuthTargetFor(harness, binding)
	if !ok {
		return nil, nil
	}
	check := cloudauth.ProbeInDir(ctx, target.harness, target.executable, cwd, a.now().UTC())
	guidance := cloudauth.RefreshGuidance(target.harness, target.executable)
	switch check.Status {
	case cloudauth.StatusAuthRequired:
		return nil, cloudAuthRequiredError(target, check, guidance)
	case cloudauth.StatusExpiringSoon:
		details := cloudAuthDetails(target, check, guidance)
		return []output.Warning{{Code: "cloud_auth_expiring_soon", Message: target.harness + " login for this launcher expires within 7 days; refresh it with the launcher-scoped command", Details: details}}, nil
	case cloudauth.StatusUnverified:
		details := cloudAuthDetails(target, check, guidance)
		return []output.Warning{{Code: "cloud_auth_unverified", Message: target.harness + " login could not be verified before launch; launching anyway", Details: details}}, nil
	}
	return nil, nil
}

func cloudAuthDetails(target cloudAuthTarget, check cloudauth.Check, guidance cloudauth.Guidance) map[string]any {
	details := map[string]any{"harness": target.harness, "executable": target.executable, "auth_state": check.Status,
		"refresh_command": guidance.Command, "refresh_argv": guidance.Argv, "guardrail": guidance.Guardrail}
	if target.account != "" {
		details["account"] = target.account
	}
	if check.Reason != "" {
		details["reason"] = check.Reason
	}
	if check.AuthMethod != "" {
		details["auth_method"] = check.AuthMethod
	}
	if check.ExpiresAt != nil {
		details["expires_at"] = check.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if guidance.IsolatedTarget != "" {
		details["isolated_target"] = guidance.IsolatedTarget
	}
	return details
}

func cloudAuthRefreshAction(guidance cloudauth.Guidance) output.NextAction {
	if len(guidance.Argv) == 0 {
		// cursor-cloud without a launcher: the key belongs in agentctl's
		// environment, which no command here can set.
		return output.NextAction{Label: "Provide CURSOR_API_KEY to agentctl, or configure the account launcher as the cursor-cloud executable", Argv: []string{"agentctl", "help", "delegate"}, SideEffectClass: output.ReadOnly,
			Preconditions: []string{"a Cursor user API key created by the account owner"}}
	}
	return output.NextAction{Label: "Sign the launcher's own account in again (interactive; never copy credentials)", Argv: append([]string{}, guidance.Argv...), Mutates: true,
		SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"interactive sign-in by the account owner"}}
}

func cloudAuthRequiredError(target cloudAuthTarget, check cloudauth.Check, guidance cloudauth.Guidance) *output.Error {
	code := adapter.CloudAuthRequiredCode(target.harness)
	message := target.harness + " launcher needs a fresh sign-in; nothing was launched and no other account was tried. Run `" + guidance.Command + "` interactively: " + guidance.Guardrail
	if target.harness == cloudauth.CursorCloud {
		message = "cursor-cloud has no valid CURSOR_API_KEY for this launcher's account; nothing was launched and no other account was tried. Replace the key with `" + guidance.Command + "`: " + guidance.Guardrail
	}
	problem := output.NewError(output.CodeAuthenticationRequired, message, false)
	problem.WithDetail("diagnostic_code", code)
	for key, value := range cloudAuthDetails(target, check, guidance) {
		problem.WithDetail(key, value)
	}
	return problem.WithActions(cloudAuthRefreshAction(guidance))
}

// withCloudAuthFailureGuidance attaches the launcher-scoped refresh command to
// a terminal cloud auth failure surfaced by --wait.
func withCloudAuthFailureGuidance(problem *output.Error, execution model.Execution) {
	view, _ := problem.Details["failure"].(*nativeFailureView)
	if view == nil || view.Code == "" || view.Code != adapter.CloudAuthRequiredCode(execution.Adapter) {
		return
	}
	target, ok := cloudAuthTargetFor(execution.Adapter, execution.Delegation)
	if !ok {
		return
	}
	guidance := cloudauth.RefreshGuidance(target.harness, target.executable)
	problem.WithDetail("diagnostic_code", view.Code)
	for key, value := range cloudAuthDetails(target, cloudauth.Check{Status: cloudauth.StatusAuthRequired}, guidance) {
		problem.WithDetail(key, value)
	}
	problem.WithActions(cloudAuthRefreshAction(guidance))
}

// cloudAuthWarnings turns each degraded doctor target into a warning.
func cloudAuthWarnings(report cloudauth.Report) []output.Warning {
	var warnings []output.Warning
	for _, entry := range report.Targets {
		code := ""
		switch entry.Status {
		case cloudauth.StatusAuthRequired:
			code = "cloud_auth_account_required"
		case cloudauth.StatusExpiringSoon:
			code = "cloud_auth_expiring_soon"
		case cloudauth.StatusUnverified:
			code = "cloud_auth_unverified"
		default:
			continue
		}
		details := map[string]any{"harness": entry.Harness, "scope": entry.Scope, "executable": entry.Executable, "status": entry.Status,
			"refresh_command": entry.RefreshCommand, "refresh_argv": entry.RefreshArgv, "guardrail": entry.Guardrail}
		for key, value := range map[string]string{"pool": entry.Pool, "account": entry.Account, "reason": entry.Reason, "auth_method": entry.AuthMethod, "isolated_target": entry.IsolatedTarget} {
			if value != "" {
				details[key] = value
			}
		}
		if entry.ExpiresAt != nil {
			details["expires_at"] = entry.ExpiresAt.UTC().Format(time.RFC3339)
		}
		warnings = append(warnings, output.Warning{Code: code, Message: entry.Harness + " launcher " + entry.Executable + " is " + entry.Status + "; refresh it with its own launcher-scoped command", Details: details})
	}
	return warnings
}

// cloudAuthActions names one refresh command per launcher that needs sign-in.
func cloudAuthActions(report cloudauth.Report) []output.NextAction {
	seen := map[string]bool{}
	var actions []output.NextAction
	for _, entry := range report.Targets {
		if entry.Status != cloudauth.StatusAuthRequired || seen[entry.RefreshCommand] || len(entry.RefreshArgv) == 0 {
			continue
		}
		seen[entry.RefreshCommand] = true
		actions = append(actions, cloudAuthRefreshAction(cloudauth.Guidance{Command: entry.RefreshCommand, Argv: entry.RefreshArgv}))
	}
	return actions
}

func cloudAuthLines(report cloudauth.Report) []output.Line {
	lines := []output.Line{{Lead: "config.cloud_auth", Fields: []output.Field{{Name: "status", Value: report.Status}, {Name: "targets", Value: len(report.Targets)}}}}
	for _, entry := range report.Targets {
		fields := []output.Field{{Name: "harness", Value: entry.Harness}, {Name: "scope", Value: entry.Scope}}
		for _, field := range []output.Field{{Name: "pool", Value: entry.Pool}, {Name: "account", Value: entry.Account}} {
			if field.Value != "" {
				fields = append(fields, field)
			}
		}
		fields = append(fields, output.Field{Name: "status", Value: entry.Status})
		if entry.Reason != "" {
			fields = append(fields, output.Field{Name: "reason", Value: entry.Reason})
		}
		if entry.ExpiresAt != nil {
			fields = append(fields, output.Field{Name: "expires_at", Value: entry.ExpiresAt.UTC().Format(time.RFC3339)})
		}
		if entry.Status != cloudauth.StatusOK {
			fields = append(fields, output.Field{Name: "refresh_command", Value: entry.RefreshCommand}, output.Field{Name: "guardrail", Value: entry.Guardrail})
		}
		lines = append(lines, output.Line{Lead: "config.cloud_auth_check", Fields: fields})
	}
	return lines
}
