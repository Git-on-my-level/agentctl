package adapter

import (
	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
)

// Diagnostic codes for a cloud launcher whose login is missing, expired or
// revoked. Both carry the launcher-scoped refresh command in Result.Data.
const (
	ClaudeCloudAuthRequired = "claude_cloud_auth_required"
	CodexCloudAuthRequired  = "codex_cloud_auth_required"
)

// CloudAuthRequiredCode names the auth diagnostic of a cloud harness, or ""
// for a harness without a checked cloud login.
func CloudAuthRequiredCode(harness string) string {
	switch harness {
	case cloudauth.ClaudeCloud:
		return ClaudeCloudAuthRequired
	case cloudauth.CodexCloud:
		return CodexCloudAuthRequired
	case cloudauth.CursorCloud:
		return CursorCloudAuthRequired
	}
	return ""
}

// cloudAuthUpgradable lists the generic cloud failure codes that stderr or
// exit-status auth evidence may sharpen into the harness's auth code.
var cloudAuthUpgradable = map[string]bool{
	"":                              true,
	"cloud_receipt_missing":         true,
	"cloud_turn_failed":             true,
	"cloud_lifecycle_dropped":       true,
	"claude_cloud_follow_up_failed": true,
}

// exitConfigError is EX_CONFIG, which both cloud CLIs return when signed out.
const exitConfigError = 78

// applyCloudAuthLocked upgrades a failed cloud launch with auth evidence to
// the harness's auth code and attaches the scoped refresh guidance. The
// guidance names only the configured launcher; it holds no credentials.
func (p *processRecord) applyCloudAuthLocked() {
	if p.result == nil || p.result.State != StateFailed || p.cancelled {
		return
	}
	authCode := CloudAuthRequiredCode(p.ref.Adapter)
	if authCode == "" {
		return
	}
	if p.result.Data == nil {
		p.result.Data = map[string]any{}
	}
	code, _ := p.result.Data["diagnostic_code"].(string)
	if code != authCode {
		evidence := p.stderrAuthRequired || (p.stderrDiagnostic != nil && p.stderrDiagnostic.Code == "authentication_required") || (p.exitCode != nil && *p.exitCode == exitConfigError)
		incompleteCodex := p.ref.Adapter == "codex-cloud" && code == "cloud_turn_incomplete"
		if !evidence || (!cloudAuthUpgradable[code] && !incompleteCodex) {
			return
		}
		p.result.Data["diagnostic_code"] = authCode
	}
	executable := ""
	if len(p.launch.Argv) > 0 {
		executable = p.launch.Argv[0]
	}
	ApplyCloudAuthGuidance(p.result, p.ref.Adapter, executable)
}

// ApplyCloudAuthGuidance records the launcher-scoped refresh command and its
// guardrail on a cloud auth failure.
func ApplyCloudAuthGuidance(result *Result, harness, executable string) {
	guidance := cloudauth.RefreshGuidance(harness, executable)
	if result.Data == nil {
		result.Data = map[string]any{}
	}
	result.Data["refresh_command"] = guidance.Command
	result.Data["refresh_argv"] = append([]string(nil), guidance.Argv...)
	result.Data["guardrail"] = guidance.Guardrail
	if guidance.IsolatedTarget != "" {
		result.Data["isolated_target"] = guidance.IsolatedTarget
	}
	if account := cloudauth.Account(harness, executable); account != "" {
		result.Data["account"] = account
	}
	result.Error = harness + " needs a fresh sign-in for this launcher's account: run `" + guidance.Command + "` interactively; " + guidance.Guardrail
	if harness == cloudauth.CursorCloud {
		result.Error = "cursor-cloud has no valid CURSOR_API_KEY for this launcher's account: replace it with `" + guidance.Command + "`; " + guidance.Guardrail
	}
}
