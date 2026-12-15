package main

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/launchrecipe"
	"github.com/Git-on-my-level/agentctl/internal/nativecatalog"
	"github.com/Git-on-my-level/agentctl/internal/output"
)

func (a *app) configCommand(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl config set-profile|show|validate|doctor|bundle|source ...", false)
	}
	path, err := configPath(c)
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve config path", false, err)
	}
	switch args[0] {
	case "show", "validate", "doctor":
		live := args[0] == "doctor" && len(args) == 2 && args[1] == "--live"
		if len(args) != 1 && !live {
			return output.NewError(output.CodeUsage, "config "+args[0]+" takes no positional arguments", false)
		}
		resolution, err := config.Resolve(path, c.configBundle)
		if err != nil {
			return mapConfigError("read config", err)
		}
		cfg := resolution.Config
		if args[0] == "doctor" {
			report, err := config.Doctor(ctx, cfg, c.profile)
			report.Bundle = resolution.Bundle
			report.Composition = resolution.Composition
			if err != nil {
				if errors.Is(err, config.ErrProfileMissing) {
					return mapConfigError("resolve config doctor profile", err)
				}
				return output.Wrap(output.CodeDependencyUnavailable, "config provenance checks failed", true, err).WithDetail("report", report)
			}
			if c.configBundle == "" {
				source, sourceErr := config.SourceStatusReadOnly(ctx, path)
				if sourceErr != nil {
					return mapConfigError("read config source status", sourceErr)
				}
				report.Source = &source
				if source.Configured && !source.InSync {
					report.Valid = false
					report.Errors = append(report.Errors, "config source drift")
				}
			}
			lines := []output.Line{{Lead: "config.doctor", Fields: []output.Field{{Name: "valid", Value: report.Valid}, {Name: "syntax_valid", Value: report.SyntaxValid}, {Name: "profile", Value: report.Profile}, {Name: "checks", Value: len(report.Checks)}, {Name: "recipe_compatible", Value: report.LaunchRecipes.Compatible}, {Name: "recipe_status", Value: report.LaunchRecipes.Status}}}}
			lines = append(lines, launchRecipeLines(map[string]config.LaunchRecipeReport{report.Profile: report.LaunchRecipes})...)
			if live {
				_, profile, err := cfg.ResolveProfile(c.profile)
				if err != nil {
					return mapConfigError("resolve config doctor profile", err)
				}
				catalog := nativecatalog.CheckEntries(ctx, config.LiveCatalogEntries(profile), nil)
				report.LiveCatalog = &catalog
				// Only --live starts cloud status subprocesses; one per
				// distinct launcher, never reading credential files.
				cloud := cloudauth.Evaluate(ctx, config.CloudAuthTargets(profile), a.now(), cloudauth.Probe)
				report.CloudAuth = &cloud
				if catalog.Status == nativecatalog.StatusUnavailable {
					return output.NewError(output.CodeDependencyUnavailable, "a configured model or setting is unavailable on this host", true).WithDetail("report", report)
				}
				if cloud.Status == cloudauth.ReportUnavailable {
					problem := output.NewError(output.CodeDependencyUnavailable, "a configured cloud pool or adapter has no signed-in launcher on this host", true).
						WithDetail("diagnostic_code", "cloud_auth_unavailable").WithDetail("report", report).WithActions(cloudAuthActions(cloud)...)
					problem.Warnings = append(problem.Warnings, cloudAuthWarnings(cloud)...)
					return problem
				}
				lines = append(lines, liveCatalogLines(catalog)...)
				lines = append(lines, cloudAuthLines(cloud)...)
				renderer = renderer.WithWarnings(cloudAuthWarnings(cloud)...)
			}
			if err := renderer.Success(output.Success{Result: report, Lines: lines}); err != nil {
				return output.Wrap(output.CodeInternal, "write output", false, err)
			}
			return nil
		}
		result := any(resolution)
		if c.profile != "" {
			name, profile, err := cfg.ResolveProfile(c.profile)
			if err != nil {
				return mapConfigError("resolve profile", err)
			}
			result = map[string]any{"name": name, "profile": profile, "base_path": resolution.BasePath, "base_present": resolution.BasePresent, "bundle": resolution.Bundle, "composition_order": resolution.Composition, "notes": resolution.Notes}
		}
		if err := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: "config", Fields: []output.Field{{Name: "valid", Value: true}, {Name: "path", Value: path}, {Name: "profiles", Value: len(cfg.Profiles)}, {Name: "default", Value: cfg.DefaultProfile}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	case "bundle":
		return a.configBundleCommand(renderer, path, c, args[1:])
	case "source":
		if c.configBundle != "" {
			return output.NewError(output.CodeUsage, "config source cannot be combined with --config-bundle", false)
		}
		return a.configSourceCommand(ctx, renderer, path, args[1:])
	case "set-profile":
		if c.configBundle != "" {
			return output.NewError(output.CodeUsage, "set-profile cannot be combined with --config-bundle", false)
		}
		return a.configSetProfile(renderer, path, args[1:])
	default:
		return output.NewError(output.CodeUsage, "config requires set-profile, show, validate, doctor, bundle, or source", false)
	}
}

func (a *app) configSourceCommand(ctx context.Context, renderer output.Renderer, configPath string, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl config source init|status|update|restore ...", false)
	}
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return output.NewError(output.CodeUsage, "config source status takes no arguments", false)
		}
		status, err := config.SourceStatusReadOnly(ctx, configPath)
		if err != nil {
			return mapConfigError("read config source status", err)
		}
		if err := renderer.Success(output.Success{Result: status, Lines: []output.Line{{Lead: "config.source", Fields: []output.Field{{Name: "configured", Value: status.Configured}, {Name: "in_sync", Value: status.InSync}, {Name: "commit", Value: status.AppliedCommit}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	case "update":
		plan := false
		for _, arg := range args[1:] {
			if arg == "--plan" {
				plan = true
				continue
			}
			return output.NewError(output.CodeUsage, "unknown config source update flag", false).WithDetail("flag", arg)
		}
		if plan {
			statePath, err := config.SourceStatePath(configPath)
			if err != nil {
				return mapConfigError("resolve config source state", err)
			}
			state, err := config.LoadSourceState(statePath)
			if err != nil {
				return mapConfigError("read config source state", err)
			}
			proposal, err := config.PlanSource(configPath, state.Spec, "update")
			if err != nil {
				return mapConfigError("plan config source update", err)
			}
			if err := renderer.Success(output.Success{Result: proposal, Lines: []output.Line{{Lead: "config.source.plan", Fields: []output.Field{{Name: "operation", Value: proposal.Operation}, {Name: "plan_network", Value: proposal.PlanEffects.NetworkAccess}, {Name: "apply_network", Value: proposal.ApplyEffects.NetworkAccess}}}}}); err != nil {
				return output.Wrap(output.CodeInternal, "write output", false, err)
			}
			return nil
		}
		update, err := config.UpdateSource(ctx, configPath, a.currentTime())
		if err != nil {
			return mapConfigError("update config source", err)
		}
		if err := renderer.Success(output.Success{Result: update, Lines: []output.Line{{Lead: "config.source.update", Fields: []output.Field{{Name: "changed", Value: update.Changed}, {Name: "in_sync", Value: update.Status.InSync}, {Name: "commit", Value: update.Status.AppliedCommit}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	case "restore":
		plan := false
		for _, arg := range args[1:] {
			if arg == "--plan" {
				plan = true
				continue
			}
			return output.NewError(output.CodeUsage, "unknown config source restore flag", false).WithDetail("flag", arg)
		}
		if plan {
			status, err := config.SourceStatusReadOnly(ctx, configPath)
			if err != nil {
				return mapConfigError("plan config source restore", err)
			}
			wouldRestore, blockers := sourceRestorePlan(status)
			result := map[string]any{"operation": "restore", "network_access": false, "mutates": false, "would_restore": wouldRestore, "blocked_by": blockers, "status": status}
			if err := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: "config.source.restore.plan", Fields: []output.Field{{Name: "would_restore", Value: wouldRestore}, {Name: "network", Value: false}, {Name: "mutates", Value: false}}}}}); err != nil {
				return output.Wrap(output.CodeInternal, "write output", false, err)
			}
			return nil
		}
		update, err := config.RestoreSource(ctx, configPath)
		if err != nil {
			return mapConfigError("restore config source", err)
		}
		if err := renderer.Success(output.Success{Result: update, Lines: []output.Line{{Lead: "config.source.restore", Fields: []output.Field{{Name: "changed", Value: update.Changed}, {Name: "in_sync", Value: update.Status.InSync}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	case "init":
		var remote, ref, bundlePath, checkoutPath string
		plan := false
		for i := 1; i < len(args); i++ {
			take := func() (string, *output.Error) {
				if i+1 >= len(args) {
					return "", output.NewError(output.CodeUsage, args[i]+" requires a value", false)
				}
				i++
				return args[i], nil
			}
			switch args[i] {
			case "--remote":
				value, problem := take()
				if problem != nil {
					return problem
				}
				remote = value
			case "--ref":
				value, problem := take()
				if problem != nil {
					return problem
				}
				ref = value
			case "--bundle":
				value, problem := take()
				if problem != nil {
					return problem
				}
				bundlePath = value
			case "--checkout":
				value, problem := take()
				if problem != nil {
					return problem
				}
				checkoutPath = value
			case "--plan":
				plan = true
			default:
				return output.NewError(output.CodeUsage, "unknown config source init flag", false).WithDetail("flag", args[i])
			}
		}
		if strings.TrimSpace(remote) == "" {
			return output.NewError(output.CodeUsage, "config source init requires --remote", false)
		}
		spec := config.SourceSpec{Remote: remote, Ref: ref, BundlePath: bundlePath, CheckoutPath: checkoutPath}
		if plan {
			proposal, err := config.PlanSource(configPath, spec, "init")
			if err != nil {
				return mapConfigError("plan config source init", err)
			}
			if err := renderer.Success(output.Success{Result: proposal, Lines: []output.Line{{Lead: "config.source.plan", Fields: []output.Field{{Name: "operation", Value: proposal.Operation}, {Name: "plan_network", Value: proposal.PlanEffects.NetworkAccess}, {Name: "apply_network", Value: proposal.ApplyEffects.NetworkAccess}}}}}); err != nil {
				return output.Wrap(output.CodeInternal, "write output", false, err)
			}
			return nil
		}
		update, err := config.InitSource(ctx, configPath, spec, a.currentTime())
		if err != nil {
			return mapConfigError("initialize config source", err)
		}
		if err := renderer.Success(output.Success{Result: update, Lines: []output.Line{{Lead: "config.source.init", Fields: []output.Field{{Name: "in_sync", Value: update.Status.InSync}, {Name: "commit", Value: update.Status.AppliedCommit}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	default:
		return output.NewError(output.CodeUsage, "config source requires init, status, update, or restore", false)
	}
}

func sourceRestorePlan(status config.SourceStatus) (bool, []string) {
	if !status.Configured {
		return false, nil
	}
	restorable := false
	blockers := []string{}
	for _, drift := range status.Drift {
		switch drift {
		case "live_config", "live_config_missing_or_unreadable", "live_config_unmanaged_or_invalid":
			restorable = true
		default:
			blockers = append(blockers, drift)
		}
	}
	return restorable && len(blockers) == 0, blockers
}

func (a *app) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *app) configBundleCommand(renderer output.Renderer, basePath string, c common, args []string) *output.Error {
	if len(args) != 1 || args[0] != "validate" && args[0] != "show" && args[0] != "plan" {
		return output.NewError(output.CodeUsage, "usage: agentctl --config-bundle <local-path> config bundle validate|show|plan", false)
	}
	if strings.TrimSpace(c.configBundle) == "" {
		return output.NewError(output.CodeUsage, "config bundle requires explicit --config-bundle <local-path>", false)
	}
	if args[0] == "plan" {
		plan, err := config.PlanBundle(basePath, c.configBundle)
		if err != nil {
			return mapConfigError("plan config bundle", err)
		}
		if err := renderer.Success(output.Success{Result: plan, Lines: []output.Line{{Lead: "config.bundle.plan", Fields: []output.Field{{Name: "valid", Value: plan.Valid}, {Name: "digest", Value: plan.Provenance.SHA256}, {Name: "profiles", Value: len(plan.AddProfiles)}, {Name: "mutates", Value: plan.Mutates}}}}}); err != nil {
			return output.Wrap(output.CodeInternal, "write output", false, err)
		}
		return nil
	}
	bundle, provenance, err := config.LoadBundle(c.configBundle)
	if err != nil {
		return mapConfigError("read config bundle", err)
	}
	result := map[string]any{"valid": true, "syntax_valid": true, "provenance": provenance}
	var recipes map[string]config.LaunchRecipeReport
	if args[0] == "show" {
		result["bundle"] = bundle
	} else {
		resolution, err := config.Resolve(basePath, c.configBundle)
		if err != nil {
			return mapConfigError("validate config bundle composition", err)
		}
		result["base_path"] = resolution.BasePath
		result["base_present"] = resolution.BasePresent
		result["composition_order"] = resolution.Composition
		result["notes"] = resolution.Notes
		recipes = config.CheckConfigLaunchRecipes(resolution.Config)
		result["launch_recipes"] = recipes
	}
	lines := []output.Line{{Lead: "config.bundle", Fields: []output.Field{{Name: "valid", Value: true}, {Name: "path", Value: provenance.SourcePath}, {Name: "digest", Value: provenance.SHA256}, {Name: "profiles", Value: len(bundle.Profiles)}}}}
	lines = append(lines, launchRecipeLines(recipes)...)
	if err := renderer.Success(output.Success{Result: result, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func liveCatalogLines(report nativecatalog.Report) []output.Line {
	lines := []output.Line{{Lead: "config.live_catalog", Fields: []output.Field{{Name: "status", Value: report.Status}, {Name: "checks", Value: len(report.Checks)}}}}
	for _, check := range report.Checks {
		if check.Status != nativecatalog.StatusAvailable {
			lines = append(lines, output.Line{Lead: "config.live_catalog_check", Fields: []output.Field{{Name: "index", Value: check.Index}, {Name: "harness", Value: check.Harness}, {Name: "model", Value: check.Model}, {Name: "status", Value: check.Status}, {Name: "diagnostic_code", Value: check.DiagnosticCode}}})
		}
	}
	return lines
}

func launchRecipeLines(reports map[string]config.LaunchRecipeReport) []output.Line {
	names := make([]string, 0, len(reports))
	for name := range reports {
		names = append(names, name)
	}
	sort.Strings(names)
	var lines []output.Line
	for _, name := range names {
		report := reports[name]
		lines = append(lines, output.Line{Lead: "config.launch_recipes", Fields: []output.Field{{Name: "profile", Value: name}, {Name: "compatible", Value: report.Compatible}, {Name: "status", Value: report.Status}, {Name: "runtime_verified", Value: false}}})
		for _, check := range report.Checks {
			if !check.Compatible {
				lines = append(lines, output.Line{Lead: "config.launch_recipe", Fields: []output.Field{{Name: "index", Value: check.Index}, {Name: "harness", Value: check.Harness}, {Name: "model", Value: check.Model}, {Name: "diagnostic_code", Value: check.DiagnosticCode}, {Name: "diagnostic", Value: check.Diagnostic}}})
			}
		}
	}
	return lines
}

func (a *app) configSetProfile(renderer output.Renderer, path string, args []string) *output.Error {
	var name, environment string
	adapters := map[string]config.Adapter{}
	var multica config.Multica
	setDefault, replace := false, false
	for i := 0; i < len(args); i++ {
		take := func() (string, *output.Error) {
			if i+1 >= len(args) {
				return "", output.NewError(output.CodeUsage, args[i]+" requires a value", false)
			}
			i++
			return args[i], nil
		}
		switch args[i] {
		case "--name":
			value, problem := take()
			if problem != nil {
				return problem
			}
			name = strings.TrimSpace(value)
		case "--adapter":
			value, problem := take()
			if problem != nil {
				return problem
			}
			adapterName, executable, ok := strings.Cut(value, "=")
			if !ok || strings.TrimSpace(adapterName) == "" || strings.TrimSpace(executable) == "" {
				return output.NewError(output.CodeUsage, "--adapter must be NAME=EXECUTABLE", false)
			}
			adapters[strings.TrimSpace(adapterName)] = config.Adapter{Executable: strings.TrimSpace(executable)}
		case "--environment":
			value, problem := take()
			if problem != nil {
				return problem
			}
			if !launchrecipe.ValidCloudEnvironment(value) {
				return output.NewError(output.CodeUsage, "--environment must be a valid Codex Cloud environment ID", false)
			}
			environment = value
		case "--multica-executable":
			value, problem := take()
			if problem != nil {
				return problem
			}
			multica.Executable = value
		case "--multica-profile":
			value, problem := take()
			if problem != nil {
				return problem
			}
			multica.Profile = value
		case "--workspace-id":
			value, problem := take()
			if problem != nil {
				return problem
			}
			multica.WorkspaceID = value
		case "--server-url":
			value, problem := take()
			if problem != nil {
				return problem
			}
			multica.ServerURL = value
		case "--app-url":
			value, problem := take()
			if problem != nil {
				return problem
			}
			multica.AppURL = value
		case "--default":
			setDefault = true
		case "--replace":
			replace = true
		default:
			return output.NewError(output.CodeUsage, "unknown config set-profile flag", false).WithDetail("flag", args[i])
		}
	}
	if name == "" {
		return output.NewError(output.CodeUsage, "--name is required", false)
	}
	cfg, err := config.Load(path)
	exists := err == nil
	if errors.Is(err, config.ErrNotFound) {
		cfg = config.Config{SchemaVersion: config.SchemaVersion, Profiles: map[string]config.Profile{}}
	} else if err != nil {
		return mapConfigError("read existing config", err)
	}
	existing, hasExisting := cfg.Profiles[name]
	hasMulticaInput := multica.Executable != "" || multica.Profile != "" || multica.WorkspaceID != "" || multica.ServerURL != "" || multica.AppURL != ""
	environmentOnlyUpdate := replace && environment != "" && len(adapters) == 0 && !hasMulticaInput && hasExisting
	var profile config.Profile
	if environmentOnlyUpdate {
		// Field-scoped update: start from the existing profile so unrelated
		// adapters, Multica settings, host routes, and capacity pools are
		// preserved even when --replace is passed.
		updatedAdapters := make(map[string]config.Adapter, len(existing.Adapters)+1)
		cloudUpdated := false
		hasClaudeCloud := false
		for adapterName, adapter := range existing.Adapters {
			harness, _ := launchrecipe.CanonicalHarness(adapterName)
			// --environment is a Codex Cloud saved environment; claude-cloud
			// env_ IDs live in reviewed environments maps.
			switch harness {
			case "codex-cloud":
				adapter.Environment = environment
				cloudUpdated = true
			case "claude-cloud":
				hasClaudeCloud = true
			}
			updatedAdapters[adapterName] = adapter
		}
		if !cloudUpdated {
			if hasClaudeCloud {
				return output.NewError(output.CodeUsage, "--environment configures codex-cloud only; set claude-cloud env_ IDs in adapters.claude-cloud.environments or pool candidate environments", false)
			}
			updatedAdapters["codex-cloud"] = config.Adapter{Environment: environment}
		}
		profile = existing
		profile.Adapters = updatedAdapters
		cfg, err = config.UpsertProfile(cfg, name, profile, true)
	} else {
		cloudConfigured := false
		for adapterName, adapter := range adapters {
			harness, _ := launchrecipe.CanonicalHarness(adapterName)
			if !launchrecipe.SupportsCloudEnvironment(harness) {
				continue
			}
			if harness == "codex-cloud" {
				cloudConfigured = true
				adapter.Environment = environment
			}
			if adapter.Environment == "" {
				adapter.Environment = existing.Adapters[adapterName].Environment
				if adapter.Environment == "" {
					adapter.Environment, err = config.CloudAdapterEnvironment(existing, harness)
					if err != nil {
						return output.Wrap(output.CodeUsage, "resolve cloud environment", false, err)
					}
				}
			}
			// set-profile cannot author per-repository maps; keep reviewed ones.
			if adapter.Environments == nil {
				adapter.Environments, _, err = config.CloudAdapterEnvironments(existing, harness)
				if err != nil {
					return output.Wrap(output.CodeUsage, "resolve cloud environments", false, err)
				}
			}
			adapters[adapterName] = adapter
		}
		if environment != "" && !cloudConfigured {
			for adapterName, adapter := range existing.Adapters {
				harness, _ := launchrecipe.CanonicalHarness(adapterName)
				if harness == "codex-cloud" {
					adapter.Environment = environment
					adapters[adapterName] = adapter
					cloudConfigured = true
				}
			}
			if !cloudConfigured {
				adapters["codex-cloud"] = config.Adapter{Environment: environment}
			}
		}
		input := config.ProfileInput{Adapters: adapters}
		if hasMulticaInput {
			input.Multica = &multica
		}
		profile, err = config.BuildProfile(input)
		if err != nil {
			return output.Wrap(output.CodeUsage, "invalid profile", false, err)
		}
		// set-profile cannot author or clear advisory preferences. Preserve any
		// reviewed preferences already attached to the named profile, including
		// when --replace updates the adapter/Multica fields that this command owns.
		if hasExisting && existing.AgentPreferences != nil {
			preferences := *existing.AgentPreferences
			preferences.Preferred = append([]config.AgentPreference(nil), existing.AgentPreferences.Preferred...)
			preferences.Notes = append([]string(nil), existing.AgentPreferences.Notes...)
			profile.AgentPreferences = &preferences
		}
		if hasExisting && existing.Delegation != nil {
			grant := *existing.Delegation
			profile.Delegation = &grant
		}
		if replace {
			cfg, err = config.UpsertProfile(cfg, name, profile, true)
		} else {
			cfg, err = config.MergeProfile(cfg, name, profile)
		}
	}
	if err != nil {
		return mapConfigError("set profile", err)
	}
	if setDefault || cfg.DefaultProfile == "" {
		cfg.DefaultProfile = name
	}
	if err := config.Save(path, cfg, exists); err != nil {
		return mapConfigError("write config", err)
	}
	if err := renderer.Success(output.Success{Result: map[string]any{"path": path, "name": name, "profile": profile, "default_profile": cfg.DefaultProfile}, Lines: []output.Line{{Lead: "config.profile", Fields: []output.Field{{Name: "name", Value: name}, {Name: "default", Value: cfg.DefaultProfile == name}, {Name: "adapters", Value: len(profile.Adapters)}, {Name: "multica", Value: profile.Multica != nil}, {Name: "agent_preferences", Value: profile.AgentPreferences != nil}}}}}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func configPath(c common) (string, error) {
	if c.configPath != "" {
		return c.configPath, nil
	}
	return config.DefaultPath()
}

func configResolution(c common) (config.Resolution, error) {
	path, err := configPath(c)
	if err != nil {
		return config.Resolution{}, err
	}
	return config.Resolve(path, c.configBundle)
}

func mapConfigError(message string, err error) *output.Error {
	var problem *output.Error
	switch {
	case errors.Is(err, config.ErrNotFound), errors.Is(err, config.ErrProfileMissing):
		problem = output.Wrap(output.CodeNotFound, message, false, err)
	case errors.Is(err, config.ErrConflict):
		problem = output.Wrap(output.CodeConflict, message, false, err)
	case errors.Is(err, config.ErrUnsafePath), errors.Is(err, config.ErrUnmanaged):
		problem = output.Wrap(output.CodeAuthorizationDenied, message, false, err)
	case errors.Is(err, config.ErrSourceAuth):
		problem = output.Wrap(output.CodeAuthorizationDenied, message, false, err)
	case errors.Is(err, config.ErrSourceGit):
		problem = output.Wrap(output.CodeDependencyUnavailable, message, true, err)
	default:
		problem = output.Wrap(output.CodeUsage, message, false, err)
	}
	return problem.WithDetail("reason", err.Error())
}
