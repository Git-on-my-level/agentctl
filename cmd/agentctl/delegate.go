package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/anxrun"
	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/delegation"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

type delegateOptions struct {
	keepLocal                               string
	spill                                   *runOptions
	parentID                                *ids.ExecutionID
	callerIdentity                          *model.CallerIdentity
	caller                                  *model.ExecutionCaller
	detachedReceipt                         bool
	automaticRecovery                       bool
	originalReview                          *reviewInput
	recoveryLaunched                        *bool
	continuationMode                        string
	requestFile, promptFile, cwd, authority string
	requestJSON                             string
	work, state                             string
	promptStdin, plan, wait, contentOnly    bool
	detach                                  bool
	sshForwarded, sshRequiresContent        bool
	sshCheckRoute, minBytesSet              bool
	timeout                                 time.Duration
	labels                                  []string
	requireSource                           string
	minBytes                                int
}

func parseDelegate(args []string) (delegateOptions, *output.Error) {
	opts := delegateOptions{authority: "auto"}
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if seen[flag] && flag != "--label" {
			return opts, delegateError(output.CodeUsage, "delegate_duplicate_flag", "delegate flag supplied more than once")
		}
		seen[flag] = true
		switch flag {
		case "--ssh-forwarded":
			opts.sshForwarded = true
		case "--ssh-check-route":
			opts.sshCheckRoute = true
		case "--ssh-require-content":
			opts.sshRequiresContent = true
		case "--detach":
			opts.detach = true
		case "--plan":
			opts.plan = true
		case "--wait":
			opts.wait = true
		case "--content":
			opts.contentOnly = true
		case "--prompt-stdin":
			opts.promptStdin = true
		case "--request-file", "--request-json", "--prompt-file", "--cwd", "--authority", "--timeout", "--label", "--anx-card", "--require-result-source", "--min-result-bytes", "--work", "--state", "--keep-local":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return opts, delegateError(output.CodeUsage, "delegate_missing_flag_value", "delegate flag requires a nonempty value").WithDetail("flag", flag)
			}
			i++
			value := args[i]
			switch flag {
			case "--request-file":
				opts.requestFile = value
			case "--request-json":
				opts.requestJSON = value
			case "--keep-local":
				reason, problem := keepReason(value)
				if problem != nil {
					return opts, problem
				}
				opts.keepLocal = reason
			case "--work":
				opts.work = value
			case "--state":
				opts.state = value
			case "--prompt-file":
				opts.promptFile = value
			case "--cwd":
				opts.cwd = value
			case "--authority":
				opts.authority = value
			case "--timeout":
				v, err := time.ParseDuration(value)
				if err != nil || v <= 0 {
					return opts, delegateError(output.CodeUsage, "delegate_invalid_timeout", "timeout must be a positive Go duration")
				}
				opts.timeout = v
			case "--label":
				if problem := rejectExactLabel("delegate", value, opts.labels); problem != nil {
					return opts, problem
				}
				opts.labels = append(opts.labels, value)
			case "--anx-card":
				// Sugar for adding the anx.card.<slug> label; the label stays
				// the recorded contract.
				label, err := anxrun.ParseCardOverride(value)
				if err != nil {
					return opts, delegateError(output.CodeUsage, "delegate_invalid_anx_card", "--anx-card must be card:<slug> or <slug>; the anx.card.<slug> label is the recorded contract").WithDetail("flag", flag)
				}
				if problem := rejectExactLabel("delegate", label, opts.labels); problem != nil {
					return opts, problem
				}
				opts.labels = append(opts.labels, label)
			case "--require-result-source":
				opts.requireSource = value
			case "--min-result-bytes":
				n, err := strconv.Atoi(value)
				if err != nil || n < 0 || n > 1<<20 {
					return opts, delegateError(output.CodeUsage, "delegate_invalid_result_bound", "minimum result bytes must be between 0 and 1048576")
				}
				opts.minBytes, opts.minBytesSet = n, true
			}
		default:
			return opts, delegateError(output.CodeUsage, "delegate_unknown_flag", "unknown delegate flag").WithDetail("flag", flag)
		}
	}
	if boolCount(opts.requestFile != "", opts.requestJSON != "") != 1 || boolCount(opts.promptFile != "", opts.promptStdin) != 1 {
		return opts, delegateError(output.CodeUsage, "delegate_input_required", "delegate requires exactly one of --request-file or --request-json and exactly one of --prompt-file or --prompt-stdin")
	}
	if (opts.sshRequiresContent || opts.sshCheckRoute) && !opts.sshForwarded || opts.sshCheckRoute && !opts.plan {
		return opts, delegateError(output.CodeUsage, "delegate_invalid_transport", "SSH routing checks require forwarded delegation; route-only checks require --plan")
	}
	if opts.authority != "auto" && opts.authority != "native" && opts.authority != "multica" {
		return opts, delegateError(output.CodeUsage, "delegate_invalid_authority", "authority must be auto, native, or multica")
	}
	if (opts.contentOnly || opts.requireSource != "" || opts.minBytes > 0) && !opts.wait {
		return opts, delegateError(output.CodeUsage, "delegate_wait_required", "content and result assertions require --wait")
	}
	if opts.plan && (opts.contentOnly || opts.wait) {
		return opts, delegateError(output.CodeUsage, "delegate_plan_content_conflict", "--plan cannot be combined with --wait or result collection options")
	}
	if opts.detach && opts.wait {
		return opts, delegateError(output.CodeUsage, "delegate_detach_wait_conflict", "--detach cannot be combined with --wait; collect with await --content")
	}
	sort.Strings(opts.labels)
	return opts, nil
}

func delegateError(code output.Code, diagnostic, message string) *output.Error {
	return output.NewError(code, message, false).WithDetail("diagnostic_code", diagnostic)
}

func readDelegateRequestBody(opts delegateOptions, repairArgv []string) (delegation.Request, []byte, *output.Error) {
	body := []byte(opts.requestJSON)
	if opts.requestFile != "" {
		var problem *output.Error
		body, problem = readDelegateRequestFile(opts.requestFile)
		if problem != nil {
			return delegation.Request{}, nil, problem
		}
	}
	if opts.work != "" || opts.state != "" {
		var problem *output.Error
		body, problem = injectDelegateWorkFlags(body, opts.work, opts.state)
		if problem != nil {
			return delegation.Request{}, body, problem
		}
	}
	request, err := delegation.DecodeRequest(body)
	if err != nil {
		return request, body, mapDelegationError(err, repairArgv)
	}
	return request, body, nil
}

func injectDelegateWorkFlags(body []byte, work, state string) ([]byte, *output.Error) {
	if len(body) > delegation.MaxRequestBytes {
		return body, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return body, nil
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return body, nil
	}
	sel, ok := doc["selector"].(map[string]any)
	if !ok {
		return body, nil
	}
	if work != "" {
		if raw, exists := sel["work"]; exists && raw != nil {
			existing, ok := raw.(string)
			if !ok {
				return body, nil
			}
			if strings.TrimSpace(existing) != "" && !strings.EqualFold(strings.TrimSpace(existing), strings.TrimSpace(work)) {
				return body, delegateError(output.CodeUsage, "delegate_work_flag_conflict", "--work conflicts with selector.work in the delegation request")
			}
		}
		sel["work"] = work
	}
	if state != "" {
		if raw, exists := sel["state"]; exists && raw != nil {
			existing, ok := raw.(string)
			if !ok {
				return body, nil
			}
			if strings.TrimSpace(existing) != "" && !strings.EqualFold(strings.TrimSpace(existing), strings.TrimSpace(state)) {
				return body, delegateError(output.CodeUsage, "delegate_state_flag_conflict", "--state conflicts with selector.state in the delegation request")
			}
		}
		sel["state"] = state
	}
	merged, err := json.Marshal(doc)
	if err != nil {
		return body, nil
	}
	return merged, nil
}

func readDelegateRequestFile(path string) ([]byte, *output.Error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > delegation.MaxRequestBytes {
		return nil, delegateError(output.CodeUsage, "delegate_request_file", "request must be an existing regular non-symlink file of at most 64 KiB. For inline JSON use --request-json '...' instead of <(...)")
	}
	f, err := openRegularNoFollow(path)
	if err != nil {
		return nil, delegateError(output.CodeUsage, "delegate_request_file", "cannot read request file")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, delegateError(output.CodeConflict, "delegate_request_changed", "request file changed while opening")
	}
	body, err := io.ReadAll(io.LimitReader(f, delegation.MaxRequestBytes+1))
	if err != nil {
		return nil, delegateError(output.CodeUsage, "delegate_request_file", "cannot read request file")
	}
	return body, nil
}

func mapDelegationError(err error, repairArgv []string) *output.Error {
	var issue *delegation.Error
	if errors.As(err, &issue) {
		code := output.CodeUsage
		if issue.Kind == "ambiguous" {
			code = output.CodeAmbiguousReference
		}
		problem := delegateError(code, issue.Code, issue.Error())
		if issue.FieldPath != "" {
			problem.WithDetail("field_path", issue.FieldPath).
				WithDetail("violation", issue.Violation).
				WithDetail("allowed_keys", issue.AllowedKeys).
				WithDetail("example_request", issue.ExampleRequest).
				WithDetail("example_guidance", "replace placeholders with a new request key and an exact model from the reviewed configured catalog")
			if issue.Suggestion != "" {
				problem.WithDetail("suggestion", issue.Suggestion)
				if issue.SuggestedPath != "" {
					problem.WithDetail("suggested_field_path", issue.SuggestedPath)
				}
			}
			if issue.RepairFlag != "" {
				problem.WithDetail("repair_flag", issue.RepairFlag)
				if action, ok := delegatedFieldRepairAction(issue, repairArgv); ok {
					problem.WithActions(action)
				}
			}
		}
		if issue.Code == "delegate_no_matching_tuple" || issue.Code == "delegate_ambiguous_selector" {
			selectors := make([]delegation.Selector, 0, len(issue.Candidates))
			for _, entry := range issue.Candidates {
				selector := delegation.Selector{Harness: entry.Harness, Family: entry.Family, Version: entry.Version, Model: entry.Model}
				if entry.Speed != "" || entry.Effort != "" {
					selector.Settings = &delegation.Settings{Speed: entry.Speed, Effort: entry.Effort}
				}
				selectors = append(selectors, selector)
			}
			problem.WithDetail("candidates", issue.Candidates).
				WithDetail("candidate_count", issue.CandidateCount).
				WithDetail("candidates_truncated", issue.CandidateCount > len(issue.Candidates)).
				WithDetail("candidate_selectors", selectors).
				WithDetail("selection_guidance", "compare constraints with reviewed candidates; preserve explicit user constraints and change them only when authorized; no candidate was selected")
			if len(issue.ConstraintFields) != 0 {
				problem.WithDetail("constraint_fields", issue.ConstraintFields)
			}
			problem.WithActions(output.NextAction{Label: "Inspect configured routing and catalog", Argv: []string{"agentctl", "help", "route"}, SideEffectClass: output.ReadOnly})
		}
		return problem
	}
	return delegateError(output.CodeUsage, "delegate_invalid_request", "invalid structured delegation request")
}

// Preserve invocation scope, but never echo unvalidated inline request fields
// (including misplaced labels or prompt text) in a diagnostic.
func delegateRepairArgv(c common, args []string) []string {
	argv := append([]string{"agentctl"}, commonScopeArgv(c)...)
	argv = append(argv, "delegate")
	for i := 0; i < len(args); i++ {
		flag := args[i]
		argv = append(argv, flag)
		if commandFlagTakesValue("delegate", flag) {
			i++
			if flag == "--request-json" {
				argv = append(argv, "<corrected-request-json>")
			} else {
				argv = append(argv, args[i])
			}
		}
	}
	return argv
}

func delegatedFieldRepairAction(issue *delegation.Error, invocation []string) (output.NextAction, bool) {
	// Only --label is safe to append blindly: it takes a value, repeats, and
	// conflicts with no other delegate flag. Flag-shaped keys such as wait,
	// plan or request_file keep their hint text but get no argv, because
	// appending them can duplicate a required flag or combine exclusive ones.
	if issue.RepairFlag != "--label" || len(invocation) == 0 {
		return output.NextAction{}, false
	}
	argv := append(append([]string(nil), invocation...), issue.RepairFlag)
	placeholder := ""
	if issue.RepairFlagValue != "" {
		placeholder = issue.RepairFlagValue
		argv = append(argv, placeholder)
	}
	source := "the request file"
	if slices.Contains(invocation, "<corrected-request-json>") {
		source = "the inline request and replace <corrected-request-json> with the corrected JSON"
	}
	preconditions := []string{"remove " + issue.FieldPath + " from " + source + "; " + issue.RepairFlag + " belongs on the delegate command line"}
	if placeholder != "" {
		preconditions = append(preconditions, "replace "+placeholder+" with each value you removed; repeat "+issue.RepairFlag+" once per value")
	}
	for _, arg := range invocation {
		if arg == "--prompt-stdin" || arg == "-prompt-stdin" {
			preconditions = append(preconditions, "pipe the same prompt into stdin again; --prompt-stdin reads it fresh")
			break
		}
	}
	return output.NextAction{
		Label:           "Move " + issue.FieldPath + " to " + issue.RepairFlag + " and rerun",
		Argv:            argv,
		Mutates:         true,
		SideEffectClass: output.ExternalSideEffect,
		Preconditions:   preconditions,
	}, true
}

func delegateEntries(profile config.Profile) []delegation.Entry {
	var entries []delegation.Entry
	if profile.AgentPreferences == nil {
		return entries
	}
	for _, p := range profile.AgentPreferences.Preferred {
		harness := p.Agent
		if canonical, err := launchrecipe.CanonicalHarness(harness); err == nil {
			harness = canonical
		}
		entries = append(entries, delegation.Entry{Harness: harness, Family: p.Family, Version: p.Version, Model: p.Model,
			Speed: p.Speed, Effort: p.Effort, Aliases: route.ParseUseForAliases(p.UseFor), Default: p.Default})
	}
	return entries
}

func delegateExecutable(profile config.Profile, harness string) (string, *output.Error) {
	values := map[string]bool{}
	for name, item := range profile.Adapters {
		canonical, err := launchrecipe.CanonicalHarness(name)
		if err == nil && canonical == harness && item.Executable != "" {
			values[item.Executable] = true
		}
	}
	if len(values) > 1 {
		return "", delegateError(output.CodeAmbiguousReference, "delegate_ambiguous_executable", "harness aliases configure different executables")
	}
	for value := range values {
		return value, nil
	}
	return "", nil
}

func resolveDelegateHost(selector string, profile config.Profile) (string, bool, *output.Error) {
	canonical := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	local := "local"
	if profile.Route != nil && strings.TrimSpace(profile.Route.ThisHost) != "" {
		local = profile.Route.ThisHost
	}
	if canonical(selector) == "local" {
		return local, true, nil
	}
	if selector == "" || canonical(selector) == canonical(local) {
		return local, true, nil
	}
	matched := map[string]bool{}
	hosts := map[string]string{}
	if profile.Route != nil {
		hosts = profile.Route.Hosts
	}
	for alias, host := range hosts {
		if host == "" {
			host = alias
		}
		if canonical(selector) == canonical(alias) || canonical(selector) == canonical(host) {
			matched[host] = true
		}
	}
	if len(matched) != 1 {
		code := output.CodeUsage
		if len(matched) > 1 {
			code = output.CodeAmbiguousReference
		}
		return "", false, delegateError(code, "delegate_host_unresolved", "host must resolve to exactly one configured host")
	}
	for host := range matched {
		return host, canonical(host) == canonical(local), nil
	}
	panic("unreachable")
}

func (a *app) delegateCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	opts, problem := parseDelegate(args)
	if problem != nil {
		return problem
	}
	if c.contextFile != "" {
		return delegateError(output.CodeCapabilityUnavailable, "delegate_context_unpinned", "structured delegation does not yet pin external context handles; supply bounded task context in the prompt")
	}
	request, requestBody, problem := readDelegateRequestBody(opts, delegateRepairArgv(c, args))
	if problem != nil {
		if problem.Details["violation"] == "pool_conflict" && problem.Details["field_path"] == "$.selector.model" {
			a.describePoolModels(c, requestBody, problem)
		}
		return problem
	}
	cwd, err := filepath.Abs(opts.cwd)
	if err != nil {
		return delegateError(output.CodeUsage, "delegate_invalid_cwd", "cannot resolve working directory")
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return delegateError(output.CodeUsage, "delegate_invalid_cwd", "working directory must exist")
	}
	opts.cwd = cwd
	prompt, problem := a.loadPromptForCommand("delegate", runOptions{cwd: cwd, promptFile: opts.promptFile, promptStdin: opts.promptStdin, promptDelivery: "argv", plan: opts.plan,
		promptRepairArgv: withResolvedCWD(nonPromptCommandArgv("delegate", args), cwd)})
	if problem != nil {
		return problem
	}
	if prompt == nil || len(bytes.TrimSpace(prompt.Bytes)) == 0 {
		return delegateError(output.CodeUsage, "delegate_empty_prompt", "delegate requires a nonempty task prompt")
	}
	return a.executeDelegate(ctx, renderer, c, args, opts, request, requestBody, prompt)
}

func (a *app) executeDelegate(ctx context.Context, renderer output.Renderer, c common, args []string, opts delegateOptions, request delegation.Request, requestBody []byte, prompt *promptPayload) *output.Error {
	cwd := opts.cwd
	profileName, profile, problem := a.resolveProfile(c)
	if problem != nil {
		return problem
	}
	inputs := map[string]any{"selector": canonicalDelegateSelector(request.Selector), "prompt_sha256": prompt.Digest,
		"cwd": cwd, "authority": opts.authority, "timeout": opts.timeout.String(), "labels": opts.labels}
	if opts.keepLocal != "" {
		inputs["keep_local_reason"] = opts.keepLocal
	}
	inputDigest, err := digestJSON(inputs)
	if err != nil {
		return output.Wrap(output.CodeInternal, "digest delegate inputs", false, err)
	}
	key, err := digestJSON(map[string]string{"profile": profileName, "key": request.RequestKey})
	if err != nil {
		return output.Wrap(output.CodeInternal, "digest delegate key", false, err)
	}
	mutation := contracts.MutationKey{Scope: "execution:delegate", Key: key, InputDigest: inputDigest}
	var previous model.Execution
	var found bool
	if !opts.sshCheckRoute && opts.spill == nil {
		previous, found, problem = a.findDelegation(ctx, c, mutation)
		if problem != nil {
			return problem
		}
	}
	if found {
		if previous.Delegation == nil {
			return delegateError(output.CodeInternal, "delegate_binding_missing", "delegated execution is missing its resolution binding").WithDetail("execution_id", previous.ID.String())
		}
		if problem := validateDelegateRoute(previous.Delegation.Resolved.Harness, opts); problem != nil {
			return problem
		}
		if opts.plan {
			return writeDelegatePlan(renderer, *previous.Delegation, nil, previous.ID.String(), previous)
		}
		if previous.RemoteForwarded() {
			if opts.wait && previous.State.Terminal() {
				return a.collectDelegation(ctx, renderer, c, previous, opts, true)
			}
			return a.delegateRemote(ctx, renderer, c, profile, previous.Delegation.RemotePlan.Host, request, requestBody, prompt.Bytes, opts, mutation, previous)
		}
		return a.collectDelegation(ctx, renderer, c, previous, opts, true)
	}
	// Admission can race our first read. A local preflight failure must not
	// hide work another caller already reserved under this same semantic key.
	recoverAdmission := func(original *output.Error) *output.Error {
		if opts.sshCheckRoute || opts.spill != nil {
			return original
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		previous, found, lookupProblem := a.findDelegation(lookupCtx, c, mutation)
		if lookupProblem != nil {
			return lookupProblem
		}
		if !found {
			return original
		}
		if previous.Delegation == nil {
			return delegateExecutionError(output.CodeInternal, "delegated execution has no resolution binding", previous)
		}
		if problem := validateDelegateRoute(previous.Delegation.Resolved.Harness, opts); problem != nil {
			return problem
		}
		if opts.plan {
			return writeDelegatePlan(renderer, *previous.Delegation, nil, previous.ID.String(), previous)
		}
		return a.collectDelegation(ctx, renderer, c, previous, opts, true)
	}
	resolvedWorkPool := ""
	cloudPlacement := false
	targetHost := request.Selector.Host
	if opts.keepLocal != "" {
		current, local, problem := resolveDelegateHost(targetHost, profile)
		if problem != nil || !local {
			return output.NewError(output.CodeUsage, "--keep-local conflicts with a remote host", false)
		}
		targetHost = current
	}
	if strings.TrimSpace(request.Selector.Work) != "" {
		workRepo := ""
		if cr, crProblem := resolveCloudEnvironmentRequest(cwd, request.Selector.Settings); crProblem == nil {
			workRepo = cr.repo
		}
		now := a.now()
		facts, factsStatus := loadProfileCapacityFacts(profile, now)
		usableFacts := facts
		if factsStatus != "ok" {
			usableFacts = nil
		}
		overrides, ovProblem := loadRouteOverrides()
		if ovProblem != nil {
			return recoverAdmission(ovProblem)
		}
		var recent []capacity.Launch
		if profile.Capacity != nil {
			maxAge := time.Duration(profile.Capacity.MaxAge()) * time.Second
			if launches, err := a.recentPoolLaunches(ctx, c, now, maxAge); err == nil {
				recent = launches
			} else {
				renderer = renderer.WithWarnings(output.Warning{Code: "capacity_recent_launches_unread", Message: "placement ignored recent launches because the journal could not be read"})
			}
		}
		state := strings.ToLower(strings.TrimSpace(request.Selector.State))
		if state == "" {
			state = route.DefaultResolveState
		}
		// Raw runs have already passed the load gate. Structured delegation
		// first honors the configured placement, including custom cloud states.
		placement := route.ResolveRequest{
			PreferCloud:         opts.spill != nil,
			Work:                request.Selector.Work,
			State:               request.Selector.State,
			Mode:                route.ResolveModeCLI,
			Repo:                workRepo,
			Host:                targetHost,
			FactsStatus:         factsStatus,
			RequireRoutableHost: true,
		}
		resolved, resolveErr := route.Resolve(placement, profile, usableFacts, overrides, recent, now)
		candidateHost := resolved.Host
		if rejected, ok := resolveErr.(*route.HostPoolRejection); ok {
			candidateHost = rejected.Host
		}
		if candidateHost != "" && opts.spill == nil && targetHost == "" && portableWork(request.Selector.Work, state) && a.hostLoadWait() != nil {
			// Only an otherwise local launch is eligible for load offload.
			_, local, problem := resolveDelegateHost(candidateHost, profile)
			if problem != nil {
				return recoverAdmission(problem)
			}
			if local {
				placement.PreferCloud = true
				resolved, resolveErr = route.Resolve(placement, profile, usableFacts, overrides, recent, now)
			}
		}
		if resolveErr != nil {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_route_resolve_failed", resolveErr.Error()))
		}
		cloudPlacement = resolved.Placement == "cloud"
		if opts.spill != nil && !cloudPlacement {
			return delegateError(output.CodeCapabilityUnavailable, "load_cloud_unavailable", "no eligible cloud pool for this work; use --keep-local <reason> to run locally")
		}
		if cloudPlacement && (hostBound(request.Selector.Work) || hostBound(state)) {
			return delegateError(output.CodeCapabilityUnavailable, "load_state_requires_host", "this work requires a host and cannot use a cloud pool")
		}
		if resolved.Pool == "" {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_route_no_pool", "routing policy resolved no capacity pool for selector.work"))
		}
		resolvedWorkPool = resolved.Pool
		if request.Selector.Host == "" && resolved.Host != "" && resolved.Placement != "cloud" && resolved.Placement != "local" {
			request.Selector.Host = resolved.Host
		}
	}
	host, local, problem := resolveDelegateHost(request.Selector.Host, profile)
	if problem != nil {
		return recoverAdmission(problem)
	}
	// A capability tier can select this very host. Check the actual destination
	// before forwarding, regardless of the tier's name.
	if cloudPlacement || (resolvedWorkPool != "" && targetHost == "" && !local) {
		if problem := checkPublishedCheckout(ctx, cwd); problem != nil {
			return recoverAdmission(problem)
		}
	}
	if !local && opts.authority == "multica" {
		return recoverAdmission(multicaDelegationUnavailable(host))
	}
	if !local {
		if opts.sshForwarded {
			return delegateError(output.CodeCapabilityUnavailable, "delegate_remote_host_mismatch", "forwarded delegation must resolve to the destination host")
		}
		harness, _ := launchrecipe.CanonicalHarness(request.Selector.Harness)
		remoteOpts := opts
		remoteOpts.sshForwarded = true
		if problem := validateDelegateRoute(harness, remoteOpts); problem != nil {
			return problem
		}
		return a.delegateRemote(ctx, renderer, c, profile, host, request, requestBody, prompt.Bytes, opts, mutation)
	}
	selector := request.Selector
	if canonical, err := launchrecipe.CanonicalHarness(selector.Harness); err == nil {
		selector.Harness = canonical
	}
	selector.Pool = strings.ToLower(strings.TrimSpace(selector.Pool))
	if resolvedWorkPool != "" {
		selector.Pool = strings.ToLower(strings.TrimSpace(resolvedWorkPool))
	}
	if settings := selector.Settings; settings != nil {
		if issue := launchrecipe.CloudSettingsProblem(selector.Harness, settings.Speed, settings.Effort); issue != nil {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_recipe_unavailable", issue.Error()).WithDetail("recipe_diagnostic", issue.Code))
		}
	}
	cloudRequest, problem := resolveCloudEnvironmentRequest(cwd, request.Selector.Settings)
	if problem != nil {
		return recoverAdmission(problem)
	}
	var resolution delegation.Resolution
	var pool poolSelection
	if selector.Pool != "" {
		var poolProblem *output.Error
		pool, poolProblem = a.selectDelegatePool(ctx, c, profile, selector, cloudRequest)
		if poolProblem != nil {
			return recoverAdmission(poolProblem)
		}
		resolution = pool.resolution
		renderer = renderer.WithWarnings(pool.warnings...)
	} else {
		var err error
		resolution, err = delegation.Resolve(selector, delegateEntries(profile))
		if err != nil {
			return recoverAdmission(mapDelegationError(err, delegateRepairArgv(c, args)))
		}
		// A family or model that only one pool runs still chooses its account
		// by capacity; otherwise every such launch lands on the default login.
		inferred := inferDelegatePool(profile, selector, resolution)
		renderer = renderer.WithWarnings(inferred.warnings...)
		if inferred.pool != "" {
			poolSelector := selector
			poolSelector.Pool = inferred.pool
			chosen, poolProblem := a.selectDelegatePool(ctx, c, profile, poolSelector, cloudRequest)
			if poolProblem != nil && cloudEnvironmentProblem(poolProblem) {
				// The default account may not own the environment the pool
				// refused; never fall back across accounts.
				return recoverAdmission(poolProblem)
			}
			if poolProblem != nil {
				// Inference already checked the pool; keep the catalog
				// resolution rather than refuse a launch that named a model.
				renderer = renderer.WithWarnings(output.Warning{Code: "capacity_pool_inference_conflict",
					Message: "the inferred capacity pool could not choose an account, so the default account will run", Details: map[string]any{"pool": inferred.pool, "reason": "selection_failed", "inferred_from": inferred.from}})
			} else {
				pool = chosen
				pool.capacity.InferredFrom = inferred.from
				// Defaults come from the request and the tuple that will run, not
				// the catalog entry the pool replaced.
				defaulted := delegation.DefaultedFields(selector, pool.resolution.Resolved)
				resolution = pool.resolution
				resolution.Requested = selector
				resolution.Defaulted = defaulted
				renderer = renderer.WithWarnings(pool.warnings...)
			}
		}
	}
	if opts.authority == "multica" {
		return recoverAdmission(multicaDelegationUnavailable(host))
	}
	selected := resolution.Resolved
	if cloudAdapter(selected.Harness) && (opts.keepLocal != "" || resolvedWorkPool != "" && !cloudPlacement) {
		return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "load_cloud_conflict", "a cloud adapter cannot satisfy the requested local or host placement"))
	}
	if cloudPlacement && !cloudAdapter(selected.Harness) {
		return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "load_cloud_pool_invalid", "cloud placement selected a non-cloud adapter"))
	}
	if problem := validateDelegateRoute(selected.Harness, opts); problem != nil {
		return recoverAdmission(problem)
	}
	if opts.sshCheckRoute {
		if err := renderer.Success(output.Success{Result: map[string]bool{"route_checked": true}}); err != nil {
			return output.Wrap(output.CodeInternal, "write SSH route check", false, err)
		}
		return nil
	}
	trust := profile.Delegation != nil && profile.Delegation.CursorWorkspaceTrust
	codingGrant := profile.Delegation != nil && profile.Delegation.UnattendedCodingPermissions
	access, autoCompactWindow, environment, branch := "", "", "", ""
	if request.Selector.Settings != nil {
		access = request.Selector.Settings.Access
		autoCompactWindow = request.Selector.Settings.AutoCompactWindow
		environment = request.Selector.Settings.Environment
		branch = request.Selector.Settings.Branch
		if request.Selector.Settings.Repo != "" && !launchrecipe.CloudLaunch(selected.Harness) {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_repo_unavailable", "selector.settings.repo targets a codex-cloud, claude-cloud, antigravity-cloud or cursor-cloud repository; other harnesses refuse it").WithDetail("resolved_harness", selected.Harness))
		}
		if request.Selector.Settings.HandoffContract != "" && !launchrecipe.SupportsCloudEnvironment(selected.Harness) {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_handoff_contract_unavailable", "selector.settings.handoff_contract requires codex-cloud, claude-cloud or antigravity-cloud").WithDetail("resolved_harness", selected.Harness))
		}
	}
	executable, problem := delegateExecutable(profile, selected.Harness)
	if problem != nil {
		return recoverAdmission(problem)
	}
	if pool.executable != "" {
		executable = pool.executable
	}
	var cloud *model.CloudTarget
	cloudCLI := launchrecipe.SupportsCloudEnvironment(selected.Harness)
	cursorCloud := selected.Harness == "cursor-cloud"
	repo := ""
	if cloudCLI || cursorCloud {
		if selector.Harness != selected.Harness && selector.Pool == "" {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_harness_required", "name the cloud harness or a pool explicitly to delegate to a pushed remote").WithDetail("resolved_harness", selected.Harness))
		}
		if !cloudPromptValid(prompt.Bytes) {
			return recoverAdmission(delegateError(output.CodeUsage, "delegate_invalid_cloud_prompt", "cloud prompt must be valid UTF-8 without NUL bytes"))
		}
		if cloudCLI {
			// A pool already resolved its chosen account's environment; a
			// direct launch resolves the adapter's for the target repository.
			match := pool.cloud
			if match == nil {
				resolved, problem := resolveDelegateCloudEnvironment(profile, selected.Harness, cloudRequest)
				if problem != nil {
					return recoverAdmission(problem)
				}
				match = &resolved
			}
			environment = match.EnvironmentID
			cloud = &model.CloudTarget{Repo: cloudRequest.repo, EnvironmentID: match.EnvironmentID, EnvironmentKey: match.Key}
			if pool.capacity != nil {
				cloud.Account = pool.capacity.Account
			}
		}
		if cloudCLI && branch != "" {
			if selected.Harness == "claude-cloud" {
				return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_branch_unavailable", "claude-cloud starts from the checkout's GitHub repository and pushes its own claude/... branch; omit selector.settings.branch"))
			}
			if selected.Harness == "antigravity-cloud" {
				return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_branch_unavailable", "agy --remote-agent has no branch option; omit selector.settings.branch"))
			}
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_branch_unavailable", "codex exec --cloud has no --branch option. Omit selector.settings.branch or choose a saved environment with the desired repository and ref"))
		}
		if asyncCloudSession(selected.Harness) {
			// claude --cloud clones the checkout's GitHub origin: refuse a
			// launch outside one, or one that names another repository.
			requested := ""
			if cloudRequest.repoSource == "selector.settings.repo" {
				requested = cloudRequest.repo
			}
			repo, problem := resolveClaudeCloudCheckout(cwd, requested)
			if problem != nil {
				if selected.Harness == "antigravity-cloud" {
					problem.Message = strings.ReplaceAll(problem.Message, "claude-cloud", selected.Harness)
				}
				return recoverAdmission(problem)
			}
			cloud.Repo = repo
			cloud.RunTag = cloudRunTag(selected.Harness, profileName, request.RequestKey)
		}
		if cloudCLI {
			cloud.HandoffContract = delegation.HandoffContractDefault
			if settings := selector.Settings; settings != nil && settings.HandoffContract != "" {
				cloud.HandoffContract = settings.HandoffContract
			}
			cloud.ProgressReminder = selected.Harness == "codex-cloud" && cloud.HandoffContract == delegation.HandoffContractDefault
			if footer := cloudHandoffFooter(selected.Harness, *cloud); footer != "" {
				// Replay keys use the caller's prompt. The detached worker verifies
				// the exact payload it receives, including the first-turn footer.
				if len(prompt.Bytes)+len(footer) > maxPromptBytes {
					return recoverAdmission(delegateError(output.CodeUsage, "delegate_cloud_prompt_too_large", "prompt with handoff footer exceeds 8 MiB. Shorten the prompt or set selector.settings.handoff_contract to none").WithDetail("max_bytes", maxPromptBytes))
				}
				prompt.Bytes = append(prompt.Bytes, footer...)
				prompt.Digest = sha256Digest(prompt.Bytes)
			}
		}
		// The prompt is one argv argument: refuse it before plan or admission.
		if problem := launchrecipe.CloudArgvPromptProblem(selected.Harness, prompt.Bytes); problem != nil {
			return recoverAdmission(delegateError(output.CodeUsage, "delegate_cloud_prompt_too_large", problem.Diagnostic).WithDetail("max_bytes", launchrecipe.MaxCloudArgvPromptBytes))
		}
		// The saved Codex Cloud environment owns its repository and ref, so only
		// cursor-cloud reads the local checkout's target: its GitHub origin and
		// the pushed branch the agent starts from.
		if cursorCloud {
			requested := ""
			if cloudRequest.repoSource == "selector.settings.repo" {
				requested = cloudRequest.repo
			}
			cloud, problem = resolveCloudTarget(cwd, branch, requested)
			if problem != nil {
				return recoverAdmission(problem)
			}
			if pool.capacity != nil {
				cloud.Account = pool.capacity.Account
			}
			repo, branch = cloud.Repo, cloud.Branch
		}
	}
	recipe, err := launchrecipe.Build(launchrecipe.Input{Cwd: cwd, Harness: selected.Harness, Model: selected.Model, Speed: selected.Speed, Effort: selected.Effort, Executable: executable, CursorWorkspaceTrust: trust, Access: access, UnattendedCodingPermissions: codingGrant, AutoCompactWindow: autoCompactWindow, Environment: environment, Branch: branch, Repo: repo})
	if err != nil {
		problem := delegateError(output.CodeCapabilityUnavailable, "delegate_recipe_unavailable", err.Error())
		var issue *launchrecipe.Error
		if errors.As(err, &issue) {
			problem.WithDetail("recipe_diagnostic", issue.Code)
		}
		return recoverAdmission(problem)
	}
	if selected.Harness == "codex" && resolvedAccess(access) == launchrecipe.AccessCoding {
		recipe.Argv = slices.Insert(recipe.Argv, 2, codexWorktreeFlags(ctx, cwd)...)
	}
	if selected.Harness == "devin-cloud" {
		if !strings.EqualFold(strings.TrimSpace(request.Selector.Harness), "devin-cloud") && strings.TrimSpace(request.Selector.Pool) == "" && strings.TrimSpace(request.Selector.Work) == "" {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_harness_required", "devin-cloud runs on the pushed remote, not the local tree: name harness devin-cloud explicitly to delegate there").WithDetail("resolved_harness", selected.Harness))
		}
		repository, ok := devinCloudRepository(ctx, cwd)
		if !ok {
			return recoverAdmission(delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_repository_unavailable", "devin-cloud works on a GitHub repository: run from a checkout whose origin is on github.com, with the base branch already pushed"))
		}
		recipe.Argv = append(recipe.Argv, "--agentctl-acp-config", "repos="+repository)
	}
	configDigest, err := digestJSON(profile)
	if err != nil {
		return output.Wrap(output.CodeInternal, "digest delegate configuration", false, err)
	}
	journaled := request.Selector
	if selector.Pool != "" {
		journaled = pooledJournalSelector(request.Selector, selected)
	}
	requested, _ := json.Marshal(journalSelector(journaled))
	defaulted := append([]string{}, resolution.Defaulted...)
	if request.Selector.Host == "" {
		defaulted = append(defaulted, "host")
	}
	if access == "" {
		defaulted = append(defaulted, "settings.access")
	}
	binding := &model.DelegationBinding{RequestSHA256: inputDigest, ConfigurationSHA256: configDigest, Requested: requested, RequestKey: strings.TrimSpace(request.RequestKey), NativePlan: &model.DelegationNativePlan{Cloud: cloud, Env: append([]string(nil), recipe.Env...), Argv: append([]string(nil), recipe.Argv...), PromptDelivery: recipe.PromptDelivery, Permissions: recipe.Permissions},
		Resolved: model.DelegationTarget{Harness: selected.Harness, Family: selected.Family, Version: selected.Version, Model: selected.Model, Host: host, Authority: model.AuthorityNative,
			Settings: model.DelegationSettings{Speed: selected.Speed, Effort: selected.Effort, Access: resolvedAccess(access), AutoCompactWindow: resolvedAutoCompactWindow(recipe.Env)}}, Defaulted: defaulted, Capacity: pool.capacity}
	if selected.Harness == "zcode" {
		if problem := resolveZCodeEffort(&binding.Resolved.Settings, recipe.Env, selected.Effort, cwd); problem != nil {
			return recoverAdmission(problem)
		}
	}
	if !opts.plan {
		// Plans stay offline; a real launch checks the chosen launcher's
		// cloud login first and never fails over to another account.
		warnings, problem := a.cloudAuthPreflight(ctx, selected.Harness, cwd, binding)
		if problem != nil {
			return recoverAdmission(problem)
		}
		renderer = renderer.WithWarnings(warnings...)
		if opts.spill == nil {
			// run and fanout already started maintenance at their command boundary.
			defer a.resumePendingUpdate(c)
			renderer = a.startAutomaticMaintenance(ctx, renderer, c)
		}
		if asyncCloudSession(selected.Harness) && cloud != nil {
			// Best effort and read-only: the origin's claude/* tips before the
			// session exists, so await --watch-remote can tell its pushes apart.
			cloud.Watch = snapshotCloudRefs(ctx, cwd, cloud.Repo, cloud.RunTag, cloudBranchPrefix(selected.Harness))
		}
	}
	prompt.Delivery = recipe.PromptDelivery
	admissionReused := false
	admissionRecorded := false
	run := runOptions{keepLocal: opts.keepLocal, collectionWaiter: opts.wait, env: append([]string(nil), recipe.Env...), adapter: selected.Harness, cwd: cwd, argv: append([]string(nil), recipe.Argv...), preparedPrompt: prompt,
		plan: opts.plan, timeout: opts.timeout, labels: opts.labels, delegation: binding, mutationOverride: &mutation, admissionReused: &admissionReused, admissionRecorded: &admissionRecorded}
	if selected.Harness == "opencode" && reviewDelegate(opts, selector) {
		run.review = true
		if run.timeout == 0 {
			run.timeout = reviewTimeout
		}
	}
	if raw := opts.spill; raw != nil {
		// Preserve run/fanout identity and output. Only the launch recipe changes.
		run.executionID, run.mutationOverride, run.noStoreResult = raw.executionID, raw.mutationOverride, raw.noStoreResult
		run.timeoutSet, run.noTimeoutSet = raw.timeoutSet, raw.noTimeoutSet
		return a.runNativeOptions(ctx, renderer, c, nil, run)
	}
	if opts.detach && !opts.plan {
		detachedCommon := c
		detachedCommon.profile = profileName
		return a.startDetachedNative(ctx, renderer, detachedCommon, run)
	}
	var captured bytes.Buffer
	inner := output.Renderer{Mode: output.JSON, Writer: &captured}
	problem = a.runNativeRecovering(ctx, inner, c, run)
	if problem != nil {
		if !admissionRecorded {
			return recoverAdmission(problem)
		}
		if execution, ok, _ := a.findDelegation(context.Background(), c, mutation); ok {
			problem.WithDetail("execution_id", execution.ID.String())
		}
		return problem
	}
	if opts.plan {
		var document struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(captured.Bytes(), &document); err != nil {
			return output.Wrap(output.CodeInternal, "decode native preflight", false, err)
		}
		if opts.detach {
			return writeDetachedPlan(renderer, *binding, document.Result)
		}
		plan := binding.NativePlan
		return writeDelegatePlan(renderer, *binding, delegatePlanNative(plan.Env, plan.Argv, plan.PromptDelivery, plan.Permissions, document.Result), "")
	}
	execution, found, problem := a.findDelegation(ctx, c, mutation)
	if problem != nil {
		return problem
	}
	if !found {
		return delegateError(output.CodeInternal, "delegate_receipt_missing", "native launch returned without a delegated execution receipt")
	}
	return a.collectDelegation(ctx, renderer, c, execution, opts, admissionReused)
}

func multicaDelegationUnavailable(host string) *output.Error {
	return delegateError(output.CodeCapabilityUnavailable, "delegate_multica_result_unavailable", "Multica does not yet expose the verified result and settings guarantees required by delegate; use explicit dispatch for lifecycle-only work").WithDetail("host", host).WithActions(output.NextAction{Label: "Inspect explicit Multica dispatch", Argv: []string{"agentctl", "help", "dispatch"}, SideEffectClass: output.ReadOnly})
}

func resolvedAccess(access string) string {
	if strings.TrimSpace(access) == "" {
		return launchrecipe.AccessCoding
	}
	return strings.ToLower(strings.TrimSpace(access))
}

// Canonicalize identifier spelling for replay while preserving the original
// user constraints in the immutable binding. Native model IDs remain case-sensitive.
func canonicalDelegateSelector(in delegation.Selector) delegation.Selector {
	in.Harness = strings.ToLower(strings.TrimSpace(in.Harness))
	if canonical, err := launchrecipe.CanonicalHarness(in.Harness); err == nil {
		in.Harness = canonical
	}
	in.Family = strings.ToLower(strings.TrimSpace(in.Family))
	in.Version = strings.ToLower(strings.TrimSpace(in.Version))
	in.Host = strings.ToLower(strings.TrimSpace(in.Host))
	in.Pool = strings.ToLower(strings.TrimSpace(in.Pool))
	in.Work = strings.ToLower(strings.TrimSpace(in.Work))
	in.State = strings.ToLower(strings.TrimSpace(in.State))
	in.Model = strings.TrimSpace(in.Model)
	if in.Settings != nil {
		settings := *in.Settings
		settings.Speed = strings.ToLower(strings.TrimSpace(settings.Speed))
		settings.Effort = strings.ToLower(strings.TrimSpace(settings.Effort))
		settings.Access = strings.ToLower(strings.TrimSpace(settings.Access))
		settings.AutoCompactWindow = strings.TrimSpace(settings.AutoCompactWindow)
		settings.Repo = strings.TrimSpace(settings.Repo)
		settings.HandoffContract = strings.TrimSpace(settings.HandoffContract)
		if settings == (delegation.Settings{}) {
			in.Settings = nil
		} else {
			in.Settings = &settings
		}
	}
	return in
}

// Older binaries strictly decode the journaled selector. Keep launch settings
// introduced after that decoder in the request digest and frozen launch plan.
func journalSelector(selector delegation.Selector) delegation.Selector {
	if selector.Settings == nil {
		return selector
	}
	settings := *selector.Settings
	if settings.AutoCompactWindow == "" && settings.Environment == "" && settings.Branch == "" && settings.Repo == "" && settings.HandoffContract == "" {
		return selector
	}
	settings.AutoCompactWindow = ""
	settings.Environment = ""
	settings.Branch = ""
	settings.Repo = ""
	settings.HandoffContract = ""
	selector.Settings = &settings
	if settings == (delegation.Settings{}) {
		selector.Settings = nil
	}
	return selector
}

// resolvedAutoCompactWindow reports the bare token count the recipe will launch
// with, so status shows what was applied rather than what was typed.
func resolvedAutoCompactWindow(env []string) string {
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "CLAUDE_CODE_AUTO_COMPACT_WINDOW="); ok {
			return value
		}
	}
	return ""
}

func digestJSON(value any) (string, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return sha256Digest(body), nil
}

func (a *app) findDelegation(ctx context.Context, c common, mutation contracts.MutationKey) (model.Execution, bool, *output.Error) {
	path, err := a.journalPath(c)
	if err != nil {
		return model.Execution{}, false, output.Wrap(output.CodeInternal, "resolve journal", false, err)
	}
	journal, err := openJournalWithBusyBudget(ctx, path, store.Options{ReadOnly: true}, true, c.journalBusyBudget)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return model.Execution{}, false, nil
	}
	if err != nil {
		return model.Execution{}, false, mapStoreError("read delegated request", err)
	}
	defer journal.Close()
	execution, found, err := journal.GetExecutionByMutation(ctx, mutation)
	if err != nil {
		return execution, false, mapStoreError("recover delegated request", err)
	}
	return execution, found, nil
}

func delegatePlanNative(env, argv []string, delivery, permissions string, preflight json.RawMessage) map[string]any {
	native := map[string]any{"env": env, "argv": argv, "prompt_delivery": delivery, "permissions": permissions, "preflight": preflight}
	var fields map[string]any
	if err := json.Unmarshal(preflight, &fields); err == nil {
		if constraints, ok := fields["launch_constraints"]; ok {
			native["launch_constraints"] = constraints
		}
	}
	return native
}

func writeDelegatePlan(renderer output.Renderer, binding model.DelegationBinding, native any, reusedID string, replay ...model.Execution) *output.Error {
	result := map[string]any{"plan": true, "requested": binding.Requested, "resolved": binding.Resolved,
		"provenance":     map[string]any{"configuration_sha256": binding.ConfigurationSHA256, "defaulted": binding.Defaulted},
		"lifecycle":      map[string]any{"owner": "foreground_process", "restart_durable": false, "background_flag_supported": false, "detach_flag_supported": true, "collection": "--wait --content requires completed work and stored answer", "cross_process_cancel": "only when explicitly advertised by adapter", "steering": "agentctl steer <id>; the route is the steer capability negotiated for this exact invocation", "follow_up": "agentctl continue <id> after completion; native resume when supported; explicit --mode carry_forward with an eligible stored answer", "durable_authority": "Multica dispatch"},
		"request_sha256": binding.RequestSHA256, "side_effect_class": output.ReadOnly, "reused": reusedID != ""}
	if binding.RemotePlan != nil {
		result["remote"] = binding.RemotePlan
		result["lifecycle"] = map[string]any{"owner": "detached_process", "parent_independent": true, "reboot_recovery": false, "source": "frozen_admission"}
	}
	if binding.Capacity != nil {
		result["capacity"] = binding.Capacity
	}
	if native != nil {
		result["native"] = native
		projectAdmissionPlan(result, native)
		if fields, ok := native.(map[string]any); ok {
			if constraints, ok := fields["launch_constraints"]; ok {
				result["launch_constraints"] = constraints
			}
		}
	} else if binding.NativePlan != nil {
		result["native"] = map[string]any{"env": binding.NativePlan.Env, "argv": binding.NativePlan.Argv, "prompt_delivery": binding.NativePlan.PromptDelivery, "permissions": binding.NativePlan.Permissions, "source": "frozen_admission", "preflight_repeated": false}
	}
	if reusedID != "" {
		result["id"] = reusedID
	}
	var receipt *model.CloudReceipt
	if len(replay) != 0 {
		receipt = replay[0].CloudReceipt
	}
	actions := cloudActions(&binding, receipt, reusedID)
	var handoff model.CloudTarget
	if binding.NativePlan != nil && binding.NativePlan.Cloud != nil {
		handoff = *binding.NativePlan.Cloud
		result["cloud"] = handoff
	} else if binding.RemotePlan != nil {
		handoff.HandoffContract = binding.RemotePlan.HandoffContract
		handoff.ProgressReminder = binding.RemotePlan.ProgressReminder
	}
	if handoff.HandoffContract != "" {
		result["handoff_contract"] = handoff.HandoffContract
	}
	if handoff.RunTag != "" {
		result["run_tag"] = handoff.RunTag
	}
	if footer := cloudHandoffFooter(binding.Resolved.Harness, handoff); footer != "" {
		result["handoff_footer"] = footer
	}
	if binding.Resolved.Harness == "claude-cloud" {
		result["lifecycle"].(map[string]any)["collection"] = claudeCloudCollection
	} else if binding.Resolved.Harness == "antigravity-cloud" {
		result["lifecycle"].(map[string]any)["collection"] = antigravityCloudCollection
	} else if binding.Resolved.Harness == "cursor-cloud" {
		result["lifecycle"].(map[string]any)["collection"] = cursorCloudCollection
	} else if launchrecipe.SupportsCloudEnvironment(binding.Resolved.Harness) {
		if codexCloudExecPlan(binding, receipt) {
			result["lifecycle"].(map[string]any)["collection"] = codexCloudCollection
		} else {
			result["lifecycle"].(map[string]any)["collection"] = legacyCodexCloudCollection
		}
	}
	if len(replay) != 0 && replay[0].Admission != nil {
		result["admission"] = replay[0].Admission
	}
	if len(replay) != 0 && failedResultReplay(replay[0], true) {
		result["replayed"] = true
		if !launchrecipe.CloudLaunch(binding.Resolved.Harness) {
			actions = append(actions, retryWithNewKeyAction(replay[0]))
		}
	}
	err := renderer.Success(output.Success{Result: result, NextActions: actions, Lines: []output.Line{{Lead: "delegate.plan", Fields: []output.Field{
		{Name: "harness", Value: binding.Resolved.Harness}, {Name: "model", Value: binding.Resolved.Model}, {Name: "host", Value: binding.Resolved.Host}, {Name: "authority", Value: binding.Resolved.Authority}}}}})
	if err != nil {
		return output.Wrap(output.CodeInternal, "write delegation plan", false, err)
	}
	return nil
}

func (opts delegateOptions) needsResultContent() bool {
	return opts.contentOnly || opts.requireSource != "" || opts.minBytesSet || opts.minBytes != 0 || opts.sshRequiresContent
}

func validateDelegateRoute(harness string, opts delegateOptions) *output.Error {
	if asyncCloudSession(harness) && opts.needsResultContent() {
		return delegateError(output.CodeCapabilityUnavailable, "delegate_cloud_content_unavailable", harness+" returns a cloud session receipt, not an answer; watch the session's pushes with agentctl await <id> --watch-remote")
	}
	return nil
}

func (a *app) collectDelegation(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, opts delegateOptions, reused bool) (problem *output.Error) {
	if problem := validateDelegateRoute(execution.Adapter, opts); problem != nil {
		return problem.WithDetail("execution_id", execution.ID.String())
	}
	var closeWaiter func()
	var waiterID ids.ExecutionID
	physical := execution.ID
	defer func() {
		if closeWaiter != nil {
			closeWaiter()
		}
	}()
	armWaiter := func() {
		if waiterID != physical {
			if closeWaiter != nil {
				closeWaiter()
			}
			waiterID = physical
			closeWaiter = a.registerWaiter(ctx, c, physical)
		}
	}

	defer func() {
		if problem != nil {
			problem.Warnings = append(problem.Warnings, admissionWarnings(execution.Admission)...)
			withRecoveryChain(problem, execution)
		}
		if problem != nil && failedResultReplay(execution, reused) {
			problem.WithDetail("replayed", true).WithDetail("reused", true)
			if !launchrecipe.CloudLaunch(execution.Adapter) {
				problem.WithActions(retryWithNewKeyAction(execution))
			}
		}
		if problem != nil && len(execution.Supersedes) != 0 && execution.Delegation != nil {
			problem.WithDetail("continues", execution.Supersedes[0]).WithDetail("continuation", continuationMetadata(*execution.Delegation))
		}
	}()
	if execution.RemoteForwarded() && opts.wait {
		armWaiter()
		var remoteProblem *output.Error
		var deadline time.Time
		var flags []string
		if execution.ProviderQueued() && opts.timeout > 0 {
			flags = []string{"--through-execution-deadline"}
		} else if execution.DeadlineAt != nil && !execution.State.Terminal() {
			// Match the local wait path's cancellation and terminal-journaling window.
			deadline = execution.DeadlineAt.Add(10 * time.Second)
			// A detached run may have finished while its local projection was
			// idle. Bound the evidence fetch independently of the native run.
			if reused && a.now().After(deadline.Add(remoteAwaitReportGrace)) {
				deadline = a.now().Add(remoteReplayCollectionTimeout)
				flags = []string{"--timeout", remoteReplayCollectionTimeout.String()}
			}
		}
		execution, remoteProblem = a.waitRemoteTerminal(ctx, c, execution, flags, deadline)
		if remoteProblem != nil {
			return remoteProblem
		}
	}
	if execution.OpenCodeRecovery != nil {
		journal, problem := a.openReadContext(ctx, c)
		if problem != nil {
			return problem
		}
		var err error
		execution, physical, err = a.followOpenCodeRecovery(ctx, journal, execution)
		journal.Close()
		if err != nil {
			return mapStoreError("read automatic recovery chain", err)
		}
	}
	for opts.wait && !execution.State.Terminal() {
		if execution.State == model.StateAttention || execution.Liveness == model.LivenessBlocked {
			return delegateExecutionError(output.CodeAttentionRequired, "delegated execution requires attention", execution)
		}
		if execution.Liveness == model.LivenessUnreachable || (execution.Admission == nil && len(execution.SourceBindings) == 0 && a.now().Sub(execution.CreatedAt) > time.Minute) {
			return delegateExecutionError(output.CodeExecutionUnknown, "delegated launch or execution cannot be proven; it has not been relaunched", execution)
		}
		now := a.now()
		fresh := execution.Observation.FreshForSeconds
		leaseExpired := fresh != nil && now.After(execution.Observation.ObservedAt.Add(time.Duration(*fresh)*time.Second+10*time.Second))
		if execution.ProviderQueued() {
			leaseExpired = providerQueueLeaseExpired(execution, now)
		}
		if leaseExpired {
			return delegateExecutionError(output.CodeExecutionUnknown, "delegated owner lease expired; execution has not been relaunched", execution)
		}
		if execution.DeadlineAt != nil && a.now().After(execution.DeadlineAt.Add(10*time.Second)) {
			return delegateExecutionError(output.CodeTimeout, "delegated execution deadline elapsed without a terminal outcome", execution)
		}
		armWaiter()
		select {
		case <-ctx.Done():
			return delegateExecutionError(output.CodeTimeout, "stopped waiting for delegated execution", execution)
		case <-time.After(250 * time.Millisecond):
		}
		journal, problem := a.openReadContext(ctx, c)
		if problem != nil {
			if ctx.Err() != nil {
				return delegateExecutionError(output.CodeTimeout, "stopped waiting for delegated execution", execution)
			}
			return problem.WithDetail("execution_id", execution.ID.String())
		}
		latest, err := journal.GetExecution(ctx, execution.ID)
		if err == nil {
			latest, physical, err = a.followOpenCodeRecovery(ctx, journal, latest)
		}
		journal.Close()
		if err != nil {
			return mapStoreError("observe delegated execution", err).WithDetail("execution_id", execution.ID.String())
		}
		execution = latest
	}
	var outcome *model.Outcome
	cloudCLI := launchrecipe.CloudLaunch(execution.Adapter)
	if opts.wait {
		armWaiter()
		if execution.Observation.Integrity == model.IntegrityConflicted {
			return delegateExecutionError(output.CodeExecutionUnknown, "delegated outcome has conflicting evidence", execution)
		}
		switch execution.State {
		case model.StateFailed:
			problem := delegateExecutionError(output.CodeExecutionFailed, "delegated execution failed", execution)
			a.attachNativeFailure(ctx, c, physical, problem)
			withCloudAuthFailureGuidance(problem, execution)
			return problem
		case model.StateCancelled:
			return delegateExecutionError(output.CodeExecutionCancelled, "delegated execution was cancelled", execution)
		case model.StateOrphaned:
			return delegateExecutionError(output.CodeExecutionUnknown, "delegated execution is orphaned", execution)
		}
		if cloudCLI && execution.CloudReceipt == nil {
			return delegateExecutionError(output.CodeExecutionUnknown, "cloud submission has no recognized receipt", execution)
		}
	}
	if opts.wait && cloudCLI && !opts.needsResultContent() {
		// The cloud receipt is the result; the answer joins it when the turn left one.
		if journal, problem := a.openRead(c); problem == nil {
			value, problem := executionResult(ctx, journal, execution, physical, resultOptions{}, renderer.Mode)
			journal.Close()
			if problem == nil && value.Content != nil {
				outcome = &value
			}
		}
	}
	if opts.wait && (!cloudCLI || opts.needsResultContent()) {
		journal, problem := a.openRead(c)
		if problem != nil {
			return problem.WithDetail("execution_id", execution.ID.String())
		}
		value, problem := executionResult(ctx, journal, execution, physical, resultOptions{requireContent: true, requireSource: opts.requireSource, minResultBytes: opts.minBytes}, renderer.Mode)
		journal.Close()
		if problem != nil {
			return problem.WithDetail("execution_id", execution.ID.String())
		}
		if value.Content == nil || strings.TrimSpace(value.Content.Text) == "" {
			return delegateExecutionError(output.CodeInvalidState, "delegated execution has no nonempty final answer", execution)
		}
		outcome = &value
	}
	renderer = renderer.WithWarnings(childExitWarnings(execution)...).WithWarnings(admissionWarnings(execution.Admission)...)
	binding := execution.Delegation
	if binding == nil {
		return delegateExecutionError(output.CodeInternal, "delegated execution has no resolution binding", execution)
	}
	if opts.contentOnly {
		if _, err := io.WriteString(renderer.Writer, outcome.Content.Text); err != nil {
			return output.Wrap(output.CodeInternal, "write delegated answer", false, err)
		}
	} else {
		result := map[string]any{"id": execution.ID, "origin_host_id": execution.OriginHostID, "state": execution.State, "liveness": execution.Liveness,
			"authority": execution.Authority, "reused": reused, "requested": binding.Requested, "resolved": binding.Resolved,
			"provenance": map[string]any{"configuration_sha256": binding.ConfigurationSHA256, "defaulted": binding.Defaulted}, "request_sha256": binding.RequestSHA256}
		if execution.Admission != nil {
			result["admission"] = execution.Admission
		}
		if execution.DeadlineAt != nil && (execution.Admission != nil || execution.ReviewLog != "") {
			result["deadline_at"] = execution.DeadlineAt
		}
		if execution.ReviewLog != "" {
			result["review_log"] = execution.ReviewLog
		}
		if len(execution.RecoveryChain) != 0 {
			result["recovery_chain"] = execution.RecoveryChain
		}
		if execution.ParentExecutionID != nil {
			result["parent_execution_id"] = execution.ParentExecutionID
		}
		if execution.CallerIdentity != nil {
			result["caller_identity"] = execution.CallerIdentity
		}
		if execution.ChildExitRecheck {
			result["child_exit_recheck"] = true
		}
		if execution.ChildExitGuard != nil {
			result["child_exit_guard"] = execution.ChildExitGuard
			if len(execution.UncollectedChildren) > 0 {
				result["uncollected_children"] = execution.UncollectedChildren
			}
		}
		if execution.AutoContinuationOf != nil {
			result["auto_continuation_of"] = execution.AutoContinuationOf
		}
		if binding.RemotePlan != nil {
			result["remote"] = binding.RemotePlan
		}
		if binding.Capacity != nil {
			result["capacity"] = binding.Capacity
		}
		if opts.detachedReceipt && !reused {
			result["lifecycle"] = map[string]any{"owner": "detached_process", "parent_independent": true, "reboot_recovery": false}
			result["launch_status"] = "launched"
			if execution.State == model.StateStarting {
				result["launch_status"] = "admitted"
			}
			if execution.ProviderQueued() {
				result["launch_status"] = "queued"
			}
		}
		if len(execution.Supersedes) != 0 {
			result["continues"] = execution.Supersedes[0]
			result["continuation"] = continuationMetadata(*binding)
		}
		if outcome != nil {
			result["outcome"] = outcome
		}
		actions := []output.NextAction{{Label: "Retrieve final answer", Argv: []string{"agentctl", "result", execution.ID.String()}, Mutates: true, SideEffectClass: output.LocalOperationalWrite}}
		if cloudCLI {
			// An SSH caller freezes this receipt for offline same-key plans.
			// Never infer a contract from the caller's current binary version.
			if plan := binding.NativePlan; execution.Adapter == "codex-cloud" && binding.Continuation == nil && plan != nil && plan.Cloud != nil && plan.Cloud.HandoffContract != "" {
				result["handoff_contract"] = plan.Cloud.HandoffContract
				if plan.Cloud.ProgressReminder {
					result["progress_reminder"] = true
				}
			}
			if execution.CloudReceipt != nil {
				result["cloud_receipt"] = execution.CloudReceipt
			}
			actions = cloudActions(binding, execution.CloudReceipt, execution.ID.String())
			if asyncCloudSession(execution.Adapter) && binding.NativePlan != nil && c.journalPath != "" {
				// The first action watches the local receipt's journal.
				actions[0].Argv = append(actions[0].Argv, "--journal", absoluteJournalPath(c.journalPath))
			}
			if execution.State == model.StateCompleted && execution.CloudReceipt != nil && ((execution.Adapter == "codex-cloud" && adapter.IsCodexCloudThreadID(execution.CloudReceipt.SessionID)) || execution.Adapter == "cursor-cloud") {
				actions = append([]output.NextAction{{Label: "Retrieve the cloud turn's final answer", Argv: []string{"agentctl", "result", execution.ID.String(), "--content"}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}}}, actions...)
			}
			if !execution.State.Terminal() {
				actions = append([]output.NextAction{{Label: "Inspect cloud submission receipt", Argv: []string{"agentctl", "status", execution.ID.String()}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}}, actions...)
			}
		}
		if item, ok := executionCapability(execution, adapter.CapabilityResume); ok && execution.State == model.StateCompleted && item.Status == model.CapabilitySupported && !asyncCloudSession(execution.Adapter) {
			actions = append(actions, output.NextAction{Label: "Send a follow-up turn to the same native session", Argv: []string{"agentctl", "continue", execution.ID.String(), "--request-key", "<key>", "--prompt-file", "<path>"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"choose a new request key for this turn"}})
		}
		if !cloudCLI && execution.State == model.StateCompleted && execution.Delegation.NativePlan != nil {
			actions = append(actions, output.NextAction{Label: "Start an explicit carry-forward round in a fresh session", Argv: []string{"agentctl", "continue", execution.ID.String(), "--mode", "carry_forward", "--request-key", "<new-key>", "--prompt-file", "<path>"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"requires a verified complete stored answer of at most 64 KiB; include additional task context in the new prompt"}})
		}
		if failedResultReplay(execution, reused) {
			result["replayed"] = true
			if !cloudCLI {
				actions = append(actions, retryWithNewKeyAction(execution))
			}
		}
		if !cloudCLI && (!execution.State.Terminal() || (execution.RemoteForwarded() && !opts.wait)) {
			actions = append([]output.NextAction{{Label: "Wait for execution", Argv: []string{"agentctl", "await", execution.ID.String(), "--content"}, Mutates: true, SideEffectClass: output.LocalOperationalWrite}}, actions...)
		}
		fields := []output.Field{{Name: "state", Value: execution.State}, {Name: "harness", Value: binding.Resolved.Harness}, {Name: "model", Value: binding.Resolved.Model}, {Name: "host", Value: binding.Resolved.Host}, {Name: "reused", Value: reused}}
		if execution.CloudReceipt != nil {
			if collection := execution.CloudReceipt.Collection; collection != "" {
				fields = append(fields, output.Field{Name: "collection", Value: collection})
			}
			if opts.wait && asyncCloudSession(execution.Adapter) {
				renderer = renderer.WithWarnings(cloudSubmissionWarning(execution.Adapter, binding, execution.ID.String(), absoluteJournalPath(c.journalPath)))
			}
			fields = append(fields, output.Field{Name: "session_id", Value: execution.CloudReceipt.SessionID})
			if execution.CloudReceipt.SessionURL != "" {
				fields = append(fields, output.Field{Name: "session_url", Value: execution.CloudReceipt.SessionURL})
			}
		}
		if err := renderer.Success(output.Success{Result: result, NextActions: actions, Lines: []output.Line{{Lead: execution.ID.String(), Fields: fields}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write delegated result", false, err)
		}
	}
	if opts.wait {
		if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, physical, store.AcknowledgementResult); problem != nil {
			_, _ = io.WriteString(a.stderr, "agentctl: result delivered but collection acknowledgement failed\n")
		}
	}
	return nil
}

func delegateExecutionError(code output.Code, message string, execution model.Execution) *output.Error {
	if nativeApprovalAttention(execution) {
		return withRecoveryChain(delegateError(code, "native_approval_required", message).WithDetail("execution_id", execution.ID.String()).WithDetail("state", execution.State).WithDetail("repair_action", "Cancel the parked run, review its native permission policy, and retry with a new request key; agentctl cannot approve a native prompt.").WithActions(attentionNextActions(output.JSON, execution)...), execution)
	}

	problem := delegateError(code, "delegate_"+string(code), message).WithDetail("execution_id", execution.ID.String()).WithDetail("state", execution.State).
		WithActions(output.NextAction{Label: "Inspect execution", Argv: []string{"agentctl", "status", execution.ID.String()}, SideEffectClass: output.ReadOnly})
	if execution.NativeRecoveryParked() {
		problem.Retryable = true
		problem.WithDetail("recovery_state", *execution.SourceState).WithActions(output.NextAction{Label: "Plan recovery of the parked native session", Argv: []string{"agentctl", "continue", execution.ID.String(), "--request-key", "<new-key>", "--prompt-file", "<recovery-instruction>", "--plan"}, SideEffectClass: output.ReadOnly, Preconditions: []string{"requires a recorded session and verified failed-turn resume route; reconcile prior tool effects in the recovery instruction"}})
	}
	if failure := parkedOpenCodeRateLimitFailure(execution); failure != nil {
		problem.WithDetail("failure", failure)
		if execution.RateLimit != nil {
			problem.WithDetail("rate_limit", execution.RateLimit)
		}
	}
	return withRecoveryChain(problem, execution)
}

func (a *app) attachNativeFailure(ctx context.Context, c common, id ids.ExecutionID, problem *output.Error) {
	journal, openErr := a.openRead(c)
	if openErr != nil {
		return
	}
	defer journal.Close()
	outcome, err := journal.GetOutcome(ctx, id)
	if err != nil {
		return
	}
	if outcome.NativeExitCode != nil {
		problem.WithDetail("native_exit_code", *outcome.NativeExitCode)
	}
	if view := projectNativeFailure(outcome.Failure); view != nil {
		problem.Retryable = outcome.Failure.Retryable
		problem.WithDetail("failure", view)
	}
}

// Replayed terminal failures retain their original identity and exit behavior.
func failedResultReplay(execution model.Execution, reused bool) bool {
	if !reused || refusedAdmission(execution) {
		return false
	}
	if execution.State != model.StateOrphaned {
		return execution.State == model.StateFailed || execution.State == model.StateCancelled
	}
	// Reconciliation proves the recorded queue owner is gone and commits
	// aborted before any grant can win. An expired heartbeat alone cannot
	// prove this, even when an unowned reservation was marked orphaned.
	return execution.Authority == model.AuthorityNative && !execution.RemoteForwarded() &&
		execution.Observation.Source == model.ObservationReconciled && execution.Observation.Integrity != model.IntegrityConflicted &&
		execution.TerminalAt != nil && execution.SourceState != nil && *execution.SourceState == reconcileOwnerLost &&
		execution.Admission != nil && execution.Admission.Phase == "aborted" && execution.Admission.GrantedAt == nil &&
		execution.OwnerLaunch != nil && execution.Launch == nil && len(execution.SourceBindings) == 0
}

func retryWithNewKeyAction(execution model.Execution) output.NextAction {
	argv := []string{"agentctl", "delegate", "--request-file", "<request-with-new-key>", "--prompt-file", "<path>"}
	if len(execution.Supersedes) != 0 && execution.Delegation != nil {
		argv = []string{"agentctl", "continue", execution.Supersedes[0].String(), "--mode", continuationMetadata(*execution.Delegation).Mode, "--request-key", "<new-key>", "--prompt-file", "<path>"}
	}
	return output.NextAction{Label: "Result replayed; deliberately retry with a new request key", Argv: argv, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"the existing terminal execution was recovered without relaunch; choose a new key only for a deliberate new attempt", "for continue use the latest completed turn if the lineage has advanced"}}
}
