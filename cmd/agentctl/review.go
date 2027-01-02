package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

const reviewTimeout = 15 * time.Minute

func reviewDelegate(opts delegateOptions, selector delegation.Selector) bool {
	if opts.spill != nil {
		return false
	}
	if selector.Pool == "review" {
		return true
	}
	if selector.Model == "" {
		return false
	}
	for _, label := range opts.labels {
		if label == "review" || strings.HasSuffix(label, "-review") {
			return true
		}
	}
	return false
}

// Automatic continuations have their own instructions and request digests.
// Keep the original review input in memory for a possible fresh session.
type reviewInput struct {
	prompt        *promptPayload
	requestSHA256 string
}

// Reuse the admitted recipe and in-memory prompt. A failed process may have
// produced no usable session. Never resolve a new target or resume that session.
func (a *app) retryReview(ctx context.Context, c common, source model.Execution, original *reviewInput, launched *bool) *output.Error {
	binding := *source.Delegation
	binding.Continuation = nil
	binding.RequestSHA256 = original.requestSHA256
	plan := *binding.NativePlan
	plan.Argv = append([]string(nil), plan.Recipe()...)
	binding.NativePlan = &plan
	binding.RequestKey = "agentctl-review/" + source.ID.String()
	mutation := contracts.MutationKey{
		Scope:       "execution:opencode-recovery",
		Key:         sha256Digest([]byte(binding.RequestKey)),
		InputDigest: binding.RequestSHA256,
	}
	return a.runNativeRecovering(ctx, output.Renderer{Mode: output.JSON, Writer: io.Discard}, c, runOptions{
		recoveryLaunched: launched,
		review:           true, adapter: source.Adapter, cwd: *source.CWD, labels: source.Labels,
		argv: append([]string(nil), plan.Argv...), env: plan.Env, preparedPrompt: original.prompt,
		delegation: &binding, mutationOverride: &mutation, keepLocal: source.KeepLocalReason,
		retryOf: &source.ID, supersedes: []ids.ExecutionID{source.ID},
		recoveryClaimDeadline: source.OpenCodeRecovery.ExpiresAt,
	})
}

func reviewRecovery(source model.Execution, result adapter.Result, now time.Time) *model.OpenCodeRecovery {
	if source.Authority != model.AuthorityNative || source.Adapter != "opencode" ||
		localCompletionDiagnostic(stringData(result.Data, "diagnostic_code")) ||
		result.State != adapter.StateFailed || result.Review == nil || result.Review.Cancelled || source.Delegation == nil || source.Delegation.NativePlan == nil ||
		source.CWD == nil || source.DeadlineAt == nil || !source.DeadlineAt.After(now) {
		return nil
	}
	failure := buildOutcome(source, result, now, false).Failure
	if failure == nil || failure.Code != "native_execution_failed" || failure.Kind != "unknown" ||
		(failure.Stderr != nil && failure.Stderr.Code != "unclassified") {
		return nil
	}
	switch result.Review.ProviderClass {
	case "", "provider.unknown", "unclassified", "provider.error", "provider.internal", "provider.transport", "provider.timeout":
	default:
		return nil
	}
	expires := now.Add(openCodeRecoveryAdmissionBudget)
	if source.DeadlineAt.Before(expires) {
		expires = *source.DeadlineAt
	}
	return &model.OpenCodeRecovery{Kind: model.OpenCodeReview, Attempt: 1, NotBefore: now, ExpiresAt: expires}
}

func reviewLogPath(journal string) (string, error) {
	return filepath.Abs(filepath.Join(filepath.Dir(journal), "review-"+rand.Text()+".jsonl"))
}

// OpenCode may include request bodies, tool output and credentials anywhere
// in a log line. Only copy known diagnostic phrases, never free-form fields.
var reviewMessage = regexp.MustCompile(`(?i)\b(?:` +
	`(?:connection|stream) reset by peer|upstream (?:failed|error|timeout|unavailable|disconnected|closed|reset|crashed)|` +
	`(?:request|connection|stream|provider|network|socket|fetch|read|write|handshake|operation|gateway|internal server|api|http|rate limit|service|process|worker|server|client|response|proxy|dns|tls|session|model|authentication|authorization|permission|context|deadline|transport|runtime|backend|llm) ` +
	`(?:error|failed|failure|refused|closed|reset|aborted|terminated|denied|exceeded|unavailable|timeout|timed out|interrupted|disconnected|lost|expired|not found|too large|crashed|stalled|cancelled|unreachable|unresponsive)|` +
	`failed to (?:connect|fetch|read|write|parse|decode|resolve|authenticate)|socket hang up|out of memory|heap limit|broken pipe|unexpected (?:end of (?:json input|stream|file)|eof|error)|` +
	`too many requests|bad gateway|timeout|timed out|ECONNRESET|ETIMEDOUT|ECONNREFUSED|EPIPE|ENOTFOUND|EAI_AGAIN|ENOMEM|EHOSTUNREACH|ENETUNREACH|ERR_(?:HTTP|STREAM|SOCKET|TLS|CONNECT)_TIMEOUT|HTTP [45][0-9]{2}|status(?:Code)?[=: ]+[45][0-9]{2})\b`)
var reviewDebug = regexp.MustCompile(`^(DEBUG|INFO|WARN|WARNING|ERROR|FATAL|TRACE)\s+(?:[0-9T:.+Z-]+(?:ms)?\s+)*(?:service=(session(?:\.processor|\.prompt|\.llm)?|llm|provider|server|http|config|plugin|bus|tool|opencode|default|run)\b)?`)
var reviewAction = regexp.MustCompile(`^\s+(?:event=)?(start(?:ed|ing)?|stop(?:ped|ping)?|finish(?:ed)?|retry(?:ing)?|request|response|stream|process|connect(?:ed|ing)?|disconnect(?:ed)?|load(?:ing|ed)?|init|dispose|publish|session\.(?:idle|status|error|updated)|message\.(?:updated|part\.updated))\b`)

func startReviewLog(ctx context.Context, execution model.Execution, launch *adapter.LaunchRequest) error {
	file, err := os.OpenFile(execution.ReviewLog, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	if err := encoder.Encode(map[string]any{"at": time.Now().UTC(), "execution_id": execution.ID, "deadline": execution.DeadlineAt, "retry_of": execution.RetryOf}); err != nil {
		file.Close()
		return err
	}
	var mu sync.Mutex
	remaining := 1024
	launch.ReviewEvent = func(event, message string) {
		mu.Lock()
		defer mu.Unlock()
		if remaining == 0 {
			return
		}
		record := map[string]any{"at": time.Now().UTC(), "event": event}
		if event == "stderr" {
			if fields := reviewDebug.FindStringSubmatch(message); fields != nil {
				record["level"] = fields[1]
				if fields[2] != "" {
					record["service"] = fields[2]
					if action := reviewAction.FindStringSubmatch(message[len(fields[0]):]); action != nil {
						record["action"] = action[1]
					}
				}
				if fields[1] != "ERROR" && fields[1] != "FATAL" && fields[1] != "WARN" && fields[1] != "WARNING" {
					message = ""
				}
			}
		}
		if message != "" {
			phrases := reviewMessage.FindAllString(adapter.OpenCodeDiagnosticPrefix(message), 4)
			if len(phrases) > 0 {
				record["message"] = strings.Join(phrases, " ")
			} else {
				record["message"] = "[REDACTED]"
			}
		}
		remaining--
		if remaining == 0 {
			record["truncated"] = true
		}
		// Encode writes directly to the file, even if the owner never reaches exit.
		_ = encoder.Encode(record)
	}

	launch.ReviewExit = func(stream adapter.ReviewDiagnostics) {
		mu.Lock()
		defer mu.Unlock()
		remaining = 0
		if file == nil {
			return
		}
		defer func() { file = nil }()
		defer file.Close()
		reason := "process_exit"
		switch ctx.Err() {
		case context.Canceled:
			reason = "cancelled"
		case context.DeadlineExceeded:
			reason = "deadline"
		}
		_ = encoder.Encode(map[string]any{"at": time.Now().UTC(), "reason": reason, "stream": stream})
	}
	return nil
}
