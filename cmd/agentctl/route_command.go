package main

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
)

func (a *app) routeCommand(renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl route explain|resolve|status|override ...", false)
	}
	switch args[0] {
	case "explain":
		return a.routeExplainArgs(renderer, c, args[1:])
	case "resolve":
		return a.routeResolveCommand(renderer, c, args[1:])
	case "status":
		return a.routeStatusCommand(renderer, c, args[1:])
	case "override":
		return a.routeOverrideCommand(renderer, c, args[1:])
	default:
		return output.NewError(output.CodeUsage, "usage: agentctl route explain|resolve|status|override ...", false).WithDetail("subcommand", args[0])
	}
}

func (a *app) routeExplainArgs(renderer output.Renderer, c common, args []string) *output.Error {
	var queryParts []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--":
			queryParts = append(queryParts, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(args[i], "-") {
				return output.NewError(output.CodeUsage, "unknown route flag", false).WithDetail("flag", args[i])
			}
			queryParts = append(queryParts, args[i])
		}
	}
	query := strings.TrimSpace(strings.Join(queryParts, " "))
	if query == "" {
		return output.NewError(output.CodeUsage, "route explain requires a host or model selector", false)
	}
	return a.routeExplainQuery(renderer, c, query)
}

func (a *app) routeResolveCommand(renderer output.Renderer, c common, args []string) *output.Error {
	req := route.ResolveRequest{
		State: route.DefaultResolveState,
		Mode:  route.ResolveModeCLI,
	}
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if seen[flag] {
			return output.NewError(output.CodeUsage, "duplicate route resolve flag", false).WithDetail("flag", flag)
		}
		seen[flag] = true
		switch flag {
		case "--work", "--state", "--mode", "--repo", "--instances", "--host", "--fanout", "--linked-hosts":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return output.NewError(output.CodeUsage, flag+" requires a nonempty value", false).WithDetail("flag", flag)
			}
			i++
			val := strings.TrimSpace(args[i])
			switch flag {
			case "--work":
				req.Work = val
			case "--state":
				req.State = val
			case "--mode":
				req.Mode = val
			case "--repo":
				req.Repo = val
			case "--instances":
				req.Instances = splitCSV(val)
			case "--host":
				req.Host = val
			case "--fanout":
				n, err := route.ParseFanout(val)
				if err != nil {
					return output.NewError(output.CodeUsage, err.Error(), false).WithDetail("flag", flag)
				}
				req.Fanout = n
			case "--linked-hosts":
				hosts, err := route.ParseLinkedHosts(splitCSV(val))
				if err != nil {
					return output.NewError(output.CodeUsage, err.Error(), false).WithDetail("flag", flag)
				}
				req.LinkedHosts = hosts
			}
		default:
			return output.NewError(output.CodeUsage, "unknown route resolve flag", false).WithDetail("flag", flag)
		}
	}
	if req.Work == "" {
		return output.NewError(output.CodeUsage, "route resolve requires --work <work>", false)
	}

	_, profile, problem := a.resolveProfile(c)
	if problem != nil {
		return problem
	}

	now := a.now()
	if strings.EqualFold(req.Mode, route.ResolveModeT3) && strings.EqualFold(req.State, route.DefaultResolveState) && req.Host == "" && !seen["--linked-hosts"] && a.getenv != nil {
		req.LinkedHosts = route.PublishedLinkedHosts(a.getenv("HOME"), profile, now)
	}
	facts, factsStatus := loadProfileCapacityFacts(profile, now)
	req.FactsStatus = factsStatus
	usableFacts := facts
	if factsStatus != capacity.StatusOK {
		usableFacts = nil
	}

	overrides, problem := loadRouteOverrides()
	if problem != nil {
		return problem
	}

	var recent []capacity.Launch
	if profile.Capacity != nil {
		maxAge := time.Duration(profile.Capacity.MaxAge()) * time.Second
		if launches, err := a.recentPoolLaunches(context.Background(), c, now, maxAge); err == nil {
			recent = launches
		} else {
			renderer = renderer.WithWarnings(output.Warning{Code: "capacity_recent_launches_unread", Message: "placement ignored recent launches because the journal could not be read"})
		}
	}

	result, err := route.Resolve(req, profile, usableFacts, overrides, recent, now)
	if err != nil {
		return output.Wrap(output.CodeUsage, "route resolve failed", false, err).WithDetail("cause", err.Error())
	}

	fields := []output.Field{
		{Name: "work", Value: result.Work},
		{Name: "state", Value: result.State},
		{Name: "mode", Value: result.Mode},
		{Name: "placement", Value: result.Placement},
	}
	if result.Host != "" {
		fields = append(fields, output.Field{Name: "host", Value: result.Host})
	}
	if result.SpillReason != "" {
		fields = append(fields, output.Field{Name: "spill_reason", Value: result.SpillReason})
	}
	if result.CloudUnavailable {
		fields = append(fields, output.Field{Name: "cloud_unavailable", Value: "true"})
	}
	if result.Pool != "" {
		fields = append(fields, output.Field{Name: "pool", Value: result.Pool})
	}
	if result.Harness != "" {
		fields = append(fields, output.Field{Name: "harness", Value: result.Harness})
	}
	if result.Model != "" {
		fields = append(fields, output.Field{Name: "model", Value: result.Model})
	}
	if result.Account != "" {
		fields = append(fields, output.Field{Name: "account", Value: result.Account})
	}
	if result.T3ProviderInstanceID != "" {
		fields = append(fields, output.Field{Name: "t3_provider_instance_id", Value: result.T3ProviderInstanceID})
	}
	if len(result.MulticaRequires) > 0 {
		fields = append(fields, output.Field{Name: "multica_requires", Value: strings.Join(result.MulticaRequires, ",")})
	}
	if result.Account != "" {
		fields = append(fields, output.Field{Name: "effective_ceiling", Value: fmt.Sprintf("%.4f", result.EffectiveCeiling)})
	}
	lines := []output.Line{
		{Lead: "route", Fields: fields},
		{Lead: "reason", Fields: []output.Field{{Name: "detail", Value: result.Reason}}},
	}
	if len(result.ActiveOverrides) > 0 {
		for _, ov := range result.ActiveOverrides {
			lines = append(lines, output.Line{Lead: "override", Fields: []output.Field{
				{Name: "id", Value: ov.ID},
				{Name: "action", Value: ov.Action},
				{Name: "target", Value: ov.Target},
				{Name: "reason", Value: ov.Reason},
			}})
		}
	}
	if err := renderer.Success(output.Success{Result: result, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write route resolve output", false, err)
	}
	return nil
}

func (a *app) routeStatusCommand(renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) != 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl route status", false)
	}
	profileName, profile, problem := a.resolveProfile(c)
	if problem != nil {
		return problem
	}
	now := a.now()
	facts, factsStatus := loadProfileCapacityFacts(profile, now)
	var factsAge *int64
	if facts != nil {
		sec := int64(now.Sub(facts.GeneratedAt) / time.Second)
		factsAge = &sec
	}
	usableFacts := facts
	if factsStatus != capacity.StatusOK {
		usableFacts = nil
	}

	overridesPath, err := route.DefaultOverridesPath()
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve route overrides path", false, err)
	}
	allOverrides, err := route.LoadOverrides(overridesPath)
	if err != nil {
		return output.Wrap(output.CodeInternal, "read route overrides", false, err)
	}
	activeOverrides, expiredOverrides := route.ActiveOverrides(allOverrides, usableFacts, now)
	if activeOverrides == nil {
		activeOverrides = []route.RouteOverride{}
	}

	thisHost := ""
	if profile.Route != nil {
		thisHost = profile.Route.ThisHost
	}

	type accountStatus struct {
		Account                   string     `json:"account"`
		RoutingMode               string     `json:"routing_mode"`
		ReservePerDay             float64    `json:"reserve_per_day"`
		HoursToReset              *float64   `json:"hours_to_reset"`
		LongCeiling               float64    `json:"long_ceiling"`
		ShortCeiling              float64    `json:"short_ceiling"`
		BankedResetUnlocked       bool       `json:"banked_reset_unlocked"`
		ResetCreditsAvailable     float64    `json:"reset_credits_available,omitempty"`
		ResetCreditsNextExpiresAt *time.Time `json:"reset_credits_next_expires_at,omitempty"`
		LongWindow                string     `json:"long_window,omitempty"`
		LongUsedRatio             *float64   `json:"long_used_ratio,omitempty"`
		LongResetsAt              *time.Time `json:"long_resets_at,omitempty"`
	}

	longScoring := profile.RoutingPolicy.EffectiveScoring(capacity.TaskLengthLong, false)
	shortScoring := profile.RoutingPolicy.EffectiveScoring(capacity.TaskLengthShort, false)

	// No work or state is selected. Scoped overrides remain in the active list.
	globalOverrides := route.MatchingOverrides(activeOverrides, usableFacts, "", "", now)
	var accounts []accountStatus
	if usableFacts != nil {
		for _, acct := range usableFacts.Accounts {
			var longWin *capacity.Window
			var resetsAt *time.Time
			for i := range acct.Windows {
				w := &acct.Windows[i]
				if !capacity.IsShortWindow(w.Name) {
					if w.ResetsAt != nil && w.ResetsAt.After(now) && (resetsAt == nil || w.ResetsAt.After(*resetsAt)) {
						resetsAt = w.ResetsAt
					}
					if longWin == nil || w.UsedRatio > longWin.UsedRatio {
						longWin = w
					}
				}
			}
			if longWin == nil && len(acct.Windows) > 0 {
				longWin = &acct.Windows[0]
				if longWin.ResetsAt != nil && longWin.ResetsAt.After(now) {
					resetsAt = longWin.ResetsAt
				}
			}
			var longWinName string
			var longUsed *float64
			if longWin != nil {
				longWinName = longWin.Name
				u := longWin.UsedRatio
				longUsed = &u
			}
			var hours *float64
			if resetsAt != nil {
				hours = new(resetsAt.Sub(now).Hours())
			}
			cand := capacity.Candidate{
				Account:       acct.ID,
				Provider:      capacity.EffectiveProvider("", acct.ID),
				ReservePerDay: profile.RoutingPolicy.AccountReservePerDay(acct.ID),
			}
			route.ApplyCapacityOverrides(&cand, "", "", globalOverrides)
			cLong, unlocked := cand.DynamicCeiling(longScoring, resetsAt, acct.ResetCreditsAvailable, acct.ResetCreditsNextExpiresAt, now)
			cShort, _ := cand.DynamicCeiling(shortScoring, resetsAt, acct.ResetCreditsAvailable, acct.ResetCreditsNextExpiresAt, now)
			accounts = append(accounts, accountStatus{
				Account:                   acct.ID,
				RoutingMode:               profile.RoutingPolicy.AccountRoutingMode(acct.ID),
				ReservePerDay:             cand.EffectiveReservePerDay(),
				HoursToReset:              hours,
				LongCeiling:               cLong,
				ShortCeiling:              cShort,
				BankedResetUnlocked:       unlocked,
				ResetCreditsAvailable:     acct.ResetCreditsAvailable,
				ResetCreditsNextExpiresAt: acct.ResetCreditsNextExpiresAt,
				LongWindow:                longWinName,
				LongUsedRatio:             longUsed,
				LongResetsAt:              resetsAt,
			})
		}
	}

	var workTypes, statePools []string
	if profile.RoutingPolicy != nil {
		for k := range profile.RoutingPolicy.WorkTypes {
			workTypes = append(workTypes, k)
		}
		sort.Strings(workTypes)
		for k := range profile.RoutingPolicy.StatePools {
			statePools = append(statePools, k)
		}
		sort.Strings(statePools)
	}

	payload := map[string]any{
		"profile":                         profileName,
		"this_host":                       thisHost,
		"routing_policy_configured":       profile.RoutingPolicy != nil,
		"work_types":                      workTypes,
		"state_pools":                     statePools,
		"scoring":                         longScoring,
		"facts_status":                    factsStatus,
		"facts_age_seconds":               factsAge,
		"accounts":                        accounts,
		"overrides_path":                  overridesPath,
		"active_overrides":                activeOverrides,
		"expired_overrides_pending_prune": len(expiredOverrides),
	}

	lines := []output.Line{
		{Lead: "route-status", Fields: []output.Field{
			{Name: "profile", Value: profileName},
			{Name: "this_host", Value: thisHost},
			{Name: "policy", Value: fmt.Sprintf("%t", profile.RoutingPolicy != nil)},
			{Name: "facts", Value: factsStatus},
			{Name: "active_overrides", Value: fmt.Sprintf("%d", len(activeOverrides))},
		}},
	}
	for _, acct := range accounts {
		hours := "unknown"
		if acct.HoursToReset != nil {
			hours = fmt.Sprintf("%.2f", *acct.HoursToReset)
		}
		usedStr := "unknown"
		if acct.LongUsedRatio != nil {
			usedStr = fmt.Sprintf("%.2f", *acct.LongUsedRatio)
		}
		lines = append(lines, output.Line{Lead: "account", Fields: []output.Field{
			{Name: "id", Value: acct.Account},
			{Name: "mode", Value: acct.RoutingMode},
			{Name: "used", Value: usedStr},
			{Name: "reserve_per_day", Value: strconv.FormatFloat(acct.ReservePerDay, 'f', -1, 64)},
			{Name: "hours_to_reset", Value: hours},
			{Name: "long_ceiling", Value: strconv.FormatFloat(acct.LongCeiling, 'f', -1, 64)},
			{Name: "unlocked", Value: fmt.Sprintf("%t", acct.BankedResetUnlocked)},
		}})
	}
	for _, ov := range activeOverrides {
		lines = append(lines, output.Line{Lead: "override", Fields: []output.Field{
			{Name: "id", Value: ov.ID},
			{Name: "action", Value: ov.Action},
			{Name: "target", Value: ov.Target},
			{Name: "reason", Value: ov.Reason},
		}})
	}

	if err := renderer.Success(output.Success{Result: payload, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write route status output", false, err)
	}
	return nil
}

func (a *app) routeOverrideCommand(renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) == 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl route override set|list|clear ...", false)
	}
	switch args[0] {
	case "set":
		return a.routeOverrideSet(renderer, c, args[1:])
	case "list":
		return a.routeOverrideList(renderer, c, args[1:])
	case "clear":
		return a.routeOverrideClear(renderer, c, args[1:])
	default:
		return output.NewError(output.CodeUsage, "usage: agentctl route override set|list|clear ...", false).WithDetail("subcommand", args[0])
	}
}

func (a *app) routeOverrideSet(renderer output.Renderer, c common, args []string) *output.Error {
	var ov route.RouteOverride
	var expiresRaw, preset string
	actionCount := 0
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if seen[flag] {
			return output.NewError(output.CodeUsage, "duplicate route override flag", false).WithDetail("flag", flag)
		}
		seen[flag] = true
		switch flag {
		case "--prefer", "--pin", "--drain", "--exclude", "--reserve", "--preset", "--reserve-per-day", "--work", "--state", "--ceiling", "--expires", "--until-reset", "--until-reset-consumed", "--reason":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return output.NewError(output.CodeUsage, flag+" requires a nonempty value", false).WithDetail("flag", flag)
			}
			i++
			val := strings.TrimSpace(args[i])
			switch flag {
			case "--preset":
				if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" || strings.HasPrefix(args[i+1], "--") {
					return output.NewError(output.CodeUsage, "--preset requires a preset name and target", false)
				}
				i++
				preset, ov.Target = val, strings.TrimSpace(args[i])
				actionCount++
			case "--reserve", "--prefer", "--pin", "--drain", "--exclude":
				ov.Action, ov.Target = strings.TrimPrefix(flag, "--"), val
				actionCount++
			case "--work":
				ov.Work = splitCSV(val)
			case "--state":
				ov.State = splitCSV(val)
			case "--ceiling", "--reserve-per-day":
				f, err := strconv.ParseFloat(val, 64)
				if err != nil {
					return output.NewError(output.CodeUsage, flag+" must be a float between 0 and 1", false)
				}
				if flag == "--ceiling" {
					ov.Ceiling = &f
				} else {
					ov.ReservePerDay = &f
				}
			case "--expires":
				expiresRaw = val
			case "--until-reset":
				ov.UntilResetAccount = val
			case "--until-reset-consumed":
				ov.UntilResetConsumedAccount = val
			case "--reason":
				ov.Reason = val
			}
		default:
			return output.NewError(output.CodeUsage, "unknown route override flag", false).WithDetail("flag", flag)
		}
	}
	if actionCount != 1 {
		return output.NewError(output.CodeUsage, "route override set requires exactly one of --prefer, --pin, --drain, --exclude, --reserve, or --preset", false)
	}

	if preset != "" {
		// A preset expires against one account, even when its ID is also a provider.
		ov.AccountOnly = true
		if (preset == "burn-credit" || preset == "sprint") && (ov.Ceiling != nil || ov.ReservePerDay != nil) {
			return output.NewError(output.CodeUsage, preset+" fixes both --ceiling and --reserve-per-day", false)
		}
		autoStop := expiresRaw == "" && ov.UntilResetAccount == "" && ov.UntilResetConsumedAccount == ""
		switch preset {
		case "burn-credit":
			ov.Action, ov.Ceiling, ov.ReservePerDay = route.OverrideActionDrain, new(1.0), new(0.0)
			if autoStop {
				ov.UntilResetConsumedAccount = ov.Target
			}
		case "protect", "sprint":
			ov.Action = route.OverrideActionReserve
			if preset == "sprint" {
				ov.ReservePerDay, ov.Ceiling = new(0.0), new(0.98)
			} else if ov.ReservePerDay == nil {
				ov.ReservePerDay = new(0.10)
			}
			if autoStop {
				ov.UntilResetAccount = ov.Target
			}
		default:
			return output.NewError(output.CodeUsage, "--preset must be burn-credit, protect, or sprint", false)
		}
	}
	now := a.now()
	if expiresRaw != "" {
		dur, err := route.ParseOverrideDuration(expiresRaw)
		if err != nil {
			return output.Wrap(output.CodeUsage, "invalid --expires duration", false, err)
		}
		t := now.UTC().Add(dur)
		ov.ExpiresAt = &t
	}

	var facts *capacity.Facts
	if _, profile, problem := a.resolveProfile(c); problem == nil {
		loaded, status := loadProfileCapacityFacts(profile, now)
		if status == capacity.StatusOK {
			facts = loaded
		}
	}
	if ov.UntilResetAccount != "" {
		resetsAt, ok := route.AccountLongResetAt(facts, ov.UntilResetAccount)
		if !ok || resetsAt == nil {
			return output.NewError(output.CodeCapabilityUnavailable, fmt.Sprintf("cannot snapshot reset timestamp for account %q: usable capacity facts with resets_at are required", ov.UntilResetAccount), false)
		}
		ov.UntilResetAt = resetsAt
	}
	if ov.UntilResetConsumedAccount != "" {
		credits, ok := route.AccountResetCredits(facts, ov.UntilResetConsumedAccount)
		if !ok || credits <= 0 {
			return output.NewError(output.CodeCapabilityUnavailable, fmt.Sprintf("cannot snapshot reset credits for account %q: account has no available reset_credits_available in capacity facts", ov.UntilResetConsumedAccount), false)
		}
		ov.InitialResetCredits = &credits
	}

	path, err := route.DefaultOverridesPath()
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve route overrides path", false, err)
	}
	added, pruned, err := route.AddOverride(path, ov, facts, now)
	if err != nil {
		return output.Wrap(output.CodeUsage, "save route override", false, err)
	}

	payload := map[string]any{
		"override": added,
		"path":     path,
		"pruned":   pruned,
	}
	lines := []output.Line{{Lead: "override", Fields: []output.Field{
		{Name: "id", Value: added.ID},
		{Name: "action", Value: added.Action},
		{Name: "target", Value: added.Target},
		{Name: "pruned", Value: fmt.Sprintf("%d", pruned)},
	}}}
	if err := renderer.Success(output.Success{Result: payload, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write route override output", false, err)
	}
	return nil
}

func (a *app) routeOverrideList(renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) != 0 {
		return output.NewError(output.CodeUsage, "usage: agentctl route override list", false)
	}
	now := a.now()
	var facts *capacity.Facts
	if _, profile, problem := a.resolveProfile(c); problem == nil {
		loaded, status := loadProfileCapacityFacts(profile, now)
		if status == capacity.StatusOK {
			facts = loaded
		}
	}
	path, err := route.DefaultOverridesPath()
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve route overrides path", false, err)
	}
	all, err := route.LoadOverrides(path)
	if err != nil {
		return output.Wrap(output.CodeInternal, "read route overrides", false, err)
	}
	active, expired := route.ActiveOverrides(all, facts, now)
	if active == nil {
		active = []route.RouteOverride{}
	}
	payload := map[string]any{
		"path":                  path,
		"overrides":             active,
		"expired_pending_prune": len(expired),
	}
	lines := make([]output.Line, 0, len(active)+1)
	if len(active) == 0 {
		lines = append(lines, output.Line{Lead: "overrides", Fields: []output.Field{{Name: "active", Value: "0"}, {Name: "expired_pending_prune", Value: fmt.Sprintf("%d", len(expired))}}})
	} else {
		for _, ov := range active {
			lines = append(lines, output.Line{Lead: "override", Fields: []output.Field{
				{Name: "id", Value: ov.ID},
				{Name: "action", Value: ov.Action},
				{Name: "target", Value: ov.Target},
				{Name: "reason", Value: ov.Reason},
			}})
		}
	}
	if err := renderer.Success(output.Success{Result: payload, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write route override list output", false, err)
	}
	return nil
}

func (a *app) routeOverrideClear(renderer output.Renderer, c common, args []string) *output.Error {
	var id string
	clearAll := false
	for _, arg := range args {
		if arg == "--all" {
			clearAll = true
		} else if strings.HasPrefix(arg, "-") {
			return output.NewError(output.CodeUsage, "unknown route override clear flag", false).WithDetail("flag", arg)
		} else if id == "" {
			id = arg
		} else {
			return output.NewError(output.CodeUsage, "usage: agentctl route override clear [<id>|--all]", false)
		}
	}
	if clearAll == (id != "") {
		return output.NewError(output.CodeUsage, "specify either <id> or --all", false)
	}
	now := a.now()
	var facts *capacity.Facts
	if _, profile, problem := a.resolveProfile(c); problem == nil {
		loaded, status := loadProfileCapacityFacts(profile, now)
		if status == capacity.StatusOK {
			facts = loaded
		}
	}
	path, err := route.DefaultOverridesPath()
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve route overrides path", false, err)
	}
	removed, pruned, err := route.ClearOverrides(path, id, clearAll, facts, now)
	if err != nil {
		return output.Wrap(output.CodeUsage, "clear route overrides", false, err)
	}
	payload := map[string]any{
		"path":    path,
		"removed": removed,
		"pruned":  pruned,
	}
	lines := []output.Line{{Lead: "overrides", Fields: []output.Field{
		{Name: "removed", Value: fmt.Sprintf("%d", removed)},
		{Name: "pruned", Value: fmt.Sprintf("%d", pruned)},
	}}}
	if err := renderer.Success(output.Success{Result: payload, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write route override clear output", false, err)
	}
	return nil
}

func loadProfileCapacityFacts(profile config.Profile, now time.Time) (*capacity.Facts, string) {
	if profile.Capacity == nil || strings.TrimSpace(profile.Capacity.File) == "" {
		return nil, capacity.StatusNotConfigured
	}
	maxAge := time.Duration(profile.Capacity.MaxAge()) * time.Second
	return capacity.Load(profile.Capacity.File, maxAge, now)
}

func loadRouteOverrides() ([]route.RouteOverride, *output.Error) {
	path, err := route.DefaultOverridesPath()
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "resolve route overrides path", false, err)
	}
	overrides, err := route.LoadOverrides(path)
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "read route overrides", false, err)
	}
	return overrides, nil
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
