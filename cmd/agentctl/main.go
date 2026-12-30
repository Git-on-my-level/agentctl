package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/adapter"
	"github.com/Git-on-my-level/agentctl/internal/anxrun"
	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/cursorcloud"
	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/knowledgecmd"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/route"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/supervisor"
	"github.com/Git-on-my-level/agentctl/internal/updatecheck"
)

var version = "0.1.0-dev"

const (
	awaitMulticaReprobeInterval      = 2 * time.Second
	awaitMulticaReprobeTimeout       = 10 * time.Second
	awaitMulticaMaxConsecutiveErrors = 3
)

type app struct {
	load5 func() float64
	// Tests inject worker creation/receipt faults without launching a native CLI.
	startDetachedWorker func(*exec.Cmd) error
	// cursorSnapshot reads a cursor-cloud run for await --watch-remote; nil
	// runs the launcher's snapshot helper.
	cursorSnapshot        cursorSnapshotFunc
	queuedWorkerOwner     func(int) *model.LaunchIdentity
	openCodeRecoveryDelay func(attempt int, retryAfterMS int64) time.Duration
	// nativeEventWriter injects storage faults in lifecycle tests; nil uses the journal.
	nativeEventWriter func(context.Context, *store.Journal, model.Execution, adapter.Event) (model.Execution, error)

	startUpdateWorker func(common) error
	startANXWorker    func(common, string) error
	stdout, stderr    io.Writer
	stdin             io.Reader
	stdinIsTerminal   func() bool
	getenv            func(string) string
	now               func() time.Time
	// processProof overrides host process-identity checks. Production leaves it
	// nil and reads the kernel process table; tests inject a deterministic proof.
	processProof func(processIdentity) processProof
	updateNotice func(context.Context, string, common) *output.Warning
	// liveOwners overrides the host process scan that defers binary updates while execution owners run.
	liveOwners func() ([]string, error)
	// supervisorHealthProbe overrides the owner-only supervisor status RPC that
	// doctor folds into its readiness report. Production leaves it nil and
	// dials the socket; tests inject a bounded fake health response.
	supervisorHealthProbe func(context.Context) (supervisor.Status, error)
	// multicaReprobeTimeout and multicaReprobeFn allow tests to bound and
	// intercept Multica authority refreshes during await.
	multicaReprobeTimeout time.Duration
	multicaReprobeFn      func(context.Context, common, model.Execution) *output.Error
	// inlineErrors writes full error documents to stdout, as the detached
	// worker does; in-process tests use it to assert error details.
	inlineErrors bool
}
type common struct {
	mode                                                        output.Mode
	profile, contextFile, configPath, configBundle, journalPath string
	explain                                                     bool
	// jsonRequested records an explicit --json or --output json; help is plain
	// text otherwise.
	jsonRequested bool
	// wrote is shared by every copy of one invocation's options.
	wrote *atomic.Bool
	// journalBusyBudget bounds internal retry of journal lock contention; 0
	// keeps the historical two-attempt open.
	journalBusyBudget     time.Duration
	journalBusyBudgetFlag string
	journalBusyBudgetSet  bool
}

// noteWrite records that this invocation committed or sent a write, which its
// error line reports as write_sent.
func (c common) noteWrite() {
	if c.wrote != nil {
		c.wrote.Store(true)
	}
}

func main() {
	// A cursor-cloud native invocation runs agentctl's Cloud Agents API
	// helper and exits; it never reaches the command parser.
	cursorcloud.MaybeRunHelper()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(newApp().run(ctx, os.Args[1:]))
}
func newApp() *app {
	a := &app{load5: localLoad5, stdout: os.Stdout, stderr: os.Stderr, stdin: os.Stdin, stdinIsTerminal: func() bool {
		info, err := os.Stdin.Stat()
		return err == nil && info.Mode()&os.ModeCharDevice != 0
	}, getenv: os.Getenv, now: time.Now}
	a.startANXWorker = startANXWorker
	a.updateNotice = func(ctx context.Context, currentVersion string, c common) *output.Warning {
		statePath, policyPath, err := updatecheck.DefaultPaths(a.getenv)
		if err != nil {
			return nil
		}
		mode, err := updatecheck.ResolveMode(policyPath, a.getenv)
		if err != nil {
			return nil
		}
		options := updatecheck.Options{CurrentVersion: currentVersion, StatePath: statePath, Getenv: a.getenv}
		if mode == updatecheck.ModeAuto || a.skillsAutoDue(c) {
			if (mode == updatecheck.ModeAuto && updatecheck.Due(options)) || a.skillsAutoDue(c) {
				_ = startUpdateWorker(c)
			}
			if mode == updatecheck.ModeAuto || mode == updatecheck.ModeOff {
				return nil
			}
		}
		if mode == updatecheck.ModeOff {
			return nil
		}
		notice, _ := updatecheck.Check(ctx, options)
		if notice == nil {
			return nil
		}
		return &output.Warning{Code: "agentctl_update_available", Message: "a newer agentctl release is available; verify its published checksum before installing", Details: map[string]any{"current_version": notice.CurrentVersion, "latest_version": notice.LatestVersion, "release_url": notice.ReleaseURL}}
	}
	return a
}

func (a *app) run(ctx context.Context, args []string) int {
	if len(args) == 1 && args[0] == "_delegate-worker" {
		defer a.resumePendingUpdate(common{})
		return a.detachedNativeWorker(ctx)
	}
	commonArgs, rest, parseErr := a.parseCommon(args)
	commonArgs.wrote = &atomic.Bool{}
	renderer := output.Renderer{Mode: commonArgs.mode, Writer: a.stdout, ErrorWriter: a.stderr, FullErrors: commonArgs.explain, HelpCommand: helpCommandFor(rest),
		WriteSent: func(problem *output.Error) bool {
			return commonArgs.wrote.Load() || mayWriteFiles(rest, problem.Code)
		}}
	if a.inlineErrors {
		renderer.ErrorWriter = nil
	}
	if parseErr != nil {
		return a.fail(renderer, output.NewError(output.CodeUsage, parseErr.Error(), false))
	}
	if invocationAllowsAutomaticMaintenance(rest) {
		defer a.resumePendingUpdate(commonArgs)
		renderer = a.startAutomaticMaintenance(ctx, renderer, commonArgs)
	}
	if len(rest) == 0 {
		return a.help(renderer, commonArgs, nil)
	}
	// Discovery must keep working even with a malformed budget override.
	if topic, ok := inlineHelpTopic(rest); ok {
		return a.help(renderer, commonArgs, strings.Fields(topic))
	}
	switch rest[0] {
	case "help", "--help", "-h", "portable", "version", "--version", "_install-self", "_update-installed", "_journal-compat":
	default:
		budget, budgetErr := resolveJournalBusyBudget(rest[0], commonArgs.journalBusyBudgetFlag, commonArgs.journalBusyBudgetSet, a.getenv)
		if budgetErr != nil {
			return a.fail(renderer, output.NewError(output.CodeUsage, budgetErr.Error(), false))
		}
		commonArgs.journalBusyBudget = budget
	}
	var err *output.Error
	switch rest[0] {
	case "_anx-flush-worker":
		return a.anxFlushWorker(ctx, commonArgs)
	case "_update-worker":
		return a.updateWorker(ctx, commonArgs)
	case "_update-installed":
		return a.updateInstalled(rest[1:])
	case "_install-self":
		return a.installSelf(ctx, rest[1:])
	case "_journal-compat":
		return a.journalCompat(rest[1:])
	case "update":
		err = a.updateCommand(ctx, renderer, commonArgs, rest[1:])
	case "help", "--help", "-h":
		return a.help(renderer, commonArgs, rest[1:])
	case "portable":
		return a.help(renderer, commonArgs, rest)
	case "version", "--version":
		if len(rest) != 1 {
			return a.fail(renderer, unexpectedArgument("version", rest[1]))
		}
		_ = renderer.Success(output.Success{Result: map[string]any{"version": version}, Lines: []output.Line{{Lead: "agentctl", Fields: []output.Field{{Name: "version", Value: version}}}}})
		return 0
	case "id":
		err = a.idCommand(renderer, rest[1:])
	case "route":
		err = a.routeCommand(renderer, commonArgs, rest[1:])
	case "doctor":
		err = a.doctor(ctx, renderer, commonArgs, rest[1:])
	case "children":
		err = a.children(ctx, renderer, commonArgs, rest[1:])
	case "identity":
		err = a.identityCommand(ctx, renderer, commonArgs, rest[1:])
	case "orient":
		err = a.orient(ctx, renderer, commonArgs, rest[1:])
	case "status":
		err = a.status(ctx, renderer, commonArgs, rest[1:])
	case "recent", "list":
		err = a.recent(ctx, renderer, commonArgs, rest[1:])
	case "inbox":
		err = a.inbox(ctx, renderer, commonArgs, rest[1:])
	case "reconcile":
		err = a.reconcile(ctx, renderer, commonArgs, rest[1:])
	case "workspace":
		err = a.workspaceCommand(ctx, renderer, commonArgs, rest[1:])
	case "events":
		err = a.events(ctx, renderer, commonArgs, rest[1:])
	case "result":
		err = a.result(ctx, renderer, commonArgs, rest[1:])
	case "await":
		return a.await(ctx, renderer, commonArgs, rest[1:])
	case "await-any":
		return a.awaitAny(ctx, renderer, commonArgs, rest[1:])
	case "run":
		err = a.runNative(ctx, renderer, commonArgs, rest[1:])
	case "dispatch":
		err = a.dispatchCommand(ctx, renderer, commonArgs, rest[1:])
	case "admission":
		err = a.admissionCommand(ctx, renderer, commonArgs, rest[1:])
	case "delegate":
		err = a.delegateCommand(ctx, renderer, commonArgs, rest[1:])
	case "fanout":
		err = a.fanout(ctx, renderer, commonArgs, rest[1:])
	case "attach":
		err = a.attachNative(ctx, renderer, commonArgs, rest[1:])
	case "cancel":
		err = a.cancelNative(ctx, renderer, commonArgs, rest[1:])
	case "steer":
		err = a.steerCommand(ctx, renderer, commonArgs, rest[1:])
	case "continue":
		err = a.continueCommand(ctx, renderer, commonArgs, rest[1:])
	case "subscribe":
		err = a.subscribeCommand(ctx, renderer, commonArgs, rest[1:])
	case "config":
		err = a.configCommand(ctx, renderer, commonArgs, rest[1:])
	case "skills":
		err = a.skillsCommand(ctx, renderer, commonArgs, rest[1:])
	case "data":
		err = a.dataCommand(ctx, renderer, commonArgs, rest[1:])
	case "bootstrap":
		err = a.bootstrapCommand(renderer, commonArgs, rest[1:])
	case "supervisor":
		err = a.supervisorCommand(ctx, renderer, commonArgs, rest[1:])
	case "promote":
		err = a.promoteCommand(ctx, renderer, commonArgs, rest[1:])
	case "knowledge", "context":
		err = a.knowledgeCommand(ctx, renderer, rest)
	case "capabilities":
		err = a.capabilitiesCommand(ctx, renderer, commonArgs, rest[1:])
	case "schema":
		err = a.schemaCommand(renderer, rest[1:])
	case "anx":
		err = a.anxCommand(ctx, renderer, commonArgs, rest[1:])
	case "examples":
		err = a.examplesCommand(renderer, rest[1:])
	default:
		err = output.NewError(output.CodeUsage, "unknown command", false).WithDetail("command", rest[0])
		if strings.HasPrefix(rest[0], "-") {
			err = output.NewError(output.CodeUsage, "unknown flag", false).WithDetail("flag", rest[0])
		}
		if rest[0] != "ps" && rest[0] != "agents" {
			if suggestion, ok := suggestCommand(rest[0]); ok {
				err = err.WithDetail("suggestion", suggestion).WithActions(output.NextAction{
					Label: "Show help for the closest command", Argv: []string{"agentctl", "help", suggestion},
					Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{},
				})
			}
		}
	}
	if err != nil {
		if err.Code == output.CodeUsage && len(err.NextActions) == 0 {
			err.NextActions = append(err.NextActions, output.NextAction{Label: "Show command usage", Argv: strings.Fields(helpCommandFor(rest)), Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
		}
		return a.fail(renderer, err)
	}
	return 0
}

func (a *app) startAutomaticMaintenance(ctx context.Context, renderer output.Renderer, c common) output.Renderer {
	if a.updateNotice != nil {
		if warning := a.updateNotice(ctx, version, c); warning != nil {
			renderer = renderer.WithWarnings(*warning)
		}
	}
	if settings, ok := a.anxSettings(c); ok && settings.Mode != "off" {
		if _, present, err := anxrun.OpenSpoolIfPresent(settings.SpoolDir); err == nil && present {
			a.scheduleANXFlush(c)
		}
	}
	return renderer
}

// Automatic release and managed-skill maintenance is separately authorized by
// operator policy, but it still must not make a command advertised as read-only
// perform hidden network or filesystem writes. Run it only alongside commands
// that are about to create external work. Explicit maintenance commands own
// their own side effects and therefore do not need this hook.
func invocationAllowsAutomaticMaintenance(args []string) bool {
	// A bare command only reports usage; it creates no external work.
	if len(args) < 2 {
		return false
	}
	for _, arg := range args[1:] {
		if arg == "--plan" || arg == "--help" || arg == "-h" {
			return false
		}
	}
	switch args[0] {
	case "run", "fanout", "promote", "dispatch", "continue":
		return true
	default:
		return false
	}
}

func inlineHelpTopic(args []string) (string, bool) {
	helpAt := -1
	command := ""
	if len(args) != 0 {
		command = args[0]
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		// A token consumed as a flag value is not a help request, even when
		// its text is --help. `continue exec --request-key --help` names a
		// request key, not the continue topic.
		if strings.HasPrefix(arg, "-") && commandFlagTakesValue(command, arg) {
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if arg == "--help" || arg == "-h" {
			helpAt = i
			break
		}
	}
	if helpAt < 0 {
		return "", false
	}
	// Help is about the command word, not positional ids or flag values.
	// Stop at the first flag so `delegate --request-file x --help` still
	// resolves the delegate topic.
	words := make([]string, 0, helpAt)
	for _, arg := range args[:helpAt] {
		if strings.HasPrefix(arg, "-") {
			break
		}
		words = append(words, arg)
	}
	if len(words) != 0 && words[0] == "help" {
		words = words[1:]
	}
	return strings.Join(words, " "), true
}

func (a *app) parseCommon(args []string) (common, []string, error) {
	// agentctl is an agent-first interface. JSON is the deterministic default;
	// humans can opt into the compact terminal projection with --output text.
	c := common{mode: output.JSON}
	rest := make([]string, 0, len(args))
	command := ""
	// `--json` is an alias for `--output json`, the spelling the shared JSON
	// contract asks every machine-output tool to accept. Mixing it with an
	// explicit `--output text` is refused rather than letting the last flag win.
	outputFlag, jsonFlag := "", false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		take := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s requires a value", arg)
			}
			i++
			return args[i], nil
		}
		switch arg {
		case "--output":
			// `knowledge compile --output <directory>` owns its output flag.
			// Global output selection remains available before the command, which
			// also makes the side-effect boundary obvious to an agent caller.
			if command == "knowledge" {
				rest = append(rest, arg)
				if i+1 >= len(args) {
					return c, nil, fmt.Errorf("%s requires a value", arg)
				}
				i++
				rest = append(rest, args[i])
				continue
			}
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			mode, e := output.ParseMode(v)
			if e != nil {
				return c, nil, e
			}
			if jsonFlag && mode != output.JSON {
				return c, nil, fmt.Errorf("--json conflicts with --output %s", v)
			}
			outputFlag = v
			c.mode = mode
			c.jsonRequested = mode == output.JSON
		case "--json":
			if outputFlag != "" && outputFlag != string(output.JSON) {
				return c, nil, fmt.Errorf("--json conflicts with --output %s", outputFlag)
			}
			jsonFlag = true
			c.jsonRequested = true
			c.mode = output.JSON
		case "--profile":
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			c.profile = v
		case "--context-file":
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			c.contextFile = v
		case "--config":
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			c.configPath = v
		case "--config-bundle":
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			c.configBundle = v
		case "--journal":
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			c.journalPath = v
		case "--journal-busy-budget":
			v, e := take()
			if e != nil {
				return c, nil, e
			}
			c.journalBusyBudgetFlag = v
			c.journalBusyBudgetSet = true
		case "--explain":
			c.explain = true
		default:
			rest = append(rest, arg)
			if command == "" && !strings.HasPrefix(arg, "-") {
				command = arg
			}
		}
	}
	if c.contextFile == "" && a.getenv != nil {
		c.contextFile = strings.TrimSpace(a.getenv("AGENTCTL_CONTEXT_FILE"))
	}
	return c, rest, nil
}

func (a *app) knowledgeCommand(ctx context.Context, renderer output.Renderer, args []string) *output.Error {
	result, textLines, err := knowledgecmd.Run(ctx, args, knowledgecmd.IO{Now: a.now})
	if err != nil {
		return output.Wrap(output.CodeUsage, "knowledge command failed", false, err).WithDetail("cause", err.Error())
	}
	lines := make([]output.Line, 0, len(textLines))
	for _, line := range textLines {
		lines = append(lines, output.Line{Lead: line})
	}
	if err := renderer.Success(output.Success{Result: result, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func (a *app) idCommand(renderer output.Renderer, args []string) *output.Error {
	if len(args) < 1 {
		return output.NewError(output.CodeUsage, "id requires generate or inspect", false)
	}
	switch args[0] {
	case "generate":
		if len(args) != 2 {
			return output.NewError(output.CodeUsage, "usage: agentctl id generate <type>", false)
		}
		typ := ids.Type(args[1])
		id, err := ids.New(typ)
		if err != nil {
			return output.Wrap(output.CodeUsage, "invalid ID type", false, err).WithDetail("allowed", ids.Types())
		}
		result := map[string]any{"id": id.String(), "type": id.Type(), "payload": id.Payload(), "encoding_version": ids.EncodingVersion, "word_list_digest": ids.WordListDigest()}
		if e := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: id.String(), Fields: []output.Field{{Name: "type", Value: id.Type()}, {Name: "payload", Value: id.Payload()}, {Name: "encoding", Value: ids.EncodingVersion}}}}}); e != nil {
			return output.Wrap(output.CodeInternal, "write output", false, e)
		}
	case "inspect":
		if len(args) != 2 {
			return output.NewError(output.CodeUsage, "usage: agentctl id inspect <id>", false)
		}
		id, err := ids.Parse(args[1])
		if err != nil {
			return output.Wrap(output.CodeUsage, "invalid ID", false, err).WithDetail("ref", args[1])
		}
		result := map[string]any{"id": id.String(), "type": id.Type(), "payload": id.Payload(), "encoding_version": ids.EncodingVersion, "word_list_digest": ids.WordListDigest()}
		if e := renderer.Success(output.Success{Result: result, Lines: []output.Line{{Lead: id.String(), Fields: []output.Field{{Name: "type", Value: id.Type()}, {Name: "payload", Value: id.Payload()}, {Name: "checksum", Value: "valid"}}}}}); e != nil {
			return output.Wrap(output.CodeInternal, "write output", false, e)
		}
	default:
		return output.NewError(output.CodeUsage, "id requires generate or inspect", false)
	}
	return nil
}

func (a *app) routeExplainQuery(renderer output.Renderer, c common, query string) *output.Error {
	catalog := route.NewCatalog("", nil, nil, "")
	path, err := configPath(c)
	if err != nil {
		return output.Wrap(output.CodeInternal, "resolve route config path", false, err)
	}
	resolution, configErr := config.Resolve(path, c.configBundle)
	if configErr == nil {
		_, profile, resolveErr := resolution.Config.ResolveProfile(c.profile)
		if resolveErr != nil {
			return mapConfigError("resolve route profile", resolveErr)
		}
		catalog = catalogFromProfile(profile)
	} else if !errors.Is(configErr, config.ErrNotFound) || c.configPath != "" || c.configBundle != "" || c.profile != "" {
		return mapConfigError("read route config", configErr)
	}
	result := route.Match(query, catalog)
	fields := []output.Field{{Name: "placement", Value: result.Placement.Mode}}
	if result.Placement.Kind != "" {
		fields = append(fields, output.Field{Name: "kind", Value: result.Placement.Kind})
	}
	if result.Placement.Host != "" {
		fields = append(fields, output.Field{Name: "host", Value: result.Placement.Host})
	}
	lines := []output.Line{{Lead: "route", Fields: fields}}
	for _, host := range result.Hosts {
		lines = append(lines, output.Line{Lead: "host", Fields: []output.Field{{Name: "id", Value: host.ID}}})
	}
	for _, modelHit := range result.Models {
		modelFields := []output.Field{{Name: "adapter", Value: modelHit.Adapter}}
		if modelHit.Model != "" {
			modelFields = append(modelFields, output.Field{Name: "model", Value: modelHit.Model})
		}
		if modelHit.Speed != "" {
			modelFields = append(modelFields, output.Field{Name: "speed", Value: modelHit.Speed})
		}
		lines = append(lines, output.Line{Lead: "model", Fields: modelFields})
	}
	if len(result.Unmatched) != 0 {
		lines = append(lines, output.Line{Lead: "unmatched", Fields: []output.Field{{Name: "tokens", Value: result.Unmatched}}})
	}
	var warnings []output.Warning
	var actions []output.NextAction
	if len(result.Unmatched) != 0 {
		warnings = append(warnings, output.Warning{Code: "route_unmatched_tokens", Message: "unmatched tokens do not influence routing; pass only a short reviewed host/model selector", Details: map[string]any{"tokens": result.Unmatched}})
	}
	switch result.Placement.Mode {
	case "remote":
		warnings = append(warnings, output.Warning{Code: "route_not_dispatched", Message: "route advice is read-only: no Multica issue, remote task, or agentctl execution handle was created", Details: map[string]any{"runtime_verified": false, "tracked_execution": false}})
		actions = append(actions, output.NextAction{Label: "Plan tracked Multica dispatch", Argv: []string{"agentctl", "dispatch", "--route", result.Placement.Host + " <model>", "--title", "<title>", "--prompt-file", "<path>", "--idempotency-key", "<stable-key>", "--plan"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{"replace placeholders with one reviewed concrete model, title, prompt file, and stable task key"}})
	case "need_this_host":
		warnings = append(warnings, output.Warning{Code: "route_this_host_unset", Message: "the configured route catalog does not identify this machine; local versus remote placement is unknown"})
		actions = append(actions, output.NextAction{Label: "Inspect route configuration", Argv: []string{"agentctl", "config", "show"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
	}
	if err := renderer.Success(output.Success{Result: result, Lines: lines, Warnings: warnings, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func catalogFromProfile(profile config.Profile) route.Catalog {
	thisHost, hosts, kind := "", map[string]string(nil), ""
	if profile.Route != nil {
		thisHost = profile.Route.ThisHost
		hosts = profile.Route.Hosts
		if profile.Route.Placement != nil {
			kind = profile.Route.Placement.Kind
		}
	}
	return route.NewCatalog(thisHost, hosts, preferredRecords(profile), kind)
}

func preferredRecords(profile config.Profile) []route.ModelRecord {
	if profile.AgentPreferences == nil {
		return nil
	}
	preferred := make([]route.ModelRecord, 0, len(profile.AgentPreferences.Preferred))
	for _, item := range profile.AgentPreferences.Preferred {
		preferred = append(preferred, route.ModelRecord{
			Adapter: item.Agent,
			Model:   item.Model,
			Speed:   item.Speed,
			Aliases: route.ParseUseForAliases(item.UseFor),
		})
	}
	return preferred
}

func offPolicyRunWarning(c common, adapter string, argv []string) *output.Warning {
	path, err := configPath(c)
	if err != nil {
		return nil
	}
	resolution, err := config.Resolve(path, c.configBundle)
	if err != nil {
		return nil
	}
	_, profile, err := resolution.Config.ResolveProfile(c.profile)
	if err != nil {
		return nil
	}
	records := preferredRecords(profile)
	if len(records) == 0 {
		return nil
	}
	model := route.NativeArgvModel(adapter, argv)
	if model == "" {
		return nil
	}
	if route.InPreferredTable(records, adapter, model) {
		return nil
	}
	return &output.Warning{
		Code:    "off_policy_run",
		Message: "native argv is not in the active profile's agent_preferences table; launching anyway because run remains caller-authoritative",
		Details: map[string]any{"adapter": adapter, "model": model},
	}
}

func (a *app) doctor(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	return a.doctorReadiness(ctx, renderer, c, args)
}

func (a *app) status(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) != 1 {
		return output.NewError(output.CodeUsage, "usage: agentctl status <execution-id>", false)
	}
	id, problem := parseExecutionRef(args[0], c)
	if problem != nil {
		return problem
	}
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	defer journal.Close()
	execution, err := journal.GetExecution(ctx, id)
	if err != nil {
		return mapStoreError("read execution", err)
	}
	if execution.RemoteForwarded() {
		journal.Close()
		return a.statusRemote(ctx, renderer, execution)
	}
	execution, physical, err := a.followOpenCodeRecovery(ctx, journal, execution)
	if err != nil {
		return mapStoreError("read automatic recovery chain", err)
	}
	var acknowledgement *store.ExecutionAcknowledgement
	ack, ackErr := journal.GetAcknowledgement(ctx, physical)
	if ackErr == nil {
		acknowledgement = &ack
	} else if !errors.Is(ackErr, store.ErrNotFound) {
		return mapStoreError("read execution acknowledgement", ackErr)
	}
	opts := executionWriteOptions{acknowledgement: acknowledgement, failure: parkedOpenCodeRateLimitFailure(execution)}
	if execution.State == model.StateFailed {
		outcome, err := journal.GetOutcome(ctx, physical)
		if err == nil {
			opts.failure = projectNativeFailure(outcome.Failure)
		} else if !errors.Is(err, store.ErrNotFound) {
			return mapStoreError("read execution outcome", err)
		}
	}
	_ = journal.Close()
	return writeExecutionReported(renderer, execution, "status", opts)
}

const (
	defaultUnreconciledResultLimit = 50
	maximumUnreconciledResultLimit = 200
)

type resultOptions struct {
	summary        bool
	contentOnly    bool
	requireContent bool
	requireSource  string
	minResultBytes int
	unreconciled   bool
	before         string
	labels         []string
	limit          int
}

const resultUsage = "usage: agentctl result <execution-id> [--content|--summary] [--allow-empty] [--require-result-source source] [--min-result-bytes n] | agentctl result --unreconciled [--label name ...] [--limit n] [--before execution-id] [--summary] [--allow-empty]"

func parseResult(args []string) (resultOptions, string, *output.Error) {
	opts := resultOptions{requireContent: true, limit: defaultUnreconciledResultLimit}
	reference := ""
	limitGiven := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--summary":
			opts.summary = true
		case "--content":
			opts.contentOnly = true
		case "--require-content":
			opts.requireContent = true
		case "--allow-empty":
			opts.requireContent = false
		case "--unreconciled":
			opts.unreconciled = true
		case "--before":
			if i+1 >= len(args) {
				return opts, "", output.NewError(output.CodeUsage, "--before requires a full execution ID", false)
			}
			i++
			if _, err := ids.ParseExecutionID(args[i]); err != nil {
				return opts, "", output.NewError(output.CodeUsage, "--before requires a full execution ID", false)
			}
			opts.before = args[i]
		case "--require-result-source":
			if i+1 >= len(args) {
				return opts, "", output.NewError(output.CodeUsage, "--require-result-source requires a value", false)
			}
			i++
			opts.requireSource = strings.TrimSpace(args[i])
			if opts.requireSource == "" {
				return opts, "", output.NewError(output.CodeUsage, "--require-result-source cannot be empty", false)
			}
		case "--min-result-bytes":
			if i+1 >= len(args) {
				return opts, "", output.NewError(output.CodeUsage, "--min-result-bytes requires a value", false)
			}
			i++
			value, err := strconv.Atoi(args[i])
			if err != nil || value < 0 {
				return opts, "", output.NewError(output.CodeUsage, "--min-result-bytes must be a non-negative integer", false)
			}
			opts.minResultBytes = value
		case "--label":
			if i+1 >= len(args) {
				return opts, "", output.NewError(output.CodeUsage, "--label requires a value", false)
			}
			i++
			value := strings.TrimSpace(args[i])
			if !validRunLabel(value) {
				return opts, "", output.NewError(output.CodeUsage, "--label must be an exact valid label", false).WithDetail("label", value)
			}
			opts.labels = append(opts.labels, value)
		case "--limit":
			if i+1 >= len(args) {
				return opts, "", output.NewError(output.CodeUsage, "--limit requires a value", false)
			}
			i++
			value, err := strconv.Atoi(strings.TrimSpace(args[i]))
			if err != nil || value < 1 || value > maximumUnreconciledResultLimit {
				return opts, "", output.NewError(output.CodeUsage, "--limit must be between 1 and 200", false)
			}
			opts.limit = value
			limitGiven = true
		default:
			if strings.HasPrefix(args[i], "-") {
				return opts, "", output.NewError(output.CodeUsage, "unknown result flag", false).WithDetail("flag", args[i])
			}
			if reference != "" {
				return opts, "", output.NewError(output.CodeUsage, "result accepts exactly one execution reference", false).WithDetail("reference", args[i])
			}
			reference = args[i]
		}
	}
	if opts.summary && opts.contentOnly {
		return opts, "", output.NewError(output.CodeUsage, "--content and --summary are mutually exclusive", false)
	}
	if opts.unreconciled {
		// Batch collection is a set operation. A positional reference, raw
		// content streaming, and single-result assertions all describe exactly
		// one execution and would silently change meaning across a set.
		if reference != "" {
			return opts, "", output.NewError(output.CodeUsage, "--unreconciled selects the uncollected set and cannot take an execution reference", false).WithDetail("reference", reference)
		}
		if opts.contentOnly {
			return opts, "", output.NewError(output.CodeUsage, "--content writes one exact result body and cannot be combined with --unreconciled", false)
		}
		if opts.requireSource != "" || opts.minResultBytes > 0 {
			return opts, "", output.NewError(output.CodeUsage, "--require-result-source and --min-result-bytes assert one result and cannot be combined with --unreconciled", false)
		}
		return opts, "", nil
	}
	if len(opts.labels) != 0 || limitGiven || opts.before != "" {
		return opts, "", output.NewError(output.CodeUsage, "--label, --limit, and --before are only valid with --unreconciled", false)
	}
	if reference == "" {
		return opts, "", output.NewError(output.CodeUsage, resultUsage, false)
	}
	return opts, reference, nil
}

func (a *app) result(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) < 1 {
		return output.NewError(output.CodeUsage, resultUsage, false)
	}
	opts, reference, problem := parseResult(args)
	if problem != nil {
		return problem
	}
	if opts.unreconciled {
		return a.resultUnreconciled(ctx, renderer, c, opts)
	}
	id, problem := parseExecutionRef(reference, c)
	if problem != nil {
		return problem
	}
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	defer journal.Close()
	execution, err := journal.GetExecution(ctx, id)
	if err != nil {
		return mapStoreError("read execution result", err)
	}
	execution, physical, err := a.followOpenCodeRecovery(ctx, journal, execution)
	if err != nil {
		return mapStoreError("read automatic recovery chain", err)
	}
	outcome, problem := executionResult(ctx, journal, execution, physical, opts, renderer.Mode)
	if problem != nil {
		return problem
	}
	_ = journal.Close()
	if opts.contentOnly {
		if outcome.Content == nil {
			return output.NewError(output.CodeNotFound, "execution has no stored text content", false).WithDetail("execution_id", id.String()).WithDetail("availability", outcome.Availability).WithDetail("unavailable_reason", outcome.UnavailableReason)
		}
		if _, err := io.WriteString(a.stdout, outcome.Content.Text); err != nil {
			return output.Wrap(output.CodeInternal, "write result content", false, err)
		}
		if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, physical, store.AcknowledgementResult); problem != nil {
			_, _ = fmt.Fprintln(a.stderr, "agentctl: result delivered but acknowledgement failed:", problem)
		}
		return nil
	}
	if problem := writeExecutionOutcome(renderer, execution, outcome); problem != nil {
		return problem
	}
	if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, physical, store.AcknowledgementResult); problem != nil {
		_, _ = fmt.Fprintln(a.stderr, "agentctl: result delivered but acknowledgement failed:", problem)
	}
	return nil
}

func executionResult(ctx context.Context, journal *store.Journal, execution model.Execution, physical ids.ExecutionID, opts resultOptions, mode output.Mode) (model.Outcome, *output.Error) {
	outcome, problem := physicalExecutionResult(ctx, journal, execution, physical, opts, mode)
	if problem != nil {
		return outcome, withRecoveryChain(problem, execution)
	}
	if physical != execution.ID {
		outcome.ExecutionID = execution.ID
		outcome.ResultRef = fmt.Sprintf("agentctl://%s/%s", execution.OriginHostID, execution.ID)
	}
	return outcome, nil
}

func physicalExecutionResult(ctx context.Context, journal *store.Journal, execution model.Execution, physical ids.ExecutionID, opts resultOptions, mode output.Mode) (model.Outcome, *output.Error) {
	id := execution.ID
	if execution.Observation.Integrity == model.IntegrityConflicted {
		return model.Outcome{}, outcomeError(output.CodeUnknownState, "execution evidence is conflicted", execution)
	}
	if !execution.State.Terminal() {
		problem := output.NewError(output.CodeInvalidState, "execution is not terminal", false).WithDetail("execution_id", id.String()).WithDetail("state", execution.State).WithDetail("last_operation_failure", execution.LastOperationFailure)
		if execution.State == model.StateAttention {
			// A plain wait stops on attention, so recommending it here would
			// return attention_required immediately and loop the caller.
			return model.Outcome{}, problem.WithActions(attentionNextActions(mode, execution)...)
		}
		if execution.State == model.StateStarting && execution.LastOperationFailure != nil {
			return model.Outcome{}, problem.WithActions(output.NextAction{Label: "Inspect dispatch failure before replaying the original key and inputs", Argv: []string{"agentctl", "status", id.String()}, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
		}
		return model.Outcome{}, problem.WithActions(output.NextAction{Label: "Wait for completion or attention", Argv: []string{"agentctl", "await", id.String()}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}})
	}
	outcome, err := journal.GetOutcome(ctx, physical)
	if errors.Is(err, store.ErrNotFound) {
		recordedAt := execution.UpdatedAt
		if execution.TerminalAt != nil {
			recordedAt = *execution.TerminalAt
		}
		availability := model.OutcomeLegacyNotRecorded
		if execution.Authority == model.AuthorityMultica {
			availability = model.OutcomeUnavailableAtSource
		}
		outcome = model.Outcome{SchemaVersion: model.SchemaVersion, ExecutionID: id, Revision: 1, State: execution.State, Availability: availability, RecordedAt: recordedAt, Source: execution.Adapter, ResultRef: fmt.Sprintf("agentctl://%s/%s", execution.OriginHostID, execution.ID)}
	} else if err != nil {
		return model.Outcome{}, mapStoreError("read execution outcome", err)
	}
	if outcome.Availability == model.OutcomeUnavailableAtSource && outcome.UnavailableReason == "" {
		outcome.UnavailableReason = "native_answer_missing"
		if execution.Authority == model.AuthorityMultica {
			outcome.UnavailableReason = "multica_result_route_unavailable"
		}
	}
	if opts.requireContent && outcome.Content == nil && outcome.Failure == nil {
		return outcome, output.NewError(output.CodeNotFound, "execution has no stored result content", false).WithDetail("execution_id", id.String()).WithDetail("availability", outcome.Availability).WithDetail("unavailable_reason", outcome.UnavailableReason)
	}
	if opts.requireSource != "" {
		if outcome.Content == nil || !resultSourceSatisfies(outcome.Content.Source, opts.requireSource) {
			actual := ""
			if outcome.Content != nil {
				actual = outcome.Content.Source
			}
			return outcome, output.NewError(output.CodeInvalidState, "result content source does not satisfy requirement", false).WithDetail("execution_id", id.String()).WithDetail("required_source", opts.requireSource).WithDetail("actual_source", actual)
		}
	}
	if opts.minResultBytes > 0 && (outcome.Content == nil || outcome.Content.Bytes < opts.minResultBytes) {
		actual := 0
		if outcome.Content != nil {
			actual = outcome.Content.Bytes
		}
		return outcome, output.NewError(output.CodeInvalidState, "result content is shorter than required", false).WithDetail("execution_id", id.String()).WithDetail("minimum_bytes", opts.minResultBytes).WithDetail("actual_bytes", actual)
	}
	if opts.summary && outcome.Content != nil {
		bounded := *outcome.Content
		if bounded.Text != bounded.Preview {
			bounded.Text = bounded.Preview
			bounded.Truncated = true
			bounded.SHA256 = ""
		}
		outcome.Content = &bounded
	}
	return outcome, nil
}

type unreconciledResultItem struct {
	ExecutionID   string            `json:"execution_id"`
	Labels        []string          `json:"labels"`
	Adapter       string            `json:"adapter"`
	Authority     model.Authority   `json:"authority"`
	State         model.State       `json:"state"`
	TerminalAt    *time.Time        `json:"terminal_at,omitempty"`
	Status        string            `json:"status"`
	Acknowledged  bool              `json:"acknowledged"`
	Outcome       *model.Outcome    `json:"outcome,omitempty"`
	RecoveryChain []ids.ExecutionID `json:"recovery_chain,omitempty"`
	SkipReason    string            `json:"skip_reason,omitempty"`
	SkipMessage   string            `json:"skip_message,omitempty"`
}

// resultUnreconciled collects the terminal executions whose result nobody has
// dereferenced. It is a bounded loop over the single-id path, not a second
// result contract: one unreadable execution is reported and skipped so a single
// conflicted item cannot strand the rest of a backlog.
func (a *app) resultUnreconciled(ctx context.Context, renderer output.Renderer, c common, opts resultOptions) *output.Error {
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	executions, err := journal.ListExecutions(ctx, false)
	if err != nil {
		_ = journal.Close()
		return mapStoreError("list unreconciled executions", err)
	}
	acks, err := journal.AcknowledgementIndex(ctx)
	if err != nil {
		_ = journal.Close()
		return mapStoreError("list execution acknowledgements", err)
	}
	// Resolve against all executions, including already acknowledged anchors.
	// Store order is ascending (created_at, full ID); the cursor is exclusive.
	end := len(executions)
	if opts.before != "" {
		end = -1
		for i, execution := range executions {
			if execution.ID.String() == opts.before {
				end = i
				break
			}
		}
		if end < 0 {
			_ = journal.Close()
			return output.NewError(output.CodeNotFound, "collection cursor execution not found in this journal", false)
		}
	}
	selected := make([]model.Execution, 0, opts.limit)
	total := 0
	for i := end - 1; i >= 0; i-- {
		execution := executions[i]
		if execution.RetryOf != nil {
			continue
		}
		eligibility := execution
		if execution.OpenCodeRecovery != nil {
			logical, physical, err := a.followOpenCodeRecovery(ctx, journal, execution)
			if err == nil && logical.State.Terminal() {
				// Older or physical-turn collectors may have stamped only
				// one member. Eligibility follows the delivered outcome.
				logical.ID = physical
				eligibility = logical
			}
		}
		if !acks.Unreconciled(eligibility) {
			continue
		}
		matched := true
		for _, wanted := range opts.labels {
			if !containsArg(execution.Labels, wanted) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		total++
		if len(selected) < opts.limit {
			selected = append(selected, execution)
		}
	}
	items := make([]unreconciledResultItem, 0, len(selected))
	collect := make([]ids.ExecutionID, 0, len(selected))
	for _, execution := range selected {
		labels := append([]string(nil), execution.Labels...)
		if labels == nil {
			labels = []string{}
		}
		item := unreconciledResultItem{ExecutionID: execution.ID.String(), Labels: labels, Adapter: execution.Adapter, Authority: execution.Authority, State: execution.State, TerminalAt: execution.TerminalAt}
		logical, physical, err := a.followOpenCodeRecovery(ctx, journal, execution)
		var outcome model.Outcome
		var problem *output.Error
		if err != nil {
			problem = mapStoreError("read automatic recovery chain", err)
		} else {
			item.State, item.TerminalAt, item.RecoveryChain = logical.State, logical.TerminalAt, logical.RecoveryChain
			outcome, problem = executionResult(ctx, journal, logical, physical, opts, renderer.Mode)
		}
		if problem != nil {
			item.Status = "skipped"
			item.SkipReason = string(problem.Code)
			item.SkipMessage = problem.Message
			items = append(items, item)
			continue
		}
		bounded := outcome
		item.Status = "collected"
		item.Outcome = &bounded
		collect = append(collect, collectionIDs(logical, physical)...)
		items = append(items, item)
	}
	_ = journal.Close()

	// Stamps are written after every result is materialized so a mid-batch
	// journal error cannot acknowledge work whose outcome was never produced.
	stamped, ackProblem := a.acknowledgeExecutions(ctx, c, collect, store.AcknowledgementResult)
	acknowledged := 0
	collected, skipped := 0, 0
	for i := range items {
		switch items[i].Status {
		case "collected":
			collected++
			if stamped[items[i].ExecutionID] {
				items[i].Acknowledged = true
				acknowledged++
			}
		default:
			skipped++
		}
	}
	warnings := []output.Warning{}
	if ackProblem != nil {
		warnings = append(warnings, output.Warning{
			Code:    "acknowledgement_incomplete",
			Message: "results were delivered but some acknowledgement stamps were not written; re-run to stamp the remainder",
			Details: map[string]any{"error": ackProblem.Message},
		})
	}
	if skipped != 0 {
		warnings = append(warnings, output.Warning{
			Code:    "unreconciled_items_skipped",
			Message: "some uncollected executions could not be dereferenced and remain unreconciled; retry without --before to revisit skipped results",
			Details: map[string]any{"skipped": skipped},
		})
	}
	lines := make([]output.Line, 0, len(items))
	for _, item := range items {
		fields := []output.Field{{Name: "status", Value: item.Status}, {Name: "state", Value: item.State}, {Name: "adapter", Value: item.Adapter}, {Name: "acknowledged", Value: item.Acknowledged}}
		if item.Outcome != nil {
			fields = append(fields, output.Field{Name: "availability", Value: item.Outcome.Availability}, output.Field{Name: "content", Value: item.Outcome.Content != nil})
		}
		if item.SkipReason != "" {
			fields = append(fields, output.Field{Name: "skip_reason", Value: item.SkipReason})
		}
		lines = append(lines, output.Line{Lead: item.ExecutionID, Fields: fields})
	}
	result := map[string]any{
		"executions":   items,
		"count":        len(items),
		"total":        total,
		"has_more":     total > len(items),
		"collected":    collected,
		"skipped":      skipped,
		"acknowledged": acknowledged,
		"host_local":   true,
	}
	actions := []output.NextAction{}
	if total > len(items) {
		actions = append(actions, output.NextAction{
			Label:   "Collect the remaining uncollected results",
			Argv:    unreconciledContinuation(c, opts, selected[len(selected)-1].ID.String()),
			Mutates: true, SideEffectClass: output.LocalOperationalWrite,
			Preconditions: []string{"cursor execution remains in the same journal", "skipped results remain unacknowledged; retry without --before to revisit them"},
		})
	}
	if err := renderer.Success(output.Success{Result: result, Lines: lines, Warnings: warnings, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write unreconciled results", false, err)
	}
	return nil
}

// commonScopeArgv rebuilds the global options that select configuration,
// profile, context and journal, so an executable next action runs in the same
// scope as the invocation that produced it.
func commonScopeArgv(c common) []string {
	var argv []string
	for _, flag := range []struct{ name, value string }{
		{"--profile", c.profile}, {"--context-file", c.contextFile},
		{"--config", c.configPath}, {"--config-bundle", c.configBundle},
		{"--journal", c.journalPath},
	} {
		if flag.value != "" {
			argv = append(argv, flag.name, flag.value)
		}
	}
	return argv
}

// Preserve the caller's scope and disclosure choices in executable next actions.
func unreconciledContinuation(c common, opts resultOptions, before string) []string {
	argv := append([]string{"agentctl", "--output", string(c.mode)}, commonScopeArgv(c)...)
	argv = append(argv, "result", "--unreconciled", "--limit", strconv.Itoa(opts.limit), "--before", before)
	for _, label := range opts.labels {
		argv = append(argv, "--label", label)
	}
	if opts.summary {
		argv = append(argv, "--summary")
	}
	if !opts.requireContent {
		argv = append(argv, "--allow-empty")
	}
	return argv
}

// acknowledgeExecutions stamps a bounded set under one write lease. Stamping is
// first-write-wins, so re-running a partially stamped batch is a no-op for the
// executions already collected.
func (a *app) acknowledgeExecutions(ctx context.Context, c common, executions []ids.ExecutionID, source string) (map[string]bool, *output.Error) {
	stamped := map[string]bool{}
	if len(executions) == 0 {
		return stamped, nil
	}
	journal, problem := a.openWriteContext(ctx, c)
	if problem != nil {
		return stamped, problem
	}
	defer journal.Close()
	for _, id := range executions {
		if _, _, err := journal.AcknowledgeExecution(ctx, id, source); err != nil {
			return stamped, mapStoreError("acknowledge terminal execution", err)
		}
		stamped[id.String()] = true
	}
	return stamped, nil
}

func resultSourceSatisfies(actual, required string) bool {
	actual = strings.ToLower(strings.TrimSpace(actual))
	required = strings.ToLower(strings.TrimSpace(required))
	if actual == required {
		return true
	}
	return required == "assistant" && (actual == "assistant_message_fallback" || actual == "assistant_terminal_result" || actual == "assistant_reasoning_fallback")
}

func (a *app) events(ctx context.Context, renderer output.Renderer, c common, args []string) *output.Error {
	if len(args) < 1 {
		return output.NewError(output.CodeUsage, "usage: agentctl events <execution-id> [--after-sequence n] [--limit n] [--kind kind]", false)
	}
	id, problem := parseExecutionRef(args[0], c)
	if problem != nil {
		return problem
	}
	query := contracts.EventQuery{}
	for i := 1; i < len(args); i++ {
		if i+1 >= len(args) {
			return missingFlagValue("events", args[i])
		}
		flag := args[i]
		value := args[i+1]
		i++
		switch flag {
		case "--after-sequence":
			number, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return output.Wrap(output.CodeUsage, "event pagination value must be a non-negative integer", false, err)
			}
			query.AfterSequence = number
		case "--limit":
			number, err := strconv.Atoi(value)
			if err != nil || number < 0 {
				return output.Wrap(output.CodeUsage, "event pagination value must be a non-negative integer", false, err)
			}
			query.Limit = number
		case "--kind":
			kind := model.EventKind(strings.ToLower(strings.TrimSpace(value)))
			switch kind {
			case model.EventStarted, model.EventProgress, model.EventAttention, model.EventArtifact, model.EventHealth, model.EventTerminal, model.EventPromoted, model.EventSuperseded, model.EventAcknowledged:
				query.Kinds = append(query.Kinds, kind)
			default:
				return output.NewError(output.CodeUsage, "unknown event kind", false).WithDetail("kind", value)
			}
		default:
			return output.NewError(output.CodeUsage, "unknown events flag", false).WithDetail("flag", flag)
		}
	}
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	defer journal.Close()
	events, err := journal.ListEvents(ctx, id, query)
	if err != nil {
		return mapStoreError("read events", err)
	}
	lines := make([]output.Line, 0, len(events))
	for _, event := range events {
		lines = append(lines, eventLine(event))
	}
	if err := renderer.Success(output.Success{Result: map[string]any{"events": events, "count": len(events)}, Lines: lines}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

func (a *app) await(ctx context.Context, renderer output.Renderer, c common, args []string) int {
	if len(args) < 1 {
		return a.fail(renderer, output.NewError(output.CodeUsage, "usage: agentctl await <execution-id> [--timeout duration | --no-timeout | --through-execution-deadline] [--ignore-attention] [--content] | agentctl await <execution-id> --watch-remote [--cwd <path>] [--poll-interval 30s] [--first-push-timeout 10m] [--stall-timeout 20m] [--until first-push|done|update]", false))
	}
	id, problem := parseExecutionRef(args[0], c)
	if problem != nil {
		return a.fail(renderer, problem)
	}
	if remoteWatchFlag(args[1:]) {
		return a.awaitWatchRemote(ctx, renderer, c, id, args[1:])
	}
	var timeout time.Duration
	var stallTimeout time.Duration
	noTimeout := false
	timeoutSet := false
	stallTimeoutSet := false
	throughExecutionDeadline := false
	stopAttention := true
	contentOnly := false
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--timeout":
			if i+1 >= len(args) {
				return a.fail(renderer, output.NewError(output.CodeUsage, "--timeout requires a duration", false))
			}
			i++
			value, err := time.ParseDuration(args[i])
			if err != nil || value <= 0 {
				return a.fail(renderer, output.NewError(output.CodeUsage, "timeout must be a positive Go duration", false))
			}
			timeout = value
			timeoutSet = true
		case "--stall-timeout":
			if i+1 >= len(args) {
				return a.fail(renderer, output.NewError(output.CodeUsage, "--stall-timeout requires a duration", false))
			}
			i++
			value, err := time.ParseDuration(args[i])
			if err != nil || value <= 0 {
				return a.fail(renderer, output.NewError(output.CodeUsage, "stall-timeout must be a positive Go duration", false))
			}
			stallTimeout = value
			stallTimeoutSet = true
		case "--no-timeout":
			noTimeout = true
		case "--through-execution-deadline":
			throughExecutionDeadline = true
		case "--content":
			contentOnly = true
		case "--stop-on-attention":
			stopAttention = true
		case "--ignore-attention":
			stopAttention = false
		default:
			return a.fail(renderer, output.NewError(output.CodeUsage, "unknown await flag", false).WithDetail("flag", args[i]))
		}
	}
	if boolCount(timeoutSet, noTimeout, throughExecutionDeadline) > 1 {
		return a.fail(renderer, output.NewError(output.CodeUsage, "--timeout, --no-timeout, and --through-execution-deadline are mutually exclusive", false))
	}
	deadline := time.Time{}
	lastMulticaReprobe := time.Time{}
	var poll time.Duration
	var lastRevision uint64
	consecutiveMulticaReprobeErrors := 0
	if timeoutSet {
		deadline = a.now().Add(timeout)
	}
	var waiter *store.Waiter
	var waiterID ids.ExecutionID
	defer func() {
		if waiter != nil {
			_ = waiter.Close()
		}
	}()
	for {
		if ctx.Err() != nil {
			return a.fail(renderer, output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", id.String()))
		}
		openCtx, cancelOpen := a.waitOpenContext(ctx, deadline)
		journal, openErr := a.openReadContext(openCtx, c)
		// Classify by whether the open's own deadline expired, captured before
		// cancelOpen makes every context report cancelled.
		openExpired := openCtx.Err() != nil
		cancelOpen()
		if openErr != nil {
			if ctx.Err() != nil {
				return a.fail(renderer, output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", id.String()))
			}
			if !deadline.IsZero() && openExpired {
				return a.fail(renderer, output.NewError(output.CodeTimeout, "await deadline elapsed while the journal was busy", true).WithDetail("execution_id", id.String()))
			}
			return a.fail(renderer, openErr)
		}
		host, _ := journal.HostID(ctx)
		execution, err := journal.GetExecution(ctx, id)
		physical := id
		if err == nil {
			execution, physical, err = a.followOpenCodeRecovery(ctx, journal, execution)
		}
		_ = journal.Close()
		if err != nil {
			return a.fail(renderer, mapStoreError("read awaited execution", err))
		}
		if waiterID != physical && !execution.State.Terminal() && execution.Observation.Integrity != model.IntegrityConflicted {
			// Coverage evidence is best effort; a read-only/full state volume
			// must not break the primary wait. Unknown coverage stays actionable.
			if waiter != nil {
				_ = waiter.Close()
			}
			waiterID = physical
			waiter, _ = store.RegisterWaiter(ctx, journal.Path(), physical)
		}
		poll = nextAwaitPoll(poll, execution.Revision != lastRevision)
		lastRevision = execution.Revision
		if throughExecutionDeadline && deadline.IsZero() && !execution.ProviderQueued() && !(execution.Admission != nil && execution.State.Terminal()) {
			if execution.DeadlineAt == nil {
				return a.fail(renderer, output.NewError(output.CodeCapabilityUnavailable, "execution has no recorded deadline", false).WithDetail("execution_id", id.String()).WithDetail("diagnostic_code", "execution_deadline_unavailable"))
			}
			// Allow bounded cancellation and terminal journaling after the native
			// execution deadline itself elapses.
			deadline = execution.DeadlineAt.Add(10 * time.Second)
		}
		if execution.ProviderQueued() && providerQueueLeaseExpired(execution, a.now()) {
			return a.fail(renderer, outcomeError(output.CodeExecutionUnknown, "provider admission owner lease expired", execution))
		}
		if execution.RemoteForwarded() {
			problem := a.awaitRemote(ctx, renderer, c, execution, args[1:], contentOnly, deadline)
			if problem != nil {
				return a.fail(renderer, problem)
			}
			return 0
		}
		if execution.State.Terminal() {
			return a.deliverAwaitTerminal(ctx, renderer, c, execution, physical, contentOnly)
		}
		if execution.Observation.Integrity == model.IntegrityConflicted {
			return a.fail(renderer, outcomeError(output.CodeUnknownState, "execution evidence is conflicted", execution))
		}
		if len(execution.RecoveryChain) > 1 && execution.State == model.StateStarting && execution.Liveness == model.LivenessUnreachable {
			return a.fail(renderer, outcomeError(output.CodeExecutionUnknown, "OpenCode recovery owner exited before recording the native launch", execution))
		}
		if execution.State == model.StateAttention && stopAttention {
			// The stop is only useful if the caller can escape it: point at
			// the authority evidence, the read-only re-check, and the
			// explicit wait that continues through attention.
			return a.fail(renderer, outcomeError(output.CodeAttentionRequired, "execution requires attention", execution).
				WithDetail("authority", string(execution.Authority)).
				WithActions(attentionNextActions(renderer.Mode, execution)...))
		}
		if observationAge(execution, a.now()) >= awaitDeadCheckGracePeriod {
			dead, proof, latest := a.checkAwaitLocalDead(ctx, c, execution, physical, host)
			if dead {
				orphaned := latest
				problem := outcomeError(output.CodeExecutionUnknown, fmt.Sprintf("execution process is dead (%s); marked orphaned", proof.Proof), orphaned).
					WithDetail("diagnostic_code", "execution_process_dead").
					WithDetail("process_proof", proof).
					WithDetail("observation_age_seconds", int(observationAge(orphaned, a.now()).Seconds()))
				return a.deliverAwaitError(ctx, renderer, c, orphaned, physical, problem)
			}
			// A concurrent completion or progress update can defeat orphaning.
			// Deliver terminal rows directly, even after the deadline.
			if latest.Revision != execution.Revision {
				if latest.State.Terminal() {
					return a.deliverAwaitTerminal(ctx, renderer, c, latest, physical, contentOnly)
				}
				if deadline.IsZero() || a.now().Before(deadline) {
					continue
				}
				execution = latest
			}
		}
		if !deadline.IsZero() && !a.now().Before(deadline) {
			return a.finishAwaitTimeout(ctx, renderer, c, execution, physical, host, stallTimeout, stallTimeoutSet, contentOnly)
		}
		if execution.Authority == model.AuthorityMultica && !execution.State.Terminal() && (lastMulticaReprobe.IsZero() || a.now().Sub(lastMulticaReprobe) >= awaitMulticaReprobeInterval) {
			probeCtx := ctx
			cancelProbe := func() {}
			var probeDeadline time.Time
			if !deadline.IsZero() {
				probeDeadline = deadline
			}
			if stallTimeoutSet {
				probeTimeout := a.multicaReprobeTimeout
				if probeTimeout <= 0 {
					probeTimeout = awaitMulticaReprobeTimeout
				}
				if stallTimeout > 0 && stallTimeout < probeTimeout {
					probeTimeout = stallTimeout
				}
				now := a.now()
				stallProbeDeadline := now.Add(probeTimeout)
				if stallAt := executionLastProgress(execution).Add(stallTimeout); stallAt.After(now) && stallAt.Before(stallProbeDeadline) {
					stallProbeDeadline = stallAt
				}
				if probeDeadline.IsZero() || stallProbeDeadline.Before(probeDeadline) {
					probeDeadline = stallProbeDeadline
				}
			}
			if !probeDeadline.IsZero() {
				probeCtx, cancelProbe = context.WithDeadline(ctx, probeDeadline)
			}
			reprobe := a.reprobeAwaitedMultica
			if a.multicaReprobeFn != nil {
				reprobe = a.multicaReprobeFn
			}
			problem := reprobe(probeCtx, c, execution)
			probeContextError := probeCtx.Err()
			cancelProbe()
			if ctx.Err() != nil {
				return a.fail(renderer, output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", id.String()))
			}
			// Reload the journal row before deciding on timeout or stall so
			// concurrent supervisor progress or terminalization is never lost.
			// Bound the reopen with waitOpenContext so a busy journal cannot
			// overrun --timeout or --stall-timeout by the full busy budget.
			openDeadline := deadline
			if !probeDeadline.IsZero() && (openDeadline.IsZero() || probeDeadline.Before(openDeadline)) {
				openDeadline = probeDeadline
			}
			openCtx, cancelOpen := a.waitOpenContext(ctx, openDeadline)
			freshJournal, openProblem := a.openReadContext(openCtx, c)
			if openProblem != nil {
				cancelOpen()
				return a.fail(renderer, openProblem)
			}
			latest, getErr := freshJournal.GetExecution(openCtx, physical)
			_ = freshJournal.Close()
			cancelOpen()
			if getErr != nil {
				return a.fail(renderer, mapStoreError("read execution", getErr))
			}
			execution = latest
			if execution.State.Terminal() {
				return a.deliverAwaitTerminal(ctx, renderer, c, execution, physical, contentOnly)
			}
			if !deadline.IsZero() && !a.now().Before(deadline) {
				return a.finishAwaitTimeout(ctx, renderer, c, execution, physical, host, stallTimeout, stallTimeoutSet, contentOnly)
			}
			if errors.Is(probeContextError, context.DeadlineExceeded) {
				lastMulticaReprobe = a.now()
				if stallTimeoutSet && executionQuietAge(execution, a.now()) >= stallTimeout {
					// Fall through to emit the stall timeout instead of hanging on a slow refresh.
				} else {
					consecutiveMulticaReprobeErrors++
					if consecutiveMulticaReprobeErrors >= awaitMulticaMaxConsecutiveErrors {
						return a.fail(renderer, output.NewError(output.CodeRemoteFailure, "refresh Multica execution timed out while awaiting", true).WithDetail("execution_id", execution.ID.String()).WithDetail("consecutive_failures", consecutiveMulticaReprobeErrors))
					}
					continue
				}
			} else if problem != nil {
				consecutiveMulticaReprobeErrors++
				lastMulticaReprobe = a.now()
				if stallTimeoutSet && executionQuietAge(execution, a.now()) >= stallTimeout {
					// Fall through to report the stall rather than masking it behind a refresh error.
				} else if !problem.Retryable || consecutiveMulticaReprobeErrors >= awaitMulticaMaxConsecutiveErrors {
					problem.WithDetail("consecutive_failures", consecutiveMulticaReprobeErrors)
					return a.fail(renderer, problem)
				} else {
					continue
				}
			} else {
				consecutiveMulticaReprobeErrors = 0
				lastMulticaReprobe = a.now()
				continue
			}
		}
		if stallTimeoutSet {
			age := executionQuietAge(execution, a.now())
			if age >= stallTimeout {
				execution, age = a.recheckAwaitStall(ctx, c, execution, stallTimeout, age)
				if execution.State.Terminal() {
					return a.deliverAwaitTerminal(ctx, renderer, c, execution, physical, contentOnly)
				}
			}
			if age >= stallTimeout {
				return a.fail(renderer, outcomeError(output.CodeTimeout, fmt.Sprintf("execution stalled (no progress for %s)", age.Round(time.Second)), execution).
					WithDetail("diagnostic_code", "execution_stalled").
					WithDetail("stalled", true).
					WithDetail("observation_age_seconds", int(age.Seconds())).
					WithDetail("stall_timeout_seconds", int(stallTimeout.Seconds())))
			}
		}
		timer := time.NewTimer(awaitPollPause(poll, deadline.Sub(a.now()), !deadline.IsZero()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return a.fail(renderer, output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", id.String()))
		case <-timer.C:
		}
	}
}

func (a *app) finishAwaitTimeout(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, physical ids.ExecutionID, host ids.HostID, stallTimeout time.Duration, stallTimeoutSet, contentOnly bool) int {
	problem, target := a.awaitTimeoutError(ctx, c, execution, physical, host, stallTimeout, stallTimeoutSet)
	if problem == nil {
		return a.deliverAwaitTerminal(ctx, renderer, c, target, physical, contentOnly)
	}
	if target.State.Terminal() {
		return a.deliverAwaitError(ctx, renderer, c, target, physical, problem)
	}
	return a.fail(renderer, problem)
}

func (a *app) deliverAwaitTerminal(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, physical ids.ExecutionID, contentOnly bool) int {
	if execution.Observation.Integrity == model.IntegrityConflicted {
		return a.fail(renderer, outcomeError(output.CodeUnknownState, "execution evidence is conflicted", execution))
	}
	if execution.Authority == model.AuthorityMultica {
		// Await is a mutating observation path. Queue lifecycle evidence
		// before collection; the helper never acknowledges the result.
		a.anxRegisterTerminal(c, execution.ID)
	}
	switch execution.State {
	case model.StateCompleted:
		if contentOnly {
			if problem := a.writeAwaitContent(ctx, renderer, c, execution, physical); problem != nil {
				return a.fail(renderer, withRecoveryChain(problem, execution))
			}
			return 0
		}
		if problem := writeExecution(renderer, execution, "await"); problem != nil {
			return a.fail(renderer, problem)
		}
		if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, physical, store.AcknowledgementAwait); problem != nil {
			_, _ = fmt.Fprintln(a.stderr, "agentctl: terminal state delivered but acknowledgement failed:", problem)
		}
		return 0
	case model.StateFailed:
		problem := outcomeError(output.CodeExecutionFailed, "execution failed", execution)
		if execution.Adapter == "opencode" || execution.SourceState != nil && (*execution.SourceState == nativeApprovalWaitDiagnostic || *execution.SourceState == nativeCommandDeclinedDiagnostic) {
			a.attachNativeFailure(ctx, c, physical, problem)
		}
		return a.deliverAwaitError(ctx, renderer, c, execution, physical, problem)
	case model.StateCancelled:
		return a.deliverAwaitError(ctx, renderer, c, execution, physical, outcomeError(output.CodeExecutionCancelled, "execution was cancelled", execution))
	case model.StateOrphaned:
		return a.deliverAwaitError(ctx, renderer, c, execution, physical, outcomeError(output.CodeExecutionUnknown, "execution is orphaned", execution))
	}
	return a.fail(renderer, outcomeError(output.CodeUnknownState, "unknown terminal state", execution))
}

// Content collection succeeds only after delivery; missing content and output
// errors leave the terminal visible for recovery through recent --unreconciled.
func (a *app) writeAwaitContent(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, id ids.ExecutionID) *output.Error {
	journal, problem := a.openRead(c)
	if problem != nil {
		return problem
	}
	outcome, problem := executionResult(ctx, journal, execution, id, resultOptions{requireContent: true}, renderer.Mode)
	journal.Close()
	if problem != nil {
		return problem
	}
	if outcome.Content == nil {
		return output.NewError(output.CodeNotFound, "execution has no stored text content", false).WithDetail("execution_id", execution.ID.String()).WithDetail("availability", outcome.Availability).WithDetail("unavailable_reason", outcome.UnavailableReason)
	}
	if _, err := io.WriteString(renderer.Writer, outcome.Content.Text); err != nil {
		return output.Wrap(output.CodeInternal, "write awaited content", false, err)
	}
	if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, id, store.AcknowledgementAwait); problem != nil {
		_, _ = fmt.Fprintln(a.stderr, "agentctl: answer delivered but acknowledgement failed:", problem)
	}
	return nil
}

func boolCount(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

// deliverAwaitError acknowledges before writing, so the one error line reports
// the acknowledgement and its write.
func (a *app) deliverAwaitError(ctx context.Context, renderer output.Renderer, c common, execution model.Execution, id ids.ExecutionID, problem *output.Error) int {
	return a.fail(renderer, withAcknowledgement(problem, a.acknowledgeRecoveredExecution(ctx, c, execution, id, store.AcknowledgementAwait)))
}

// withAcknowledgement folds a failed acknowledgement into the primary error,
// whose code and exit status stay those of the execution.
func withAcknowledgement(problem, acknowledgement *output.Error) *output.Error {
	if acknowledgement == nil {
		return problem
	}
	problem.Message += "; acknowledgement failed: " + acknowledgement.Message
	return problem.WithDetail("acknowledged", false).WithDetail("acknowledgement_error", acknowledgement.Error())
}

func (a *app) journalPath(c common) (string, error) {
	if c.journalPath != "" {
		return c.journalPath, nil
	}
	return store.DefaultPath()
}
func (a *app) openRead(c common) (*store.Journal, *output.Error) {
	return a.openReadContext(context.Background(), c)
}

// openReadContext bounds busy-journal retries by ctx: cancellation or the
// caller's deadline ends the retry loop instead of the full busy budget.
func (a *app) openReadContext(ctx context.Context, c common) (*store.Journal, *output.Error) {
	path, err := a.journalPath(c)
	if err != nil {
		return nil, output.Wrap(output.CodeInternal, "resolve journal path", false, err)
	}
	journal, err := openJournalWithBusyBudget(ctx, path, store.Options{ReadOnly: true}, false, c.journalBusyBudget)
	if err != nil {
		return nil, mapStoreError("open journal", err)
	}
	return journal, nil
}

// waitOpenFloor is the least time one journal open inside a wait loop gets.
// The final poll at a wait's deadline must still be able to open an idle
// journal (open itself takes milliseconds, more under -race), so a busy
// journal can overrun --timeout by at most this much, never by the budget.
const waitOpenFloor = 500 * time.Millisecond

// waitOpenContext derives the context for one journal open inside a wait
// loop, so a busy journal cannot hold a wait past its own deadline. The
// remaining time comes from a.now so injected clocks stay consistent.
func (a *app) waitOpenContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return ctx, func() {}
	}
	remaining := deadline.Sub(a.now())
	if remaining < waitOpenFloor {
		remaining = waitOpenFloor
	}
	return context.WithTimeout(ctx, remaining)
}

func (a *app) acknowledgeExecution(ctx context.Context, c common, id ids.ExecutionID, source string) *output.Error {
	_, problem := a.acknowledgeExecutions(ctx, c, []ids.ExecutionID{id}, source)
	return problem
}

func (a *app) acknowledgeRecoveredExecution(ctx context.Context, c common, execution model.Execution, physical ids.ExecutionID, source string) *output.Error {
	_, problem := a.acknowledgeExecutions(ctx, c, collectionIDs(execution, physical), source)
	return problem
}

func openJournalWithRetryContext(ctx context.Context, path string, options store.Options) (*store.Journal, error) {
	return openJournalWithRetryLoop(ctx, path, options, true)
}

func openJournalWithRetryLoop(ctx context.Context, path string, options store.Options, contextBound bool) (*store.Journal, error) {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		openOptions := options
		if contextBound {
			lockTimeout := 50 * time.Millisecond
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					return nil, context.DeadlineExceeded
				}
				if remaining < lockTimeout {
					lockTimeout = remaining
				}
			}
			if openOptions.LockTimeout == 0 || openOptions.LockTimeout > lockTimeout {
				openOptions.LockTimeout = lockTimeout
			}
		} else if deadline, ok := ctx.Deadline(); ok {
			// Even the legacy two-attempt open (busy budget 0) must not wait on
			// the lock past the caller's deadline.
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return nil, context.DeadlineExceeded
			}
			if openOptions.LockTimeout == 0 || openOptions.LockTimeout > remaining {
				openOptions.LockTimeout = remaining
			}
		}
		journal, openErr := store.Open(path, openOptions)
		if openErr == nil {
			if ctx.Err() != nil {
				_ = journal.Close()
				return nil, ctx.Err()
			}
			return journal, nil
		}
		err = openErr
		if !errors.Is(openErr, store.ErrBusy) || attempt == 1 {
			break
		}
		timer := time.NewTimer(time.Duration(100+time.Now().UnixNano()%250) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, err
}
func parseExecutionRef(value string, c common) (ids.ExecutionID, *output.Error) {
	if strings.HasPrefix(value, "@") {
		if c.contextFile == "" {
			return "", output.NewError(output.CodeNotFound, "contextual reference requires --context-file or AGENTCTL_CONTEXT_FILE", false).WithDetail("ref", value)
		}
		return "", output.NewError(output.CodeCapabilityUnavailable, "context document resolution is not installed", false).WithDetail("ref", value)
	}
	id, err := ids.ParseExecutionID(value)
	if err != nil {
		return "", output.Wrap(output.CodeUsage, "invalid execution reference", false, err).WithDetail("ref", value)
	}
	return id, nil
}

type executionWriteOptions struct {
	acknowledgement *store.ExecutionAcknowledgement
	failure         *nativeFailureView
}

func writeExecution(renderer output.Renderer, e model.Execution, operation string, extraWarnings ...output.Warning) *output.Error {
	return writeExecutionReported(renderer, e, operation, executionWriteOptions{}, extraWarnings...)
}

func writeExecutionReported(renderer output.Renderer, e model.Execution, operation string, opts executionWriteOptions, extraWarnings ...output.Warning) *output.Error {
	fields := []output.Field{{Name: "state", Value: e.State}, {Name: "authority", Value: e.Authority}, {Name: "adapter", Value: e.Adapter}, {Name: "liveness", Value: e.Liveness}, {Name: "revision", Value: e.Revision}}
	if len(e.Labels) != 0 {
		fields = append(fields, output.Field{Name: "labels", Value: e.Labels})
	}
	actions := []output.NextAction{}
	warnings := append(childExitWarnings(e), extraWarnings...)
	if e.Admission != nil {
		fields = append(fields, admissionTextFields(e.Admission)...)
		warnings = append(warnings, admissionWarnings(e.Admission)...)
	}
	if e.TaskContract != nil {
		fields = append(fields, output.Field{Name: "task_contract", Value: "retained"}, output.Field{Name: "acceptance", Value: "external_required"})
		warnings = append(warnings, taskContractAcceptanceWarning())
	}
	if operation == "run" {
		warnings = append(warnings, output.Warning{Code: "foreground_execution_owned", Message: "foreground run is owned by this process and has no default wall-clock timeout; use delegate --detach for parent-independent structured native work, or dispatch for Multica-owned durable work"})
	}
	if !e.State.Terminal() {
		label := "Wait without timeout"
		argv := []string{"agentctl", "await", e.ID.String(), "--output", string(renderer.Mode), "--no-timeout"}
		if e.DeadlineAt != nil {
			label = "Wait through execution deadline"
			argv = []string{"agentctl", "await", e.ID.String(), "--output", string(renderer.Mode), "--through-execution-deadline"}
		}
		if e.State == model.StateAttention {
			// A plain wait stops on attention, so recommending it here would
			// return attention_required immediately and loop the caller. The
			// decision belongs to the execution authority; agentctl offers the
			// read-only evidence, a read-only re-check, and the explicit wait
			// that continues through attention once the authority has decided.
			warnings = append(warnings, attentionAuthorityWarning(e))
			actions = append(actions, attentionNextActions(renderer.Mode, e)...)
		} else {
			actions = append(actions, output.NextAction{Label: label, Argv: argv, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}})
		}
	}
	if e.CloudReceipt != nil {
		fields = append(fields, output.Field{Name: "session_id", Value: e.CloudReceipt.SessionID})
		if e.CloudReceipt.SessionURL != "" {
			fields = append(fields, output.Field{Name: "session_url", Value: e.CloudReceipt.SessionURL})
		}
	}
	if e.Delegation != nil && e.CloudReceipt != nil {
		actions = append(actions, cloudActions(e.Delegation, e.CloudReceipt, e.ID.String())...)
	}
	if e.State.Terminal() && operation != "result" && e.CloudReceipt == nil {
		actions = append(actions, output.NextAction{Label: "Read terminal result", Argv: []string{"agentctl", "result", e.ID.String(), "--output", string(renderer.Mode)}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{}})
	}
	redacted := e
	redacted.CWD = nil
	redacted.Repository = nil
	redacted.Workspace = nil
	redacted.SourceBindings = append([]model.SourceBinding{}, e.SourceBindings...)
	for i := range redacted.SourceBindings {
		redacted.SourceBindings[i].OpaqueID = nil
	}
	reported := reportedExecution{Execution: redacted}
	if opts.acknowledgement != nil && opts.acknowledgement.Source != "" {
		reported.AcknowledgementSource = opts.acknowledgement.Source
		acknowledgedAt := opts.acknowledgement.AcknowledgedAt.UTC()
		reported.AcknowledgedAt = &acknowledgedAt
		fields = append(fields, output.Field{Name: "acknowledgement_source", Value: opts.acknowledgement.Source})
	}
	if opts.failure != nil {
		reported.Failure = opts.failure
		fields = append(fields, output.Field{Name: "failure", Value: opts.failure.Message})
	}
	if len(e.RecoveryChain) != 0 {
		fields = append(fields, output.Field{Name: "recovery_chain", Value: e.RecoveryChain})
	}
	if err := renderer.Success(output.Success{Result: reported, Lines: []output.Line{{Lead: e.ID.String(), Fields: fields}}, Warnings: warnings, NextActions: actions}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

type nativeFailureView struct {
	Code       string             `json:"code"`
	Kind       string             `json:"kind"`
	Stderr     *diagnostic.Stderr `json:"stderr,omitempty"`
	Category   string             `json:"category,omitempty"`
	Message    string             `json:"message"`
	NativeCode string             `json:"native_code,omitempty"`
	Retryable  bool               `json:"retryable"`
}

func projectNativeFailure(failure *model.OutcomeFailure) *nativeFailureView {
	if failure == nil {
		return nil
	}
	message := allowlistedFailureMessage(*failure)
	if failure.Category != "" || failure.NativeCode != "" {
		message, _ = boundedOutcomeText(message, model.NativeFailureMessageLimit)
	}
	if message == "" {
		return nil
	}
	return &nativeFailureView{Code: failure.Code, Kind: failure.Kind, Stderr: failure.Stderr, Category: failure.Category, Message: message, NativeCode: failure.NativeCode, Retryable: failure.Retryable}
}

type reportedExecution struct {
	model.Execution
	AcknowledgementSource string             `json:"acknowledgement_source,omitempty"`
	AcknowledgedAt        *time.Time         `json:"acknowledged_at,omitempty"`
	Failure               *nativeFailureView `json:"failure,omitempty"`
}

func writeExecutionOutcome(renderer output.Renderer, e model.Execution, outcome model.Outcome) *output.Error {
	outcome = withAllowlistedFailure(outcome)
	redacted := e
	redacted.CWD = nil
	redacted.Repository = nil
	redacted.Workspace = nil
	redacted.SourceBindings = append([]model.SourceBinding{}, e.SourceBindings...)
	for i := range redacted.SourceBindings {
		redacted.SourceBindings[i].OpaqueID = nil
	}
	value := struct {
		model.Execution
		Outcome model.Outcome `json:"outcome"`
	}{Execution: redacted, Outcome: outcome}
	fields := []output.Field{{Name: "state", Value: e.State}, {Name: "availability", Value: outcome.Availability}, {Name: "content", Value: outcome.Content != nil}, {Name: "result_ref", Value: outcome.ResultRef}}
	if len(e.RecoveryChain) != 0 {
		fields = append(fields, output.Field{Name: "recovery_chain", Value: e.RecoveryChain})
	}
	if outcome.Failure != nil {
		fields = append(fields, output.Field{Name: "failure", Value: outcome.Failure.Message})
	}
	warnings := childExitWarnings(e)
	if e.TaskContract != nil {
		fields = append(fields, output.Field{Name: "task_contract", Value: "retained"}, output.Field{Name: "acceptance", Value: "external_required"})
		warnings = append(warnings, taskContractAcceptanceWarning())
	}
	if err := renderer.Success(output.Success{Result: value, Lines: []output.Line{{Lead: e.ID.String(), Fields: fields}}, Warnings: warnings}); err != nil {
		return output.Wrap(output.CodeInternal, "write output", false, err)
	}
	return nil
}

// attentionAuthorityWarning is the non-executable pointer at the authority that
// must decide. agentctl records the attention state but never resolves it: a
// Multica-authority execution is decided on its bound issue, and a native
// execution is decided in its own session or provider surface.
func attentionAuthorityWarning(e model.Execution) output.Warning {
	details := map[string]any{"execution_id": e.ID.String(), "authority": string(e.Authority), "adapter": e.Adapter}
	if e.SourceState != nil && *e.SourceState != "" {
		details["source_state"] = *e.SourceState
	}
	if nativeApprovalAttention(e) {
		details["diagnostic_code"] = "native_approval_required"
		details["repair_action"] = "Cancel this execution, review the native permission policy, then retry with a new request key. No unattended approval channel is available."
	}
	message := "the native session for this execution requires a human decision; agentctl cannot answer a permission, approval, authentication, or input prompt on its behalf"
	if e.Authority == model.AuthorityMultica {
		message = "the bound Multica issue requires a human decision; agentctl observes the attention but never decides it"
		for _, binding := range e.SourceBindings {
			if binding.Kind == "issue" {
				details["issue_alias"] = binding.AliasID.String()
				break
			}
		}
	}
	return output.Warning{Code: "attention_requires_authority_decision", Message: message, Details: details}
}

// attentionDecisionPrecondition keeps the continued wait honest: it is only
// useful after the authority named by attentionAuthorityWarning has decided.
func attentionDecisionPrecondition(e model.Execution) string {
	if e.Authority == model.AuthorityMultica {
		return "resolve the attention on the bound Multica issue; this wait does not decide it"
	}
	return "resolve the attention in the native session; this wait does not decide it"
}

func nativeApprovalAttention(e model.Execution) bool {
	if e.Authority != model.AuthorityNative || e.State != model.StateAttention || e.SourceState == nil {
		return false
	}
	state := strings.ToLower(*e.SourceState)
	return strings.Contains(state, "approval") || strings.Contains(state, "permission")
}

// attentionNextActions keeps native approval repair explicit; other attention
// states can be observed again after the authority decides.
func attentionNextActions(mode output.Mode, e model.Execution) []output.NextAction {
	if e.NativeRecoveryParked() {
		if e.RemoteForwarded() {
			return remoteCheckpointActions(mode, e.ID)
		}
		physical := e.ID
		if len(e.RecoveryChain) != 0 {
			physical = e.RecoveryChain[len(e.RecoveryChain)-1]
		}
		return []output.NextAction{
			{Label: "Read the parked failure receipt", Argv: []string{"agentctl", "events", physical.String(), "--kind", "attention"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}},
			checkpointRecoveryPlan(e.ID),
			{Label: "Cancel the idle parked turn", Argv: []string{"agentctl", "cancel", e.ID.String()}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"no recovery turn is active"}},
		}
	}
	argv := []string{"agentctl", "await", e.ID.String(), "--output", string(mode), "--no-timeout", "--ignore-attention"}
	if e.DeadlineAt != nil {
		argv = []string{"agentctl", "await", e.ID.String(), "--output", string(mode), "--through-execution-deadline", "--ignore-attention"}
	}
	if nativeApprovalAttention(e) {
		return []output.NextAction{
			{Label: "Read the native approval evidence", Argv: []string{"agentctl", "events", e.ID.String(), "--output", string(mode), "--kind", "attention"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}},
			{Label: "Cancel the parked run; review permission policy before retrying with a new request key", Argv: []string{"agentctl", "cancel", e.ID.String()}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"caller chooses to abandon this parked native turn"}},
		}
	}
	return []output.NextAction{
		{Label: "Read the attention evidence", Argv: []string{"agentctl", "events", e.ID.String(), "--output", string(mode), "--kind", "attention"}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}},
		{Label: "Re-check state after the authority decision", Argv: []string{"agentctl", "status", e.ID.String(), "--output", string(mode)}, Mutates: false, SideEffectClass: output.ReadOnly, Preconditions: []string{}},
		{Label: "Wait through attention after the authority decides", Argv: argv, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{attentionDecisionPrecondition(e)}},
	}
}

func checkpointRecoveryPlan(id ids.ExecutionID) output.NextAction {
	return output.NextAction{Label: "Plan native checkpoint recovery", Argv: []string{"agentctl", "continue", id.String(), "--request-key", "<new-key>", "--prompt-file", "<recovery-instruction>", "--plan"}, SideEffectClass: output.ReadOnly, Preconditions: []string{"reconcile prior tool effects and recover from the latest parked turn"}}
}

func taskContractAcceptanceWarning() output.Warning {
	return output.Warning{Code: "acceptance_external_required", Message: "the execution state does not prove the task contract's expected artifacts or acceptance; verify them through their named authority"}
}

func eventLine(e model.Event) output.Line {
	return output.Line{Lead: e.ID.String(), Fields: []output.Field{{Name: "execution", Value: e.ExecutionID}, {Name: "sequence", Value: e.Sequence}, {Name: "kind", Value: e.Kind}, {Name: "state", Value: e.State}, {Name: "ordering", Value: e.Ordering}}}
}
func outcomeError(code output.Code, message string, e model.Execution) *output.Error {
	problem := output.NewError(code, message, code == output.CodeTimeout || code == output.CodeExecutionUnknown || e.NativeRecoveryParked()).WithDetail("execution_id", e.ID.String()).WithDetail("state", e.State).WithDetail("revision", e.Revision)
	if e.RateLimit != nil {
		problem.WithDetail("rate_limit", e.RateLimit)
	}
	if e.NativeRecoveryParked() {
		problem.WithDetail("recovery_state", *e.SourceState)
	}
	if failure := parkedOpenCodeRateLimitFailure(e); failure != nil {
		problem.WithDetail("failure", failure)
	}
	return withRecoveryChain(problem, e)
}
func mapStoreError(message string, err error) *output.Error {
	switch {
	case errors.Is(err, store.ErrReplayExpired):
		problem := output.Wrap(output.CodeConflict, message, false, err).WithDetail("diagnostic_code", "execution_replay_expired").WithDetail("recovery", "original execution was cleaned; this request key cannot launch work again")
		var expired *store.ReplayExpired
		if errors.As(err, &expired) {
			problem.WithDetail("execution_id", expired.ExecutionID)
		}
		return problem
	case errors.Is(err, store.ErrNotFound):
		return output.Wrap(output.CodeNotFound, message, false, err)
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrTerminalConflict):
		return output.Wrap(output.CodeConflict, message, false, err)
	case errors.Is(err, store.ErrPermission):
		return output.Wrap(output.CodeAuthorizationDenied, message, false, err)
	case errors.Is(err, store.ErrReadOnly):
		return output.Wrap(output.CodeInvalidState, message, false, err)
	case errors.Is(err, store.ErrCorrupt):
		return output.Wrap(output.CodeInternal, message, false, err)
	case errors.Is(err, store.ErrBusy):
		problem := output.Wrap(output.CodeDependencyUnavailable, message, true, err).WithDetail("diagnostic_code", "journal_busy").WithDetail("recovery", "retry the identical invocation with bounded backoff; do not change journal or execution key").WithActions(output.NextAction{Label: "Inspect supervisor health without opening journal", Argv: []string{"agentctl", "supervisor", "status"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}})
		var busy *journalBusyError
		if errors.As(err, &busy) {
			problem = problem.WithDetail("busy_attempts", busy.attempts).WithDetail("busy_waited_ms", busy.waited.Milliseconds()).WithDetail("busy_budget_ms", busy.budget.Milliseconds())
		}
		return problem
	default:
		return output.Wrap(output.CodeInternal, message, false, err)
	}
}
func (a *app) fail(renderer output.Renderer, err *output.Error) int {
	if writeErr := renderer.Failure(err); writeErr != nil {
		_, _ = fmt.Fprintln(a.stderr, "agentctl: failed to write primary error:", writeErr)
		return 70
	}
	return err.ExitCode
}
