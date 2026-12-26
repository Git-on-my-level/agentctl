package cursorcloud

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// HelperFlag is argv[1] of every cursor-cloud native invocation:
//
//	<launcher|agentctl> --agentctl-cursor-cloud launch --repo URL [--ref REF] [--model M] -
//	<launcher|agentctl> --agentctl-cursor-cloud follow-up --agent bc-... -
//	<launcher|agentctl> --agentctl-cursor-cloud snapshot --agent bc-... [--run run-...]
//	<launcher|agentctl> --agentctl-cursor-cloud auth-status
//
// It is option-shaped so a launcher that execs cursor-agent instead of
// $CURSOR_ACCOUNT_REAL fails closed with "unknown option" rather than taking
// the arguments as a local prompt.
const HelperFlag = "--agentctl-cursor-cloud"

// SelfExecutable is argv[0] of a cursor-cloud recipe without a launcher. The
// adapter resolves it to the running agentctl binary at launch, so a frozen
// recipe always speaks the current helper protocol.
const SelfExecutable = "agentctl"

// Environment variables.
const (
	// KeyEnv holds the API key. The account launcher sets it; agentctl never
	// reads the launcher's key file.
	KeyEnv = "CURSOR_API_KEY"
	// RealEnv names the binary the hostctl cursor-account launcher execs
	// after exporting KeyEnv. agentctl sets it to itself.
	RealEnv = "CURSOR_ACCOUNT_REAL"
	// BaseURLEnv overrides the API origin for tests: https, or http to a
	// loopback address only.
	BaseURLEnv = "AGENTCTL_CURSOR_API_URL"
	// PollEnv overrides the run status poll interval for tests (Go duration,
	// at least 10ms).
	PollEnv = "AGENTCTL_CURSOR_POLL_INTERVAL"
)

// Helper operations.
const (
	OpLaunch     = "launch"
	OpFollowUp   = "follow-up"
	OpSnapshot   = "snapshot"
	OpAuthStatus = "auth-status"
)

const (
	defaultPollInterval = 10 * time.Second
	// statusFailureBudget bounds how long run status may stay unreadable.
	statusFailureBudget = 10 * time.Minute
	// cancelBound keeps remote cancellation inside the owner's 5s grace.
	cancelBound = 3 * time.Second
	// followUpCancelLookup bounds resolving an interrupted follow-up POST;
	// with cancelBound it stays inside the owner's 5s cancellation grace.
	followUpCancelLookup = 1500 * time.Millisecond
	createAttempts       = 4
	// MaxPromptBytes matches agentctl's prompt bound.
	MaxPromptBytes = 8 << 20
)

var (
	agentIDPattern = regexp.MustCompile(`^bc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	runIDPattern   = regexp.MustCompile(`^run-[A-Za-z0-9-]{1,128}$`)
	// modelPattern is a model ID with an optional [key=value,...] params block.
	modelPattern = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._:/-]{0,127})(?:\[([^\[\]]*)\])?$`)
	paramPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
)

// ValidAgentID reports a Cloud Agents agent ID (bc-<uuid>).
func ValidAgentID(id string) bool { return agentIDPattern.MatchString(id) }

// ValidRunID reports a run ID (run-<id>).
func ValidRunID(id string) bool { return runIDPattern.MatchString(id) }

var (
	statusPattern = regexp.MustCompile(`^[A-Z_]{1,64}$`)
	branchPattern = regexp.MustCompile(`^[^\x00-\x20\x7f~^:?*\[\\]{1,256}$`)
)

// SafeStatus keeps an API status only when it is an uppercase identifier.
func SafeStatus(status string) string {
	if statusPattern.MatchString(status) {
		return status
	}
	return ""
}

// SafeBranch keeps a pushed branch name only when it is a plain Git ref name.
func SafeBranch(branch string) string {
	if branchPattern.MatchString(branch) && !strings.HasPrefix(branch, "-") {
		return branch
	}
	return ""
}

// ParseModel turns a recipe model ("grok-4.7" or "grok-4.7[effort=high]")
// into the API's model selection.
func ParseModel(model string) (*ModelSelection, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil, nil
	}
	match := modelPattern.FindStringSubmatch(model)
	if match == nil {
		return nil, fmt.Errorf("model %q is not a Cloud Agents model ID with optional [key=value] params", model)
	}
	selection := &ModelSelection{ID: match[1]}
	if strings.Contains(model, "[") {
		for _, pair := range strings.Split(match[2], ",") {
			key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			if !ok || !paramPattern.MatchString(key) || !paramPattern.MatchString(value) {
				return nil, fmt.Errorf("model params must be key=value pairs of identifiers")
			}
			selection.Params = append(selection.Params, ModelParam{ID: key, Value: value})
		}
	}
	return selection, nil
}

// RepoURL is the API repository URL of a GitHub owner/repo.
func RepoURL(repo string) string { return "https://github.com/" + repo }

// Event is one helper stdout line. Its shape follows `codex exec --json`
// lifecycle lines so the cloud stream reader keeps the same lines.
type Event struct {
	Type           string      `json:"type"`
	ThreadID       string      `json:"thread_id,omitempty"`
	RunID          string      `json:"run_id,omitempty"`
	URL            string      `json:"url,omitempty"`
	Status         string      `json:"status,omitempty"`
	AgentStatus    string      `json:"agent_status,omitempty"`
	Branches       []GitBranch `json:"branches,omitempty"`
	DiagnosticCode string      `json:"diagnostic_code,omitempty"`
	APIStatus      int         `json:"api_status,omitempty"`
	APICode        string      `json:"api_code,omitempty"`
	Message        string      `json:"message,omitempty"`
	RemoteCancel   string      `json:"remote_cancel,omitempty"`
	KeyKind        string      `json:"key_kind,omitempty"`
	Reason         string      `json:"reason,omitempty"`
	Item           *EventItem  `json:"item,omitempty"`
}

// EventItem carries the final answer as an agent_message.
type EventItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Helper runs one helper invocation and returns its exit status.
type Helper struct {
	Getenv func(string) string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Sleep waits between polls; tests may shorten it.
	Sleep func(context.Context, time.Duration) error
}

// MaybeRunHelper runs the helper and exits when os.Args names it. agentctl's
// main and test binaries call it first.
func MaybeRunHelper() {
	if len(os.Args) < 2 || os.Args[1] != HelperFlag {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	code := (&Helper{Getenv: os.Getenv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}).Run(ctx, os.Args[2:])
	stop()
	os.Exit(code)
}

// Run executes one operation.
func (h *Helper) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return h.usage("missing operation")
	}
	op, flags, err := parseFlags(args[0], args[1:])
	if err != nil {
		return h.usage(err.Error())
	}
	client, problem := h.client()
	if problem != "" {
		if op == OpAuthStatus {
			h.emit(Event{Type: "auth.status", Status: "auth_required", Reason: problem})
		} else {
			h.emit(Event{Type: "error", DiagnosticCode: DiagnosticAuthRequired, Message: "CURSOR_API_KEY is not set for this launcher's account"})
		}
		if problem == "missing_api_key" {
			return ExitAuthRequired
		}
		return 2
	}
	switch op {
	case OpAuthStatus:
		return h.authStatus(ctx, client)
	case OpSnapshot:
		return h.snapshot(ctx, client, flags["agent"], flags["run"])
	}
	prompt, err := readPrompt(h.Stdin)
	if err != nil {
		return h.usage(err.Error())
	}
	if op == OpFollowUp {
		return h.followUp(ctx, client, flags["agent"], prompt)
	}
	model, err := ParseModel(flags["model"])
	if err != nil {
		return h.usage(err.Error())
	}
	return h.launch(ctx, client, Repo{URL: flags["repo"], StartingRef: flags["ref"]}, model, prompt)
}

func parseFlags(op string, args []string) (string, map[string]string, error) {
	allowed := map[string][]string{OpLaunch: {"repo", "ref", "model"}, OpFollowUp: {"agent"}, OpSnapshot: {"agent", "run"}, OpAuthStatus: {}}
	names, ok := allowed[op]
	if !ok {
		return "", nil, fmt.Errorf("unknown operation %q", op)
	}
	flags := map[string]string{}
	stdin := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-" && (op == OpLaunch || op == OpFollowUp) && i == len(args)-1 {
			stdin = true
			continue
		}
		name, found := strings.CutPrefix(arg, "--")
		known := false
		for _, candidate := range names {
			known = known || candidate == name
		}
		if !found || !known || i+1 >= len(args) {
			return "", nil, fmt.Errorf("unexpected argument %q", arg)
		}
		if _, repeated := flags[name]; repeated {
			return "", nil, fmt.Errorf("repeated --%s", name)
		}
		flags[name] = args[i+1]
		i++
	}
	if (op == OpLaunch || op == OpFollowUp) && !stdin {
		return "", nil, errors.New("the prompt must arrive on stdin (-)")
	}
	switch op {
	case OpLaunch:
		if parsed, err := url.Parse(flags["repo"]); err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			return "", nil, errors.New("--repo must be an https repository URL")
		}
	case OpFollowUp, OpSnapshot:
		if !ValidAgentID(flags["agent"]) {
			return "", nil, errors.New("--agent must be a bc-<uuid> agent ID")
		}
		if run, ok := flags["run"]; ok && !ValidRunID(run) {
			return "", nil, errors.New("--run must be a run ID")
		}
	}
	return op, flags, nil
}

func readPrompt(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("the prompt must arrive on stdin")
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxPromptBytes+1))
	switch {
	case err != nil:
		return "", errors.New("read prompt from stdin")
	case len(data) > MaxPromptBytes:
		return "", errors.New("prompt exceeds 8 MiB")
	case len(strings.TrimSpace(string(data))) == 0:
		return "", errors.New("prompt is empty")
	case !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0:
		return "", errors.New("prompt must be valid UTF-8 without NUL bytes")
	}
	return string(data), nil
}

func (h *Helper) client() (*Client, string) {
	key := strings.TrimSpace(h.Getenv(KeyEnv))
	if key == "" {
		return nil, "missing_api_key"
	}
	if strings.ContainsAny(key, " \t\r\n") {
		return nil, "invalid_api_key_format"
	}
	base := DefaultBaseURL
	if override := strings.TrimSpace(h.Getenv(BaseURLEnv)); override != "" {
		if !allowedBaseURL(override) {
			return nil, "invalid_api_url"
		}
		base = override
	}
	return &Client{BaseURL: base, Key: key}, ""
}

func allowedBaseURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Host == "" || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	return parsed.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback())
}

func (h *Helper) pollInterval() time.Duration {
	if value, err := time.ParseDuration(strings.TrimSpace(h.Getenv(PollEnv))); err == nil && value >= 10*time.Millisecond {
		return value
	}
	return defaultPollInterval
}

func (h *Helper) sleep(ctx context.Context, d time.Duration) error {
	if h.Sleep != nil {
		return h.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (h *Helper) emit(event Event) {
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	_, _ = h.Stdout.Write(append(data, '\n'))
}

func (h *Helper) usage(message string) int {
	_, _ = fmt.Fprintln(h.Stderr, "agentctl cursor-cloud helper:", message)
	return 2
}

// fail reports an API failure and returns the exit status for it.
func (h *Helper) fail(err error, context string) int {
	code := Classify(err)
	event := Event{Type: "error", DiagnosticCode: code, Message: context}
	var failure *APIError
	if errors.As(err, &failure) {
		event.APIStatus, event.APICode = failure.Status, failure.Code
		event.Message = context + ": " + failure.Message
	}
	h.emit(event)
	if code == DiagnosticAuthRequired {
		return ExitAuthRequired
	}
	return 1
}

func (h *Helper) authStatus(ctx context.Context, client *Client) int {
	me, err := client.Me(ctx)
	if err != nil {
		if Classify(err) == DiagnosticAuthRequired {
			h.emit(Event{Type: "auth.status", Status: "auth_required", Reason: "invalid_api_key"})
			return ExitAuthRequired
		}
		h.emit(Event{Type: "auth.status", Status: "unverified", Reason: "probe_failed", DiagnosticCode: Classify(err)})
		return 1
	}
	kind := "service_account"
	if me.UserKey {
		kind = "user"
	}
	h.emit(Event{Type: "auth.status", Status: "ok", KeyKind: kind})
	return 0
}

func (h *Helper) snapshot(ctx context.Context, client *Client, agentID, runID string) int {
	agent, err := client.GetAgent(ctx, agentID)
	if err != nil {
		return h.fail(err, "read agent")
	}
	if runID == "" {
		runID = agent.LatestRunID
	}
	event := Event{Type: "snapshot", ThreadID: agentID, AgentStatus: agent.Status, URL: agent.URL, RunID: runID}
	if ValidRunID(runID) {
		run, err := client.GetRun(ctx, agentID, runID)
		if err != nil {
			return h.fail(err, "read run")
		}
		event.Status, event.Branches = run.Status, run.Branches()
	}
	h.emit(event)
	return 0
}

func newAgentID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b[:])
	return "bc-" + s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32], nil
}

// launch creates the agent with a fresh client-chosen ID, so a retry after an
// ambiguous failure can never create a second agent, then follows its run.
func (h *Helper) launch(ctx context.Context, client *Client, repo Repo, model *ModelSelection, prompt string) int {
	agentID, err := newAgentID()
	if err != nil {
		h.emit(Event{Type: "error", DiagnosticCode: DiagnosticAPIError, Message: "generate agent ID"})
		return 1
	}
	var created CreateResponse
	ambiguous := false
	for attempt := 1; ; attempt++ {
		created, err = client.CreateAgent(ctx, agentID, prompt, model, repo)
		if err == nil {
			break
		}
		var failure *APIError
		if errors.As(err, &failure) && failure.Code == "agent_id_conflict" && ambiguous {
			// An earlier attempt created it; recover that agent.
			created, err = h.recoverCreated(ctx, client, agentID)
			break
		}
		if ctx.Err() != nil {
			return h.cancelCreate(client, agentID)
		}
		if !transient(err) || attempt == createAttempts {
			break
		}
		ambiguous = ambiguous || errors.As(err, &failure) && failure.Ambiguous
		if h.sleep(ctx, retryDelay(err, attempt)) != nil {
			return h.cancelCreate(client, agentID)
		}
	}
	var failure *APIError
	switch {
	case err == nil && created.Agent.ID == "":
		// An accepted create with an unusable body (empty, say): read the
		// agent by the ID this launch chose.
		created, err = h.recoverCreated(ctx, client, agentID)
	case err != nil && (ambiguous || (errors.As(err, &failure) && failure.Ambiguous)):
		// Cursor may have accepted an earlier or final create; adopt it if it exists.
		if recovered, readErr := h.recoverCreated(ctx, client, agentID); readErr == nil {
			created, err = recovered, nil
		}
	}
	if ctx.Err() != nil {
		return h.cancelCreate(client, agentID)
	}
	if err != nil {
		// Name the chosen ID: an uncertain create may still have started it.
		return h.fail(err, "create agent "+agentID)
	}
	// A receipt is fresh only when it names the agent this launch chose.
	if created.Agent.ID != agentID || !ValidRunID(created.Run.ID) {
		h.emit(Event{Type: "error", DiagnosticCode: DiagnosticReceiptMismatch, Message: "create agent returned an agent or run this launch did not request"})
		return 1
	}
	h.emit(Event{Type: "thread.started", ThreadID: agentID, RunID: created.Run.ID, URL: created.Agent.URL})
	return h.follow(ctx, client, agentID, created.Run.ID)
}

func (h *Helper) recoverCreated(ctx context.Context, client *Client, agentID string) (CreateResponse, error) {
	agent, err := client.GetAgent(ctx, agentID)
	if err != nil {
		return CreateResponse{}, err
	}
	return CreateResponse{Agent: agent, Run: Run{ID: agent.LatestRunID}}, nil
}

// cancelCreate handles a signal during create: if the agent exists, record
// its receipt and cancel its run so nothing keeps running unowned.
func (h *Helper) cancelCreate(client *Client, agentID string) int {
	ctx, cancel := context.WithTimeout(context.Background(), cancelBound)
	defer cancel()
	agent, err := client.GetAgent(ctx, agentID)
	if err != nil || !ValidRunID(agent.LatestRunID) {
		h.emit(Event{Type: "turn.failed", Status: RunCancelled, DiagnosticCode: DiagnosticRunCancelled, Message: "cancelled before the agent was confirmed"})
		return 130
	}
	h.emit(Event{Type: "thread.started", ThreadID: agentID, RunID: agent.LatestRunID, URL: agent.URL})
	h.emit(Event{Type: "turn.started", RunID: agent.LatestRunID})
	h.emit(Event{Type: "turn.failed", RunID: agent.LatestRunID, Status: RunCancelled, DiagnosticCode: DiagnosticRunCancelled, RemoteCancel: remoteCancel(ctx, client, agentID, agent.LatestRunID), Message: "cancelled by agentctl"})
	return 130
}

// followUp starts a new run on an idle agent. A follow-up is not idempotent,
// so an ambiguous failure is resolved by reading the agent's latest run
// instead of retrying.
func (h *Helper) followUp(ctx context.Context, client *Client, agentID, prompt string) int {
	before, err := client.GetAgent(ctx, agentID)
	if err != nil {
		return h.fail(err, "read agent")
	}
	run, err := client.FollowUp(ctx, agentID, prompt)
	if err != nil {
		var failure *APIError
		if !errors.As(err, &failure) || !failure.Ambiguous {
			return h.fail(err, "send follow-up")
		}
		// Cancellation leaves the owner's grace (5s) for this read plus the
		// remote cancel in follow, so it gets a short budget.
		budget := 30 * time.Second
		if ctx.Err() != nil {
			budget = followUpCancelLookup
		}
		check, cancel := context.WithTimeout(context.Background(), budget)
		after, readErr := client.GetAgent(check, agentID)
		cancel()
		if readErr != nil || after.LatestRunID == before.LatestRunID || !ValidRunID(after.LatestRunID) {
			h.emit(Event{Type: "error", DiagnosticCode: DiagnosticFollowUpUncertain, Message: "follow-up failed ambiguously and no new run was confirmed; check the agent before sending it again"})
			return 1
		}
		run = Run{ID: after.LatestRunID}
	}
	if !ValidRunID(run.ID) || run.ID == before.LatestRunID {
		h.emit(Event{Type: "error", DiagnosticCode: DiagnosticReceiptMismatch, Message: "follow-up returned no new run"})
		return 1
	}
	h.emit(Event{Type: "thread.started", ThreadID: agentID, RunID: run.ID, URL: before.URL})
	return h.follow(ctx, client, agentID, run.ID)
}

// follow polls one run until it ends. A signal cancels the remote run.
func (h *Helper) follow(ctx context.Context, client *Client, agentID, runID string) int {
	h.emit(Event{Type: "turn.started", RunID: runID})
	interval := h.pollInterval()
	var failingSince time.Time
	for {
		if ctx.Err() != nil {
			return h.cancelled(client, agentID, runID)
		}
		run, err := client.GetRun(ctx, agentID, runID)
		switch {
		case err == nil:
			failingSince = time.Time{}
			if RunTerminal(run.Status) {
				return h.finish(run)
			}
		case ctx.Err() != nil:
			return h.cancelled(client, agentID, runID)
		case transient(err):
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if time.Since(failingSince) > statusFailureBudget {
				h.emit(Event{Type: "turn.failed", RunID: runID, DiagnosticCode: DiagnosticStatusUnavailable, Message: "run status stayed unreadable; the run may still be working"})
				return 1
			}
		default:
			event := Event{Type: "turn.failed", RunID: runID, DiagnosticCode: Classify(err), Message: "read run status"}
			var failure *APIError
			if errors.As(err, &failure) {
				event.APIStatus, event.APICode, event.Message = failure.Status, failure.Code, "read run status: "+failure.Message
			}
			h.emit(event)
			if event.DiagnosticCode == DiagnosticAuthRequired {
				return ExitAuthRequired
			}
			return 1
		}
		wait := interval
		var failure *APIError
		if errors.As(err, &failure) && failure.RetryAfter > wait {
			wait = failure.RetryAfter
		}
		if h.sleep(ctx, wait) != nil {
			return h.cancelled(client, agentID, runID)
		}
	}
}

func (h *Helper) finish(run Run) int {
	switch run.Status {
	case RunFinished:
		if run.Result != "" {
			h.emit(Event{Type: "item.completed", Item: &EventItem{Type: "agent_message", Text: run.Result}})
		}
		h.emit(Event{Type: "turn.completed", RunID: run.ID, Status: run.Status, Branches: run.Branches()})
		return 0
	case RunCancelled:
		h.emit(Event{Type: "turn.failed", RunID: run.ID, Status: run.Status, Branches: run.Branches(), DiagnosticCode: DiagnosticRunCancelled, Message: "cursor cloud run was cancelled"})
	default:
		h.emit(Event{Type: "turn.failed", RunID: run.ID, Status: run.Status, Branches: run.Branches(), DiagnosticCode: DiagnosticRunFailed, Message: "cursor cloud run ended with status " + run.Status})
	}
	return 1
}

func (h *Helper) cancelled(client *Client, agentID, runID string) int {
	ctx, cancel := context.WithTimeout(context.Background(), cancelBound)
	defer cancel()
	h.emit(Event{Type: "turn.failed", RunID: runID, Status: RunCancelled, DiagnosticCode: DiagnosticRunCancelled, RemoteCancel: remoteCancel(ctx, client, agentID, runID), Message: "cancelled by agentctl"})
	return 130
}

// remoteCancel cancels a run and names the outcome: requested, already_ended
// or failed.
func remoteCancel(ctx context.Context, client *Client, agentID, runID string) string {
	err := client.CancelRun(ctx, agentID, runID)
	var failure *APIError
	switch {
	case err == nil:
		return "requested"
	case errors.As(err, &failure) && failure.Code == "run_not_cancellable":
		return "already_ended"
	}
	return "failed"
}

func retryDelay(err error, attempt int) time.Duration {
	var failure *APIError
	if errors.As(err, &failure) && failure.RetryAfter > 0 {
		return failure.RetryAfter
	}
	return time.Duration(1<<attempt) * time.Second
}
