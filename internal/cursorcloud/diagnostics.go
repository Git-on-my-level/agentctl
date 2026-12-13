package cursorcloud

import "errors"

// Diagnostic codes of the cursor-cloud harness. They appear in the helper's
// error and turn.failed lines and become the execution's diagnostic_code.
const (
	// DiagnosticAuthRequired: CURSOR_API_KEY is missing, invalid or revoked.
	DiagnosticAuthRequired = "cursor_cloud_auth_required"
	// DiagnosticAccessUnavailable: the key's account has no Cloud Agents API
	// access (free plan, feature off, key kind not supported).
	DiagnosticAccessUnavailable = "cursor_cloud_access_unavailable"
	// DiagnosticRepoNotConnected: Cursor cannot reach the repository through
	// the account's GitHub (or other provider) integration.
	DiagnosticRepoNotConnected = "cursor_cloud_repo_not_connected"
	// DiagnosticQuotaExhausted: the account's usage limit is spent.
	DiagnosticQuotaExhausted = "cursor_cloud_quota_exhausted"
	// DiagnosticRateLimited: the per-endpoint API budget is spent.
	DiagnosticRateLimited = "cursor_cloud_rate_limited"
	// DiagnosticModelInvalid: the model ID or params are not accepted.
	DiagnosticModelInvalid = "cursor_cloud_model_invalid"
	// DiagnosticAgentBusy: a follow-up found a run still active.
	DiagnosticAgentBusy = "cursor_cloud_agent_busy"
	// DiagnosticAgentUnavailable: the agent is gone or archived.
	DiagnosticAgentUnavailable = "cursor_cloud_agent_unavailable"
	// DiagnosticRequestInvalid: the API refused the request body.
	DiagnosticRequestInvalid = "cursor_cloud_request_invalid"
	// DiagnosticUpstreamError: transport failure or 5xx.
	DiagnosticUpstreamError = "cursor_cloud_upstream_error"
	// DiagnosticAPIError: any other API refusal.
	DiagnosticAPIError = "cursor_cloud_api_error"
	// DiagnosticRunFailed: the run ended ERROR or EXPIRED.
	DiagnosticRunFailed = "cursor_cloud_run_failed"
	// DiagnosticRunCancelled: the run ended CANCELLED.
	DiagnosticRunCancelled = "cursor_cloud_run_cancelled"
	// DiagnosticStatusUnavailable: run status could not be read for too long.
	DiagnosticStatusUnavailable = "cursor_cloud_status_unavailable"
	// DiagnosticReceiptMismatch: the API returned an agent this launch did
	// not create.
	DiagnosticReceiptMismatch = "cursor_cloud_receipt_mismatch"
	// DiagnosticFollowUpUncertain: a follow-up failed ambiguously and no new
	// run could be confirmed; the prompt may or may not have been delivered.
	DiagnosticFollowUpUncertain = "cursor_cloud_follow_up_uncertain"
)

// ExitAuthRequired is EX_CONFIG, shared with the account launchers, which
// exit 78 when their key file is missing.
const ExitAuthRequired = 78

// Classify maps an API failure to a stable diagnostic code.
func Classify(err error) string {
	var failure *APIError
	if !errors.As(err, &failure) {
		return DiagnosticAPIError
	}
	switch failure.Code {
	case "unauthorized", "api_key_not_found":
		return DiagnosticAuthRequired
	case "plan_required", "feature_unavailable", "key_not_supported", "role_forbidden", "user_required", "service_account_required", "service_accounts_not_allowed":
		return DiagnosticAccessUnavailable
	case "repository_access", "integration_not_connected", "repository_required", "pr_resolution_failed":
		return DiagnosticRepoNotConnected
	case "usage_limit_exceeded":
		return DiagnosticQuotaExhausted
	case "rate_limit_exceeded":
		return DiagnosticRateLimited
	case "invalid_model":
		return DiagnosticModelInvalid
	case "agent_busy":
		return DiagnosticAgentBusy
	case "agent_not_found", "agent_archived", "run_not_found":
		return DiagnosticAgentUnavailable
	case "validation_error", "missing_body", "invalid_branch_name", "duplicate_json_key":
		return DiagnosticRequestInvalid
	}
	switch {
	case failure.Status == 401:
		return DiagnosticAuthRequired
	case failure.Status == 429:
		return DiagnosticRateLimited
	case failure.Status == 0 || failure.Status >= 500:
		return DiagnosticUpstreamError
	}
	return DiagnosticAPIError
}

// transient reports a failure a read may retry: transport, 5xx or a rate
// limit. A spent usage limit is not transient.
func transient(err error) bool {
	var failure *APIError
	if !errors.As(err, &failure) {
		return false
	}
	return failure.Ambiguous || failure.Code == "rate_limit_exceeded" || (failure.Status == 429 && failure.Code != "usage_limit_exceeded")
}
