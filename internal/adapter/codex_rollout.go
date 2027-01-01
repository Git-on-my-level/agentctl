package adapter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/cloudauth"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

const (
	codexRolloutMaxLineBytes = 32 << 20
	codexRolloutMaxRecords   = 100000
	codexRolloutMaxEntries   = 50000
	codexNeverPolicyError    = "approval policy is Never; reject command — you cannot ask for escalated permissions if the approval policy is Never"
	codexRolloutFailure      = "codex_rollout_evidence_unavailable"
)

type codexRolloutCheckpoint struct {
	ThreadID    string
	Path        string
	Size        int64
	Captured    bool
	Unavailable bool
}

type codexRolloutFile struct {
	Path    string
	Size    int64
	ModTime int64
}

type codexRolloutCall struct {
	Name      string
	Escalated bool
}

// effectiveCodexHome resolves only the home selected for this child. In
// particular, rollout lookup never falls back to another user's or session's
// Codex directory. An account launcher (codex-<acct>) exports
// CODEX_HOME=$HOME/.codex-<acct> itself, so env does not show it.
func effectiveCodexHome(launcher string, env []string, childDir string) (string, error) {
	home := envValue(env, "CODEX_HOME")
	if home == "" {
		userHome := envValue(env, "HOME")
		if userHome == "" {
			var err error
			if userHome, err = os.UserHomeDir(); err != nil {
				return "", err
			}
		}
		home = filepath.Join(userHome, ".codex")
		if account := cloudauth.Account(cloudauth.CodexCloud, launcher); account != "" {
			home += "-" + account
		}
	}
	if filepath.IsAbs(home) {
		return filepath.Clean(home), nil
	}
	if childDir == "" {
		var err error
		childDir, err = os.Getwd()
		if err != nil {
			return "", err
		}
	} else if !filepath.IsAbs(childDir) {
		var err error
		childDir, err = filepath.Abs(childDir)
		if err != nil {
			return "", err
		}
	}
	return filepath.Clean(filepath.Join(childDir, home)), nil
}

// codexRolloutCheckpointForLaunch is called before the child starts. A fresh
// invocation has no known thread ID yet, so its first matching rollout is
// read from byte zero. A resume invocation names its thread in argv; capture
// that exact file's size before any current-turn records can be appended.
func codexRolloutCheckpointForLaunch(codexHome, threadID string) codexRolloutCheckpoint {
	checkpoint := codexRolloutCheckpoint{ThreadID: threadID, Captured: true}
	if threadID == "" {
		return checkpoint
	}
	if !validCodexThreadID(threadID) || codexHome == "" {
		checkpoint.Unavailable = true
	} else if file, found, err := latestCodexRollout(codexHome, threadID); err != nil {
		checkpoint.Unavailable = true
	} else if found {
		checkpoint.Path = file.Path
		checkpoint.Size = file.Size
	}
	return checkpoint
}

// observeCodexThreadID fills only the identity left unknown by a fresh launch.
// The evidence boundary itself is always captured before the child starts;
// stdout timing can reveal the rollout identity but never moves that boundary.
func (p *processRecord) observeCodexThreadID(threadID string) {
	if threadID == "" {
		return
	}
	p.mu.Lock()
	if p.codexRolloutCheckpoint.Captured && p.codexRolloutCheckpoint.ThreadID == "" {
		p.codexRolloutCheckpoint.ThreadID = threadID
	}
	p.mu.Unlock()
}

// verifyCodexRollout reads only the current thread's latest rollout and only
// the bytes appended after launch when that resumed thread already had a file.
// An unreadable or incomplete native record fails closed before turn.completed
// can be accepted as success.
func (p *processRecord) verifyCodexRollout(obs parsedObservation) parsedObservation {
	p.mu.Lock()
	checkpoint := p.codexRolloutCheckpoint
	p.mu.Unlock()
	threadID := firstNonEmpty(obs.SessionID, checkpoint.ThreadID)
	if threadID == "" || !validCodexThreadID(threadID) || p.codexHome == "" || checkpoint.Unavailable ||
		(checkpoint.Captured && checkpoint.ThreadID != "" && checkpoint.ThreadID != threadID) {
		return codexRolloutUnavailableObservation(threadID)
	}
	file, found, err := latestCodexRollout(p.codexHome, threadID)
	if err != nil || !found {
		return codexRolloutUnavailableObservation(threadID)
	}
	offset := int64(0)
	needSessionMeta := true
	if checkpoint.Captured && checkpoint.Path != "" && checkpoint.Path == file.Path {
		offset = checkpoint.Size
		needSessionMeta = false
	}
	items, denied, err := readCodexRolloutDelta(file, offset, threadID, needSessionMeta)
	if err != nil || items == 0 {
		return codexRolloutUnavailableObservation(threadID)
	}
	if denied {
		return codexCommandDeclinedObservation(threadID)
	}
	return obs
}

// codexResumeThreadID extracts only a canonical UUID positional following the
// verified `exec resume` command. Fresh launches deliberately return empty so
// their newly-created rollout is consumed from its beginning.
func codexResumeThreadID(argv []string) string {
	for i, arg := range argv {
		if arg != "exec" {
			continue
		}
		resume := i + 1 + codexExecPrefixLen(argv[i+1:])
		if resume >= len(argv) || argv[resume] != "resume" {
			continue
		}
		for j := resume + 1; j < len(argv); j++ {
			arg := argv[j]
			if arg == "--" {
				return ""
			}
			name, _, inline := strings.Cut(arg, "=")
			if strings.HasPrefix(arg, "-") {
				if takesValue, known := codexResumeFlags[name]; known && takesValue && !inline {
					j++
				}
				continue
			}
			if validCodexThreadID(arg) {
				return arg
			}
		}
	}
	return ""
}

func codexEphemeralDelegationError() error {
	return &AdapterError{
		Code:    ErrCapabilityUnavailable,
		Message: "Codex --ephemeral cannot be delegated because pre-execution policy denials require a persistent rollout",
		Details: map[string]any{"diagnostic_code": "codex_ephemeral_delegation_unsupported"},
	}
}

func codexRolloutUnavailableObservation(threadID string) parsedObservation {
	return parsedObservation{
		SessionID:   threadID,
		Kind:        "terminal",
		SourceState: codexRolloutFailure,
		State:       StateFailed,
		Liveness:    LivenessExited,
		Terminal:    true,
		Error:       "Codex completed a turn, but its current rollout could not be verified.",
		Data: map[string]any{
			"family":             "codex",
			"diagnostic_code":    codexRolloutFailure,
			"failure_category":   "native",
			"failure_structured": true,
		},
	}
}

func validCodexThreadID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for i, r := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func latestCodexRollout(codexHome, threadID string) (codexRolloutFile, bool, error) {
	sessions := filepath.Join(codexHome, "sessions")
	resolved, err := filepath.EvalSymlinks(sessions)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return codexRolloutFile{}, false, nil
		}
		return codexRolloutFile{}, false, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return codexRolloutFile{}, false, nil
		}
		return codexRolloutFile{}, false, err
	}
	if !info.IsDir() {
		return codexRolloutFile{}, false, errors.New("sessions is not a directory")
	}
	var candidates []codexRolloutFile
	entries := 0
	err = filepath.WalkDir(resolved, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// Keep searching after an unreadable sibling. The entry cap below
			// still bounds a readable tree.
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		entries++
		if entries > codexRolloutMaxEntries {
			return errors.New("session entry bound exceeded")
		}
		if entry.IsDir() || !isCodexRolloutFilename(entry.Name(), threadID) {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return err
		}
		if !fileInfo.Mode().IsRegular() || fileInfo.Size() < 0 {
			return nil
		}
		candidates = append(candidates, codexRolloutFile{Path: path, Size: fileInfo.Size(), ModTime: fileInfo.ModTime().UnixNano()})
		return nil
	})
	if err != nil {
		return codexRolloutFile{}, false, err
	}
	if len(candidates) == 0 {
		return codexRolloutFile{}, false, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].ModTime != candidates[j].ModTime {
			return candidates[i].ModTime > candidates[j].ModTime
		}
		return candidates[i].Path > candidates[j].Path
	})
	return candidates[0], true, nil
}

func isCodexRolloutFilename(name, threadID string) bool {
	if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
		return false
	}
	index := strings.Index(name, threadID)
	if index < len("rollout-") || index == 0 || name[index-1] != '-' {
		return false
	}
	end := index + len(threadID)
	return end < len(name) && (name[end] == '.' || name[end] == '_' || name[end] == '-')
}

func readCodexRolloutDelta(file codexRolloutFile, offset int64, threadID string, needSessionMeta bool) (int, bool, error) {
	opened, err := os.Open(file.Path)
	if err != nil {
		return 0, false, err
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < offset {
		return 0, false, errors.New("rollout changed or exceeded its bound")
	}
	deltaSize := info.Size() - offset
	if deltaSize == 0 {
		return 0, false, errors.New("rollout delta is empty")
	}
	var finalByte [1]byte
	if n, err := opened.ReadAt(finalByte[:], info.Size()-1); err != nil || n != 1 || finalByte[0] != '\n' {
		return 0, false, errors.New("rollout delta is incomplete")
	}
	if _, err := opened.Seek(offset, io.SeekStart); err != nil {
		return 0, false, err
	}
	limited := &io.LimitedReader{R: opened, N: deltaSize}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64<<10), codexRolloutMaxLineBytes)
	calls := map[string]codexRolloutCall{}
	outputs := map[string]bool{}
	responseItems := 0
	records := 0
	matchedDenial := false
	sawSessionMeta := !needSessionMeta
	for scanner.Scan() {
		records++
		if records > codexRolloutMaxRecords {
			return 0, false, errors.New("rollout record bound exceeded")
		}
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var wire struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(line, &wire); err != nil || wire.Type == "" {
			return 0, false, errors.New("malformed rollout record")
		}
		switch wire.Type {
		case "session_meta":
			var payload struct {
				ID string `json:"id"`
			}
			if len(wire.Payload) == 0 || json.Unmarshal(wire.Payload, &payload) != nil || payload.ID != threadID {
				return 0, false, errors.New("rollout thread metadata mismatch")
			}
			sawSessionMeta = true
		case "response_item":
			responseItems++
			var payload struct {
				Type      string          `json:"type"`
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
				Output    json.RawMessage `json:"output"`
			}
			if len(wire.Payload) == 0 || json.Unmarshal(wire.Payload, &payload) != nil || payload.Type == "" {
				return 0, false, errors.New("malformed response item")
			}
			switch payload.Type {
			case "function_call":
				// Tool calls that the model later corrects are ordinary rollout
				// history, not corruption. Only a well-formed exec request can
				// establish that the exact policy response was a pre-execution
				// denial.
				if payload.CallID == "" || payload.Name == "" {
					return 0, false, errors.New("malformed function call")
				}
				if _, exists := calls[payload.CallID]; exists {
					return 0, false, errors.New("duplicate function call id")
				}
				call := codexRolloutCall{Name: payload.Name}
				if payload.Name == "exec_command" {
					call.Escalated = codexExecRequestsEscalation(payload.Arguments)
				}
				calls[payload.CallID] = call
			case "function_call_output":
				if payload.CallID == "" || len(payload.Output) == 0 {
					return 0, false, errors.New("malformed function output")
				}
				if outputs[payload.CallID] {
					return 0, false, errors.New("duplicate function output id")
				}
				outputs[payload.CallID] = true
				// Codex tool outputs are type-directed. Image and other
				// multimodal tools can return arrays; only a string exactly
				// matching the native policy error can be denial evidence.
				var output string
				if json.Unmarshal(payload.Output, &output) != nil {
					continue
				}
				if output == codexNeverPolicyError {
					call, correlated := calls[payload.CallID]
					matchedDenial = matchedDenial || correlated && call.Name == "exec_command" && call.Escalated
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, false, err
	}
	if limited.N != 0 {
		return 0, false, errors.New("rollout changed while being read")
	}
	if !sawSessionMeta {
		return 0, false, errors.New("rollout is missing session metadata")
	}
	return responseItems, matchedDenial, nil
}

func codexExecRequestsEscalation(raw json.RawMessage) bool {
	var args any
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil {
		return false
	}
	if encoded, ok := args.(string); ok {
		if err := json.Unmarshal([]byte(encoded), &args); err != nil {
			return false
		}
	}
	object, ok := args.(map[string]any)
	if !ok {
		return false
	}
	command, ok := object["cmd"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		return false
	}
	sandboxPermissions, hasSandboxPermissions := object["sandbox_permissions"].(string)
	if _, exists := object["sandbox_permissions"]; exists && !hasSandboxPermissions {
		return false
	}
	additional, hasAdditional := object["additional_permissions"]
	switch sandboxPermissions {
	case "require_escalated":
		if hasAdditional {
			return false
		}
		return true
	case "with_additional_permissions":
		if !hasAdditional || !validCodexAdditionalPermissions(additional) {
			return false
		}
		return true
	default:
		return false
	}
}

func validCodexAdditionalPermissions(raw any) bool {
	profile, ok := raw.(map[string]any)
	if !ok || len(profile) == 0 {
		return false
	}
	requested := false
	for key, value := range profile {
		switch key {
		case "network":
			network, ok := value.(map[string]any)
			if !ok {
				return false
			}
			enabled, ok := network["enabled"].(bool)
			if !ok || len(network) != 1 {
				return false
			}
			requested = requested || enabled
		case "file_system":
			fileSystem, ok := value.(map[string]any)
			if !ok {
				return false
			}
			if entries, ok := fileSystem["entries"].([]any); ok {
				requested = requested || len(entries) > 0
			} else {
				for _, field := range []string{"read", "write"} {
					paths, exists := fileSystem[field]
					if !exists {
						continue
					}
					list, ok := paths.([]any)
					if !ok {
						return false
					}
					requested = requested || len(list) > 0
				}
			}
		default:
			return false
		}
	}
	return requested
}

// Read only the bounded tail of this thread. Usage is advisory and independent
// of the launch checkpoint used for policy verification.
func codexUsageWindow(home, threadID string) *model.UsageWindow {
	window, _ := codexRolloutUsage(home, threadID, nil)
	return window
}

func codexRolloutUsage(home, threadID string, checkpoint *codexRolloutCheckpoint) (*model.UsageWindow, *TokenUsage) {
	if home == "" || !validCodexThreadID(threadID) {
		return nil, nil
	}
	file, found, err := latestCodexRollout(home, threadID)
	if err != nil || !found {
		return nil, nil
	}
	return readCodexUsage(file, threadID, checkpoint)
}

func readCodexUsage(file codexRolloutFile, threadID string, checkpoint *codexRolloutCheckpoint) (*model.UsageWindow, *TokenUsage) {
	before, err := os.Lstat(file.Path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, nil
	}
	f, err := os.Open(file.Path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || info.Size() != file.Size {
		return nil, nil
	}
	offset := max(0, file.Size-codexRolloutMaxLineBytes)
	scanner := bufio.NewScanner(io.NewSectionReader(f, offset, file.Size-offset))
	scanner.Buffer(make([]byte, 64<<10), codexRolloutMaxLineBytes)
	// Track actual record boundaries independently of scanner read-ahead.
	position := offset
	if checkpoint != nil {
		scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
			advance, line, err := bufio.ScanLines(data, atEOF)
			position += int64(advance)
			return advance, line, err
		})
	}
	if offset > 0 {
		var previous [1]byte
		if _, err := f.ReadAt(previous[:], offset-1); err != nil {
			return nil, nil
		}
		if previous[0] != '\n' {
			scanner.Scan()
		}
	}
	var window *model.UsageWindow
	var baseline, current *TokenUsage
	count := checkpoint != nil && checkpoint.Captured && !checkpoint.Unavailable &&
		checkpoint.ThreadID == threadID && checkpoint.Size >= position && checkpoint.Size < file.Size &&
		(checkpoint.Path == file.Path || checkpoint.Path == "" && checkpoint.Size == 0)
	if count && checkpoint.Size == 0 {
		baseline = &TokenUsage{}
	} else if count {
		var previous [1]byte
		_, err := f.ReadAt(previous[:], checkpoint.Size-1)
		count = err == nil && previous[0] == '\n'
	}
	for records := 0; scanner.Scan(); records++ {
		if records >= codexRolloutMaxRecords {
			return window, nil
		}
		var event struct {
			Type    string `json:"type"`
			Payload struct {
				Type   string          `json:"type"`
				Limits json.RawMessage `json:"rate_limits"`
				Info   struct {
					Total map[string]any `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			count = false
			continue
		}
		if event.Type != "event_msg" || event.Payload.Type != "token_count" {
			continue
		}
		if limits := codexRateLimits(event.Payload.Limits); limits != nil {
			window = limits
		}
		if count && event.Payload.Info.Total != nil {
			total := codexRolloutTotal(event.Payload.Info.Total)
			if position <= checkpoint.Size {
				baseline = total
			} else {
				current = total
			}
		}
	}
	if scanner.Err() != nil {
		return nil, nil
	}
	if !count || baseline == nil || current == nil || *current == *baseline {
		return window, nil
	}
	delta := &TokenUsage{
		Input: current.Input - baseline.Input, Output: current.Output - baseline.Output,
		CacheRead: current.CacheRead - baseline.CacheRead, CacheWrite: current.CacheWrite - baseline.CacheWrite,
		Reasoning: current.Reasoning - baseline.Reasoning,
	}
	if delta.Input < 0 || delta.Output < 0 || delta.CacheRead < 0 || delta.CacheWrite < 0 || delta.Reasoning < 0 {
		return window, nil
	}
	return window, delta
}

// Cumulative totals can repeat on rate-limit updates. Subtract the last
// pre-launch snapshot once, and require both sides for a resumed thread.
func codexRolloutTotal(raw map[string]any) *TokenUsage {
	for _, key := range []string{"input_tokens", "output_tokens", "cached_input_tokens", "reasoning_output_tokens", "cache_write_input_tokens"} {
		value, present := raw[key]
		if !present && key != "input_tokens" && key != "output_tokens" {
			continue
		}
		if _, ok := opencodeNonnegativeInt(value); !ok {
			return nil
		}
	}
	usage := subscriptionUsage(map[string]any{"usage": raw}, true)
	input, _ := opencodeNonnegativeInt(raw["input_tokens"])
	if usage.CacheRead > input || usage.Reasoning > usage.Output {
		return nil
	}
	return usage
}

func codexRateLimits(raw json.RawMessage) *model.UsageWindow {
	type limit struct {
		Percent *float64 `json:"used_percent"`
		Minutes int64    `json:"window_minutes"`
		Reset   int64    `json:"resets_at"`
	}
	var limits struct {
		Plan               string `json:"plan_type"`
		Primary, Secondary limit
	}
	if json.Unmarshal(raw, &limits) != nil {
		return nil
	}
	reset := func(seconds int64) *time.Time {
		if seconds <= 0 || seconds > 253402300799 {
			return nil
		}
		t := time.Unix(seconds, 0).UTC()
		return &t
	}
	w := model.UsageWindow{
		PrimaryUsedPercent: limits.Primary.Percent, PrimaryWindowMinutes: limits.Primary.Minutes, PrimaryResetsAt: reset(limits.Primary.Reset),
		SecondaryUsedPercent: limits.Secondary.Percent, SecondaryWindowMinutes: limits.Secondary.Minutes, SecondaryResetsAt: reset(limits.Secondary.Reset),
	}
	if model.ValidUsageLabel(limits.Plan) {
		w.Plan = limits.Plan
	}
	if w == (model.UsageWindow{}) || w.Validate() != nil {
		return nil
	}
	return &w
}
