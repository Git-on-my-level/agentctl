package main

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/admission"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
)

const hostLoadBucket = "host-load"

func (a *app) hostLoadWait() *model.HostLoadWait {
	if a.load5 == nil {
		return nil
	}
	threshold := float64(runtime.NumCPU()) * route.BusyLoadPerCPU
	if load := a.load5(); load >= threshold {
		return &model.HostLoadWait{Load5: load, ReleaseBelow: threshold, PollIntervalMS: admission.PollInterval.Milliseconds()}
	}
	return nil
}

func keepReason(raw string) (string, *output.Error) {
	reason := strings.TrimSpace(raw)
	if strings.HasPrefix(reason, "--") || !model.ValidKeepLocalReason(reason) {
		return "", output.NewError(output.CodeUsage, "--keep-local requires a nonempty single-line reason of at most 256 bytes", false)
	}
	return reason, nil
}

func cloudAdapter(name string) bool {
	return launchrecipe.CloudLaunch(name) || name == "devin-cloud"
}

// Work and state are explicit inputs. Never infer permission to export a task
// from a prompt, an executable name, or a lack of local changes.
func portableWork(work, state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), route.DefaultResolveState) && !hostBound(work)
}

func hostBound(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "prod_ro", "gcloud", "gh", "macos_xcode", "desktop_e2e", "local_dirty":
		return true
	}
	return false
}

// Automatic placement uses local evidence only, including in --plan. Require
// this exact branch tip on origin and reject unstaged, staged and untracked work.
func checkPublishedCheckout(ctx context.Context, cwd string) *output.Error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status, err := gitRead(ctx, cwd, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil || status != "" {
		return delegateError(output.CodeCapabilityUnavailable, "load_checkout_not_clean", "automatic offload requires a verified clean Git checkout; use --keep-local <reason> for local work")
	}
	branch, err := gitRead(ctx, cwd, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err == nil && branch != "" {
		tips, err := gitRead(ctx, cwd, "rev-parse", "HEAD", "refs/remotes/origin/"+branch)
		if hashes := strings.Fields(tips); err == nil && len(hashes) == 2 && hashes[0] == hashes[1] {
			return nil
		}
	}
	return delegateError(output.CodeCapabilityUnavailable, "load_checkout_unpublished", "automatic offload requires HEAD to match the origin tracking ref for this branch; push it or use --keep-local <reason>")
}

// A typed run opts into replacing local argv with the work pool's reviewed
// cloud recipe. Only the separately supplied prompt crosses that boundary.
func (a *app) spillRun(ctx context.Context, renderer output.Renderer, c common, opts runOptions, cwd string, prompt *promptPayload) *output.Error {
	if prompt == nil || len(bytes.TrimSpace(prompt.Bytes)) == 0 || prompt.Delivery == "stream" || c.contextFile != "" || opts.taskContractFile != "" {
		return delegateError(output.CodeCapabilityUnavailable, "load_cloud_input_unavailable", "automatic offload needs a separate task prompt without local context, stream delivery or task contract; use --keep-local <reason> to retain native argv")
	}
	if opts.executionID.IsZero() {
		id, err := fanoutExecutionID("")
		if err != nil {
			return output.Wrap(output.CodeInternal, "allocate cloud execution ID", false, err)
		}
		opts.executionID = id
	}
	work := opts.work
	if work == "" {
		work = "coding"
	}
	request := delegation.Request{SchemaVersion: 1, RequestKey: opts.executionID.String(), Selector: delegation.Selector{Work: work, State: route.DefaultResolveState}}
	d := delegateOptions{cwd: cwd, authority: "native", plan: opts.plan, labels: opts.labels, timeout: opts.timeout, spill: &opts}
	return a.executeDelegate(ctx, renderer, c, nil, d, request, nil, prompt)
}

func rawLoadEligible(opts runOptions) bool {
	if _, err := launchrecipe.CanonicalHarness(opts.adapter); err != nil || opts.delegation != nil || !portableWork(opts.work, opts.state) {
		return false
	}
	switch filepath.Base(opts.argv[0]) {
	case "gh", "gcloud":
		return false
	}
	return true
}

// Key the caller's intent before choosing a host so a load change cannot
// re-launch the same run with a different recipe.
func loadRunMutation(opts runOptions, prompt *promptPayload, contract *taskContractPayload) (*contracts.MutationKey, *output.Error) {
	digest, err := mutationDigest(opts.adapter, opts.cwd, opts.argv, opts.labels, opts.noStoreResult, prompt, contract)
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "digest run inputs", false, err)
	}
	digest, err = digestJSON([]string{digest, opts.work, opts.state, opts.keepLocal})
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "digest admission inputs", false, err)
	}
	return &contracts.MutationKey{Scope: "execution:run", Key: opts.idempotencyKey, InputDigest: digest}, nil
}

func hostAdmission() *model.ProviderAdmission {
	return &model.ProviderAdmission{Bucket: hostLoadBucket, Priority: "background", Phase: "planned"}
}
