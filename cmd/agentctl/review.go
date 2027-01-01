package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

const reviewTimeout = 15 * time.Minute

func reviewDelegate(opts delegateOptions, modelID string) bool {
	if opts.spill != nil || modelID == "" {
		return false
	}
	for _, label := range opts.labels {
		if label == "review" || strings.HasSuffix(label, "-review") {
			return true
		}
	}
	return false
}

// Reuse the admitted recipe and in-memory prompt. A failed process may have
// produced no usable session. Never resolve a new target or resume that session.
func (a *app) retryReview(ctx context.Context, c common, source model.Execution, prompt *promptPayload) *output.Error {
	binding := *source.Delegation
	plan := binding.NativePlan
	binding.RequestKey = "agentctl-review/" + source.ID.String()
	mutation := contracts.MutationKey{
		Scope:       "execution:opencode-recovery",
		Key:         sha256Digest([]byte(binding.RequestKey)),
		InputDigest: binding.RequestSHA256,
	}
	return a.runNativeOptions(ctx, output.Renderer{Mode: output.JSON, Writer: io.Discard}, c, nil, runOptions{
		review: true, adapter: source.Adapter, cwd: *source.CWD, labels: source.Labels,
		argv: append([]string(nil), plan.Argv...), env: plan.Env, preparedPrompt: prompt,
		delegation: &binding, mutationOverride: &mutation, keepLocal: source.KeepLocalReason,
		retryOf: &source.ID, supersedes: []ids.ExecutionID{source.ID},
		recoveryClaimDeadline: source.OpenCodeRecovery.ExpiresAt,
	})
}

func reviewRecovery(source model.Execution, result adapter.Result, now time.Time) *model.OpenCodeRecovery {
	if source.Authority != model.AuthorityNative || source.Adapter != "opencode" ||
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

// Only fixed classifications, numeric observations and timestamps reach disk.
func startReviewLog(ctx context.Context, execution model.Execution) (func(adapter.ReviewDiagnostics), error) {
	file, err := os.OpenFile(execution.ReviewLog, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	encoder := json.NewEncoder(file)
	if err := encoder.Encode(map[string]any{"at": time.Now().UTC(), "execution_id": execution.ID, "deadline": execution.DeadlineAt, "retry_of": execution.RetryOf}); err != nil {
		file.Close()
		return nil, err
	}
	var once sync.Once
	return func(stream adapter.ReviewDiagnostics) {
		once.Do(func() {
			defer file.Close()
			reason := "process_exit"
			switch ctx.Err() {
			case context.Canceled:
				reason = "cancelled"
			case context.DeadlineExceeded:
				reason = "deadline"
			}
			_ = encoder.Encode(map[string]any{"at": time.Now().UTC(), "reason": reason, "stream": stream})
		})
	}, nil
}
