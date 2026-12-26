package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/diagnostic"
)

// Claude Code cloud sessions are submitted, not awaited. The first turn runs
// the interactive `claude --cloud <prompt>` launcher in a PTY until it prints
// the created session; a follow-up turn runs `claude -p --cloud <session>
// --output-format json <prompt>` through ordinary pipes. Either way the local
// CLI exits while the remote session keeps working, so a completed execution
// is a submission receipt (collection async_cloud_session), never the remote
// job's outcome.

const (
	claudeCloudReceiptParserName = "claude-cloud-receipt"
	// claudeCloudFollowUpLimit bounds the follow-up JSON document.
	claudeCloudFollowUpLimit = 64 << 10
	// claudeCloudTerminalWindow bounds the ANSI-stripped startup text kept
	// to find the session URL; older text is dropped.
	claudeCloudTerminalWindow = 64 << 10
	// claudeCloudHangupGrace is how long the launcher may take to exit after
	// agentctl closes the PTY before its process group is terminated.
	claudeCloudHangupGrace = 500 * time.Millisecond
	// ClaudeCloudCollection is the receipt collection mode.
	ClaudeCloudCollection = "async_cloud_session"
)

// claudeCloudStartupTimeout bounds the PTY handshake. The caller's context
// still wins when its deadline is sooner. Tests shorten it.
var claudeCloudStartupTimeout = 90 * time.Second

// claudeCloudTrustKeys answers the folder-trust prompt once: Down selects
// "Yes, I trust this folder" and Enter confirms it. Each key is its own write:
// Claude Code 2.1.345 ignores the answer when both arrive in one burst.
var claudeCloudTrustKeys = [...]string{"\x1b[B", "\r"}

// The prompt gets claudeCloudTrustSettleDelay to finish drawing before the
// first key, and claudeCloudTrustKeyDelay to apply each key before the next.
// Tests shorten them.
var (
	claudeCloudTrustSettleDelay = 300 * time.Millisecond
	claudeCloudTrustKeyDelay    = 300 * time.Millisecond
)

var (
	claudeCloudBanner     = regexp.MustCompile(`(?im)^[ \t]*Created cloud session:`)
	claudeCloudView       = regexp.MustCompile(`(?im)^[ \t]*View:[ \t]*`)
	claudeCloudSessionID  = regexp.MustCompile(`^session_[A-Za-z0-9_-]{1,200}$`)
	claudeCloudSessionURL = regexp.MustCompile(`https://claude\.ai/code/(session_[A-Za-z0-9_-]{1,200})([^A-Za-z0-9_-]|$)`)
	claudeProfileLauncher = regexp.MustCompile(`^claude-([0-9]{1,4})(?:-cloud)?$`)
)

// NewClaudeCloud launches and continues Claude Code cloud sessions.
func NewClaudeCloud() Adapter {
	// Neither launch form prints an answer: the remote session reports
	// through its claude/... branch, which await --watch-remote reads.
	resultContent := resultContentDecl(CapabilityUnavailable, "none")
	resultContent.Constraints["reason"] = "claude --cloud returns a session receipt; the remote session reports through Git pushes"
	m := baseManifest("claude-cloud", "0.1.0", "claude-cloud_session", "cloud-receipt", []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported), sameProcessDecl(CapabilitySnapshot, CapabilityDegraded),
		sameProcessDecl(CapabilityEvents, CapabilitySupported), sameProcessDecl(CapabilityResult, CapabilitySupported), resultContent,
	})
	m.Placement = PlacementCloud
	m.ExecutableDiscovery[0].Value = "claude"
	m.ProbeActions = []ProbeAction{} // Executable discovery suffices. Plans never start the cloud CLI.
	m.StructuredOutput.DiscoveryKeys = []string{"session_id"}
	m.StructuredOutput.TerminalKeys = []string{"cloud_session"}
	return &claudeCloudAdapter{NativeAdapter: newNativeAdapter(nativeConfig{
		Manifest: m, Binary: "claude", LaunchKind: "claude-cloud_session",
		Parser: claudeCloudParser{}, WholeStdout: true, PrepareLaunch: prepareClaudeCloudLaunch,
		Terminal: claudeCloudInteractive, TerminalDriver: driveClaudeCloudTerminal,
	})}
}

type claudeCloudAdapter struct{ *NativeAdapter }

func (a *claudeCloudAdapter) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	if !claudeCloudArgv(req.Argv) {
		return LaunchResult{}, invalidRequest("claude-cloud requires --cloud with an argv prompt, or -p --cloud <session_id> --output-format json")
	}
	if claudeCloudInteractive(req.Argv) && !terminalSupported() {
		return LaunchResult{}, capabilityError(CapabilityLaunch, "claude-cloud needs a Unix pseudo-terminal (macOS or Linux) to start a cloud session")
	}
	return a.NativeAdapter.Launch(ctx, req)
}

// claudeCloudArgv accepts the first-turn launcher (`--cloud` with the prompt
// as the final argument) or a non-interactive follow-up turn.
func claudeCloudArgv(argv []string) bool {
	if len(argv) < 3 || argv[0] == "" {
		return false
	}
	if argvHasFlag(argv, "--print", "-p") {
		id, ok := argvFlagValue(argv, "--cloud")
		format, _ := argvFlagValue(argv, "--output-format")
		return ok && claudeCloudSessionID.MatchString(id) && format == "json"
	}
	// A prompt starting with '-' arrives bound inline as --cloud=<prompt>.
	return argvHasFlag(argv, "--cloud")
}

// claudeCloudInteractive reports the first-turn launcher, which needs a PTY.
func claudeCloudInteractive(argv []string) bool {
	return len(argv) > 1 && !argvHasFlag(argv, "--print", "-p")
}

// claudeCloudResumeArgv continues a submitted session non-interactively. The
// prompt stays the final argv argument; `-p` is Claude Code's boolean print
// flag, so `-p --cloud <id> --output-format json <prompt>` is the same call as
// `-p <prompt> --cloud <id> --output-format json`. The executable (account)
// and nothing else carries over: the session keeps its environment and model.
// Launch refuses an ID that is not a session_ ID.
func claudeCloudResumeArgv(base []string, sessionID, delivery string) ([]string, error) {
	if delivery != PromptDeliveryArgv {
		return nil, fmt.Errorf("claude-cloud follow-up requires argv prompt delivery")
	}
	base = trimTrailingDelimiter(base)
	if len(base) < 1 || base[0] == "" {
		return nil, fmt.Errorf("claude-cloud follow-up requires the launcher")
	}
	return []string{base[0], "-p", "--cloud", sessionID, "--output-format", "json"}, nil
}

// claudeCloudParser reads the follow-up turn's JSON document; the PTY driver
// produces the first turn's receipt itself.
type claudeCloudParser struct{}

func (claudeCloudParser) Name() string { return claudeCloudReceiptParserName }

// Parse reads `{ok, session_id, url}` from `claude -p --cloud <id>
// --output-format json`.
func (claudeCloudParser) Parse(document []byte, stderr bool) parsedObservation {
	if stderr {
		return parsedObservation{}
	}
	data := map[string]any{"terminal_source_state": "cloud_follow_up", "collection": ClaudeCloudCollection}
	var reply struct {
		OK        *bool  `json:"ok"`
		SessionID string `json:"session_id"`
		URL       string `json:"url"`
		Error     any    `json:"error"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(document), &reply); err != nil {
		if claudeCloudTerminalAuthFailure(string(document)) {
			data["diagnostic_code"] = ClaudeCloudAuthRequired
			return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: claudeCloudAuthMessage, Data: data}
		}
		data["diagnostic_code"] = "cloud_receipt_missing"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "claude-cloud follow-up returned no JSON receipt", Data: data}
	}
	if reply.SessionID != "" && claudeCloudSessionID.MatchString(reply.SessionID) {
		data["session_id"] = reply.SessionID
		if match := claudeCloudSessionURL.FindStringSubmatch(reply.URL); match != nil && match[1] == reply.SessionID {
			data["session_url"] = "https://claude.ai/code/" + reply.SessionID
		}
	}
	if reply.OK == nil || !*reply.OK {
		message, _ := codexErrorParts(reply.Error)
		if claudeCloudAuthFailure(message + "\n" + reply.Message) {
			data["diagnostic_code"] = ClaudeCloudAuthRequired
			return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: claudeCloudAuthMessage, Data: data}
		}
		data["diagnostic_code"] = "claude_cloud_follow_up_failed"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: safeFailureDiagnostic(firstNonEmpty(message, reply.Message, "claude-cloud follow-up was not accepted")), Data: data}
	}
	if _, ok := data["session_id"]; !ok {
		data["diagnostic_code"] = "cloud_receipt_missing"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "claude-cloud follow-up returned no session_ ID", Data: data}
	}
	return parsedObservation{Kind: "result", Terminal: true, Success: true, State: StateCompleted, Data: data}
}

func (p claudeCloudParser) parseSubmission(r io.Reader, _ int) parsedObservation {
	document, err := io.ReadAll(io.LimitReader(r, claudeCloudFollowUpLimit+1))
	// Drain the rest so the CLI never blocks on a full pipe.
	_, _ = io.Copy(io.Discard, r)
	if err != nil || len(document) > claudeCloudFollowUpLimit {
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "claude-cloud follow-up receipt exceeded its size limit", Data: map[string]any{"diagnostic_code": "cloud_receipt_missing", "terminal_source_state": "cloud_follow_up"}}
	}
	return p.Parse(document, false)
}

// driveClaudeCloudTerminal runs the first-turn handshake on the PTY master:
// it answers the folder-trust prompt once, strips ANSI escapes, and returns
// once the launcher has printed `Created cloud session` and the session URL.
// The caller closes the PTY afterwards; the remote session keeps running.
// Terminal text is never returned: it can echo the prompt.
func driveClaudeCloudTerminal(ctx context.Context, terminal io.ReadWriter, argv []string) parsedObservation {
	// A new cloud session cannot already be named in its launch prompt. A
	// pasted receipt can be echoed verbatim before the real launcher banner.
	prompt, _ := argvFlagValue(argv, "--cloud")
	echo := StripANSI([]byte(prompt))
	data := map[string]any{"terminal_source_state": "cloud_session", "collection": ClaudeCloudCollection}
	fail := func(code, message string) parsedObservation {
		data["diagnostic_code"] = code
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: message, Data: data}
	}
	chunks := make(chan []byte, 16)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(chunks)
		buffer := make([]byte, 32<<10)
		for {
			n, err := terminal.Read(buffer)
			if n > 0 {
				select {
				case chunks <- append([]byte(nil), buffer[:n]...):
				case <-done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(claudeCloudStartupTimeout)
	defer timer.Stop()
	var stripper ansiStripper
	var window []byte
	trusted := false
	// trustKey fires when the next folder-trust key is due. It shares this
	// loop so output keeps draining, and any return drops the unsent keys.
	var trustKey <-chan time.Time
	trustKeysSent := 0
	for {
		select {
		case chunk, ok := <-chunks:
			window = append(window, stripper.feed(chunk)...)
			if len(window) > claudeCloudTerminalWindow {
				window = append(window[:0], window[len(window)-claudeCloudTerminalWindow:]...)
			}
			lower := bytes.ToLower(window)
			if id, url := claudeCloudLaunchReceipt(window, echo, !ok); id != "" {
				data["session_id"], data["session_url"] = id, url
				data["terminal_source_state"] = "cloud_session_created"
				return parsedObservation{Kind: "result", Terminal: true, Success: true, State: StateCompleted, Data: data}
			}
			if !trusted && (bytes.Contains(lower, []byte("trust this folder")) || bytes.Contains(lower, []byte("yes, i trust"))) {
				trusted = true
				trustKey = time.After(claudeCloudTrustSettleDelay)
			}
			if !ok {
				return classifyClaudeCloudFailure(window, fail, "cloud_receipt_missing", "claude-cloud launcher exited without printing a cloud session")
			}
		case <-trustKey:
			trustKey = nil
			if _, err := io.WriteString(terminal, claudeCloudTrustKeys[trustKeysSent]); err != nil {
				return fail("cloud_receipt_missing", "claude-cloud launcher closed its terminal at the folder-trust prompt")
			}
			if trustKeysSent++; trustKeysSent < len(claudeCloudTrustKeys) {
				trustKey = time.After(claudeCloudTrustKeyDelay)
			} else {
				data["folder_trust"] = "accepted"
			}
		case <-timer.C:
			return classifyClaudeCloudFailure(window, fail, "claude_cloud_pty_timeout", fmt.Sprintf("claude-cloud launcher printed no cloud session within %s", claudeCloudStartupTimeout))
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return classifyClaudeCloudFailure(window, fail, "claude_cloud_pty_timeout", "claude-cloud launcher printed no cloud session before the launch deadline")
			}
			data["diagnostic_code"] = "claude_cloud_launch_cancelled"
			return parsedObservation{Kind: "result", Terminal: true, State: StateCancelled, Error: "claude-cloud launch cancelled", Data: data}
		}
	}
}

// Match a View line only after the latest creation banner. A launcher may
// redraw status lines in between. Exclude IDs already present in the prompt.
func claudeCloudLaunchReceipt(window, echo []byte, ended bool) (string, string) {
	banners := claudeCloudBanner.FindAllIndex(window, -1)
	if len(banners) == 0 {
		return "", ""
	}
	_, lines, ok := bytes.Cut(window[banners[len(banners)-1][1]:], []byte("\n"))
	if !ok {
		return "", ""
	}
	for _, view := range claudeCloudView.FindAllIndex(lines, -1) {
		receipt, _, terminated := bytes.Cut(lines[view[1]:], []byte("\n"))
		if !bytes.HasPrefix(receipt, []byte("https://claude.ai/code/")) {
			continue
		}
		id, url := claudeCloudSession(receipt, terminated || ended)
		if id != "" && !bytes.Contains(echo, []byte(id)) {
			return id, url
		}
	}
	return "", ""
}

// claudeCloudSession finds the session URL in stripped terminal text. Until
// the stream ends the ID must be followed by a non-ID character, so a URL
// split across reads is never cut short.
func claudeCloudSession(window []byte, ended bool) (string, string) {
	for _, match := range claudeCloudSessionURL.FindAllSubmatch(window, -1) {
		if len(match[2]) == 0 && !ended {
			continue
		}
		id := string(match[1])
		return id, "https://claude.ai/code/" + id
	}
	return "", ""
}

// classifyClaudeCloudFailure names the startup failure from fixed phrases.
// Only the fixed message is kept: terminal text can echo the prompt, so this
// uses the narrow launcher-specific phrase set rather than broad stderr patterns.
func classifyClaudeCloudFailure(window []byte, fail func(string, string) parsedObservation, code, message string) parsedObservation {
	lower := strings.ToLower(string(window))
	if claudeCloudTerminalAuthFailure(lower) {
		return fail(ClaudeCloudAuthRequired, claudeCloudAuthMessage)
	}
	if strings.Contains(lower, "environment") {
		for _, phrase := range []string{"not found", "invalid", "does not exist", "no access", "unknown", "could not"} {
			if strings.Contains(lower, phrase) {
				return fail("claude_cloud_env_invalid", "claude-cloud refused the cloud environment; check the account's env_ ID for this repository")
			}
		}
	}
	return fail(code, message)
}

// claudeCloudAuthMessage is the fixed auth failure text; the launcher's
// scoped sign-in command joins it when the process finishes.
const claudeCloudAuthMessage = "claude-cloud needs a stored claude.ai login for this launcher's account"

// claudeCloudTerminalAuthFailure matches only narrow launcher-specific sign-in
// phrases safe against task prompts echoed in PTY output or unstructured stdout.
func claudeCloudTerminalAuthFailure(text string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range []string{"not logged in", "/login", "login required", "please log in", "authentication failed", "authentication required", "unauthorized", "invalid api key", "oauth token", "claude.ai subscription", "no stored claude.ai login"} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// claudeCloudAuthFailure matches fixed sign-in phrases in structured JSON
// error fields from a rejected follow-up turn.
func claudeCloudAuthFailure(text string) bool {
	lower := strings.ToLower(text)
	return claudeCloudTerminalAuthFailure(lower) || diagnostic.AuthenticationRequired(lower)
}

// ansiStripper removes terminal escape sequences across read boundaries.
// Cursor motion and erase sequences become line breaks so separately drawn
// lines never run together; carriage returns do too. Forward motion within a
// line becomes one space: Claude Code draws the gap between words as an
// absolute column move (`trust ESC[17G this ESC[22G folder`), not as a space.
type ansiStripper struct {
	state byte
	// params holds the current CSI parameter bytes, up to maxCSIParams.
	params []byte
	// column is the zero-based cursor column. Every rune counts as one cell,
	// so after wide runes it can lag the terminal, never lead it.
	column int
}

// maxCSIParams bounds the parameter bytes kept for one CSI sequence.
const maxCSIParams = 32

const (
	ansiText = iota
	ansiEscape
	ansiCSI
	ansiString
	ansiStringEscape
)

func (s *ansiStripper) feed(chunk []byte) []byte {
	out := make([]byte, 0, len(chunk))
	for _, b := range chunk {
		switch s.state {
		case ansiText:
			switch {
			case b == 0x1b:
				s.state = ansiEscape
			case b == '\r' || b == '\n':
				out = append(out, '\n')
				s.column = 0
			case b == '\t':
				out = append(out, ' ')
				s.column += 8 - s.column%8
			case b < 0x20 || b == 0x7f:
			default:
				out = append(out, b)
				if b&0xc0 != 0x80 { // Not a UTF-8 continuation byte.
					s.column++
				}
			}
		case ansiEscape:
			switch b {
			case '[':
				s.state = ansiCSI
				s.params = s.params[:0]
			case ']', 'P', 'X', '^', '_':
				s.state = ansiString
			default:
				s.state = ansiText
			}
		case ansiCSI:
			if b >= 0x40 && b <= 0x7e {
				s.state = ansiText
				out = s.motion(out, b)
			} else if len(s.params) < maxCSIParams {
				s.params = append(s.params, b)
			}
		case ansiString:
			switch b {
			case 0x07:
				s.state = ansiText
			case 0x1b:
				s.state = ansiStringEscape
			}
		case ansiStringEscape:
			if b == '\\' {
				s.state = ansiText
			} else {
				s.state = ansiString
			}
		}
	}
	return out
}

// motion renders one completed CSI sequence as a space, a line break or
// nothing, and tracks the cursor column.
func (s *ansiStripper) motion(out []byte, final byte) []byte {
	first, second, _ := strings.Cut(string(s.params), ";")
	switch final {
	case 'C':
		s.column += csiCount(first)
		return append(out, ' ')
	case 'G':
		target := csiCount(first) - 1
		from := s.column
		s.column = target
		switch {
		case target > from:
			return append(out, ' ')
		case target == from:
			return out
		}
	case 'D':
		s.column = max(0, s.column-csiCount(first))
	case 'E', 'F':
		s.column = 0
	case 'H', 'f':
		s.column = csiCount(second) - 1
	case 'A', 'B', 'J', 'K', 'd':
	default:
		return out
	}
	return append(out, '\n')
}

// csiCount reads a CSI parameter, whose default and minimum are 1.
func csiCount(param string) int {
	n, err := strconv.Atoi(param)
	if err != nil || n < 1 {
		return 1
	}
	return min(n, 1<<16)
}

// StripANSI removes terminal escape sequences from one complete text.
func StripANSI(text []byte) []byte {
	var s ansiStripper
	return s.feed(text)
}

// prepareClaudeCloudLaunch coordinates settings.json protection per resolved
// path across overlapping launches. The first active launch snapshots the
// pre-launch file (and specifically permissions.defaultMode); subsequent
// overlapping launches share that pre-launch snapshot so a second launch can
// never capture the CLI's mutated state and restore it over the original.
func prepareClaudeCloudLaunch(_ string, argv, env []string) (func(), []string, error) {
	path := claudeSettingsPath(argv, env)
	if path == "" {
		return nil, nil, nil
	}
	release, ok := acquireSettingsGuard(path)
	if !ok {
		return nil, nil, nil
	}
	return release, nil, nil
}

// claudeSettingsPath reports the settings.json a launch of argv with env
// reads. Account launchers named claude-<N> or claude-<N>-cloud always pin
// CLAUDE_CONFIG_DIR to $HOME/.claude-<N> (overriding any inherited value);
// bare claude uses $CLAUDE_CONFIG_DIR when set, else $HOME/.claude.
func claudeSettingsPath(argv, env []string) string {
	home := strings.TrimSpace(envValue(env, "HOME"))
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" && len(argv) > 0 {
		if match := claudeProfileLauncher.FindStringSubmatch(filepath.Base(argv[0])); match != nil {
			return filepath.Join(home, ".claude-"+match[1], "settings.json")
		}
	}
	if dir := strings.TrimSpace(envValue(env, "CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "settings.json")
	}
	if home == "" || len(argv) == 0 {
		return ""
	}
	return filepath.Join(home, ".claude", "settings.json")
}

// maxSettingsBytes bounds the snapshot; a larger file is left unguarded.
const maxSettingsBytes = 4 << 20

type settingsGuard struct {
	path           string
	original       []byte
	mode           os.FileMode
	hasDefaultMode bool
	defaultMode    any
	count          int
}

var (
	settingsGuardsMu sync.Mutex
	settingsGuards   = map[string]*settingsGuard{}
)

func acquireSettingsGuard(path string) (func(), bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	settingsGuardsMu.Lock()
	defer settingsGuardsMu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { releaseSettingsGuard(real) }) }
	if active, ok := settingsGuards[real]; ok {
		active.count++
		return release, true
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSettingsBytes {
		return nil, false
	}
	original, err := os.ReadFile(real)
	if err != nil {
		return nil, false
	}
	guard := &settingsGuard{path: real, original: original, mode: info.Mode().Perm(), count: 1}
	guard.defaultMode, guard.hasDefaultMode = extractDefaultPermissionMode(original)
	settingsGuards[real] = guard
	return release, true
}

func releaseSettingsGuard(real string) {
	settingsGuardsMu.Lock()
	defer settingsGuardsMu.Unlock()
	guard, ok := settingsGuards[real]
	if !ok {
		return
	}
	guard.count--
	if guard.count > 0 {
		return
	}
	delete(settingsGuards, real)
	// Restore while holding settingsGuardsMu so a starting launch cannot
	// snapshot the drifted settings.json before the previous launch repairs it.
	guard.restore()
}

func extractDefaultPermissionMode(body []byte) (any, bool) {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return nil, false
	}
	perms, ok := doc["permissions"].(map[string]any)
	if !ok {
		return nil, false
	}
	val, exists := perms["defaultMode"]
	return val, exists
}

// restore repairs permissions.defaultMode drift atomically while preserving
// unrelated valid edits made during the launch. If the file vanished or is no
// longer valid JSON, it falls back to restoring the exact pre-launch bytes.
func (g *settingsGuard) restore() {
	info, statErr := os.Lstat(g.path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			_ = writeFileAtomic(g.path, g.original, g.mode)
		}
		return
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return
	}
	if info.Size() > maxSettingsBytes {
		return
	}
	f, err := os.Open(g.path)
	if err != nil {
		if os.IsNotExist(err) {
			_ = writeFileAtomic(g.path, g.original, g.mode)
		}
		return
	}
	current, err := io.ReadAll(io.LimitReader(f, maxSettingsBytes+1))
	_ = f.Close()
	if err != nil || len(current) > maxSettingsBytes {
		return
	}
	if bytes.Equal(current, g.original) {
		return
	}
	var doc map[string]any
	if json.Unmarshal(current, &doc) != nil {
		_ = writeFileAtomic(g.path, g.original, g.mode)
		return
	}
	curMode, curHas := extractDefaultPermissionMode(current)
	if curHas == g.hasDefaultMode && reflect.DeepEqual(curMode, g.defaultMode) {
		// Unrelated settings were edited cleanly without drifting defaultMode.
		return
	}
	if g.hasDefaultMode {
		perms, ok := doc["permissions"].(map[string]any)
		if !ok {
			perms = map[string]any{}
			doc["permissions"] = perms
		}
		perms["defaultMode"] = g.defaultMode
	} else if perms, ok := doc["permissions"].(map[string]any); ok {
		delete(perms, "defaultMode")
		if len(perms) == 0 {
			delete(doc, "permissions")
		}
	}
	// If restoring defaultMode reproduces the exact original document, write
	// g.original verbatim so formatting and key order stay byte-identical.
	var origDoc map[string]any
	if json.Unmarshal(g.original, &origDoc) == nil && reflect.DeepEqual(doc, origDoc) {
		_ = writeFileAtomic(g.path, g.original, g.mode)
		return
	}
	patched, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		_ = writeFileAtomic(g.path, g.original, g.mode)
		return
	}
	patched = append(patched, '\n')
	_ = writeFileAtomic(g.path, patched, g.mode)
}

func writeFileAtomic(path string, body []byte, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o600
	} else {
		mode &= 0o777
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("refusing atomic write to non-regular or symlink path")
		}
		mode &= info.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".agentctl-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(name)
		}
	}()
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(body); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("refusing atomic write to non-regular or symlink path")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
