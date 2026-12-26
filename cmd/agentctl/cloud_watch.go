package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
)

// A Claude Code cloud session has no status command: the only external
// signal of its progress is the claude/... branch it pushes. These helpers
// read that signal without touching the caller's checkout. git ls-remote
// lists the origin's refs; a commit message is read from a throwaway bare
// repository that is deleted afterwards.

const (
	claudeCloudRefPrefix      = "refs/heads/claude/"
	antigravityCloudRefPrefix = "refs/heads/antigravity/"
	// maxWatchRefs bounds the stored baseline; beyond it the baseline is
	// reported unavailable rather than silently truncated.
	maxWatchRefs = 1000
	// maxWatchEvents bounds the progress events one watch reports.
	maxWatchEvents = 20
	// watchHistoryDepth is how many recent commits of a pushed branch are
	// read for Agentctl-Run trailers, so a later trailer-less commit keeps
	// the branch correlated.
	watchHistoryDepth = 50
)

// claudeCloudBaselineTimeout bounds the launch-time ls-remote so an offline
// origin never delays the launch for long.
var claudeCloudBaselineTimeout = 5 * time.Second

// watchGitTimeout bounds each git command a watch runs.
var watchGitTimeout = 60 * time.Second

var gitObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// watchGitEnv drops repository-selecting variables an outer Git hook may
// have exported, and keeps Git from prompting or taking optional locks.
func watchGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_COMMON_DIR", "GIT_PREFIX":
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

// runWatchGit runs one bounded git command and returns at most limit bytes of
// stdout. Its stderr is never surfaced: it can carry remote URLs.
func runWatchGit(ctx context.Context, dir string, limit int64, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, watchGitTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	command.Env = watchGitEnv()
	command.WaitDelay = 250 * time.Millisecond
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	// A Git transport may still hold the write end after Git is killed.
	stop := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stop()
	body, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := command.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if waitErr != nil {
		return nil, waitErr
	}
	if readErr != nil {
		return nil, readErr
	}
	if int64(len(body)) > limit {
		return nil, errors.New("git output exceeds its limit")
	}
	return body, nil
}

// cloudBranchPrefix is where a harness's cloud session pushes: claude cloud
// picks claude/..., and the antigravity-cloud handoff footer asks for
// antigravity/....
func cloudBranchPrefix(harness string) string {
	if harness == "antigravity-cloud" {
		return antigravityCloudRefPrefix
	}
	return claudeCloudRefPrefix
}

// lsRemoteCloudRefs lists the origin's tips under prefix, read-only.
func lsRemoteCloudRefs(ctx context.Context, cwd, prefix string) (map[string]string, error) {
	body, err := runWatchGit(ctx, cwd, 4<<20, "-C", cwd, "--no-optional-locks", "ls-remote", "origin", prefix+"*")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		sha, ref, ok := strings.Cut(strings.TrimSpace(scanner.Text()), "\t")
		if !ok || !gitObjectID.MatchString(sha) || !strings.HasPrefix(ref, prefix) || strings.ContainsAny(ref, " \t") {
			continue
		}
		refs[ref] = sha
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return refs, nil
}

// snapshotCloudRefs records the origin's watched tips before a cloud launch. It is best effort: offline, slow or oversized origins
// yield an unavailable baseline and never block the launch.
func snapshotCloudRefs(ctx context.Context, cwd, repo, tag, prefix string) *model.CloudWatch {
	watch := &model.CloudWatch{Repo: repo, RunTag: tag, BaselineStatus: model.CloudWatchBaselineUnavailable}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeCloudBaselineTimeout)
	defer cancel()
	refs, err := lsRemoteCloudRefs(ctx, cwd, prefix)
	if err != nil || len(refs) > maxWatchRefs {
		return watch
	}
	watch.BaselineStatus = model.CloudWatchBaselineCaptured
	if len(refs) != 0 {
		watch.BaselineRefs = refs
	}
	return watch
}

func cloneCloudWatch(watch model.CloudWatch) model.CloudWatch {
	if watch.BaselineRefs != nil {
		refs := make(map[string]string, len(watch.BaselineRefs))
		for ref, sha := range watch.BaselineRefs {
			refs[ref] = sha
		}
		watch.BaselineRefs = refs
	}
	return watch
}

// remoteCommit is what the watch reads from one pushed tip: its subject and
// trailers, and every Agentctl-Run value in the branch's recent history.
type remoteCommit struct {
	SHA     string
	Subject string
	Run     string
	Status  string
	Runs    map[string]bool
}

// inspectRemoteCommit reads one tip's message from a throwaway bare
// repository: git init --bare, configure origin (and any local core.sshCommand)
// in the scratch repo's 0600 config file so credential-bearing URLs never
// appear in process argv, then shallow-fetch by remote name and read git log.
// The caller's checkout, refs and FETCH_HEAD are never written; the scratch
// directory is removed before returning.
func inspectRemoteCommit(ctx context.Context, cwd, ref, sha string) (remoteCommit, error) {
	url, err := runWatchGit(ctx, cwd, 64<<10, "-C", cwd, "--no-optional-locks", "remote", "get-url", "origin")
	if err != nil {
		return remoteCommit{}, err
	}
	origin := strings.TrimSpace(string(url))
	if origin == "" || strings.HasPrefix(origin, "-") || strings.ContainsAny(origin, "\r\n") {
		return remoteCommit{}, errors.New("origin has no usable URL")
	}
	sshCommand := ""
	if raw, sshErr := runWatchGit(ctx, cwd, 64<<10, "-C", cwd, "--no-optional-locks", "config", "--get", "core.sshCommand"); sshErr == nil {
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && !strings.ContainsAny(trimmed, "\r\n") {
			sshCommand = trimmed
		}
	}
	scratch, err := os.MkdirTemp("", "agentctl-watch-")
	if err != nil {
		return remoteCommit{}, err
	}
	defer os.RemoveAll(scratch)
	if _, err := runWatchGit(ctx, scratch, 64<<10, "init", "--bare", "--quiet", scratch); err != nil {
		return remoteCommit{}, err
	}
	if err := writeScratchWatchRemoteConfig(filepath.Join(scratch, "config"), origin, sshCommand); err != nil {
		return remoteCommit{}, err
	}
	// Fetch from the checkout's directory so a relative origin path resolves
	// as it does for the checkout; --git-dir keeps every write in scratch,
	// and fetching by remote name keeps any URL credentials out of argv.
	// Only commit messages are read, so skip trees and files: on a large
	// repository they are over a gigabyte and outlast watchGitTimeout.
	fetched := false
	depth := fmt.Sprintf("--depth=%d", watchHistoryDepth)
	for _, want := range []string{sha, ref} {
		if err := ctx.Err(); err != nil {
			return remoteCommit{}, err
		}
		if _, err := runWatchGit(ctx, cwd, 64<<10, "--git-dir", scratch, "fetch", "--quiet", "--no-tags", depth, "--filter=tree:0", "origin", want); err == nil {
			fetched = true
			break
		}
	}
	if !fetched {
		return remoteCommit{}, errors.New("could not fetch the pushed commit")
	}
	body, err := runWatchGit(ctx, scratch, 4<<20, "--git-dir", scratch, "log", fmt.Sprintf("-%d", watchHistoryDepth), "--format=%H%x00%B%x1e", "FETCH_HEAD")
	if err != nil {
		return remoteCommit{}, err
	}
	var commit remoteCommit
	runs := map[string]bool{}
	for i, record := range strings.Split(string(body), "\x1e") {
		head, message, ok := strings.Cut(strings.TrimLeft(record, "\n"), "\x00")
		if !ok || !gitObjectID.MatchString(strings.TrimSpace(head)) {
			continue
		}
		parsed := parseAgentctlTrailers(message)
		if parsed.Run != "" {
			runs[parsed.Run] = true
		}
		if i == 0 {
			commit = parsed
			commit.SHA = strings.TrimSpace(head)
		}
	}
	if commit.SHA == "" {
		return remoteCommit{}, errors.New("unreadable commit")
	}
	commit.Runs = runs
	return commit, nil
}

// writeScratchWatchRemoteConfig atomically rewrites the throwaway bare repo's
// config file with 0600 permissions and the origin URL (plus optional local
// core.sshCommand) so no credential-bearing URL passes through process argv or
// sits in a 0644 config file.
func writeScratchWatchRemoteConfig(configPath, origin, sshCommand string) error {
	info, err := os.Lstat(configPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("scratch git config must be a regular file")
	}
	existing, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		buf.WriteByte('\n')
	}
	if sshCommand != "" {
		buf.WriteString("[core]\n\tsshCommand = ")
		buf.WriteString(gitConfigEscape(sshCommand))
		buf.WriteByte('\n')
	}
	buf.WriteString("[remote \"origin\"]\n\turl = ")
	buf.WriteString(gitConfigEscape(origin))
	buf.WriteByte('\n')
	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".config-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if cur, statErr := os.Lstat(configPath); statErr == nil && cur.Mode()&os.ModeSymlink != 0 {
		return errors.New("scratch git config must not be a symlink")
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func gitConfigEscape(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

var trailerValue = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// parseAgentctlTrailers reads the subject and the Agentctl-Run / Agentctl-Status
// trailers from the trailing trailer paragraph only, so body prose mentioning
// "Agentctl-Status: done" cannot falsely terminate a watch.
func parseAgentctlTrailers(message string) remoteCommit {
	var commit remoteCommit
	lines := strings.Split(strings.ReplaceAll(message, "\r\n", "\n"), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			commit.Subject = boundedText(trimmed, 200)
			break
		}
	}
	// Trim trailing blank lines, then scan only the final paragraph.
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start := end
	for start > 0 && strings.TrimSpace(lines[start-1]) != "" {
		start--
	}
	for _, line := range lines[start:end] {
		line = strings.TrimSpace(line)
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if !trailerValue.MatchString(value) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "agentctl-run":
			commit.Run = strings.ToLower(value)
		case "agentctl-status":
			commit.Status = strings.ToLower(value)
		}
	}
	return commit
}

// Values for the watch_state a remote watch reports.
const (
	watchFirstPush    = "first_push"
	watchCommitUpdate = "commit_update"
	watchDone         = "done"
	watchBlocked      = "blocked"
	watchStallTimeout = "stall_timeout"
)

// Values for the correlation a remote watch reports.
const (
	correlationTrailer        = "agentctl_run_trailer"
	correlationInferredSingle = "inferred_single_branch"
)

type remoteWatchOptions struct {
	cwd              string
	pollInterval     time.Duration
	firstPushTimeout time.Duration
	stallTimeout     time.Duration
	until            string
}

type remoteWatchEvent struct {
	WatchState     string    `json:"watch_state"`
	Branch         string    `json:"branch"`
	CommitSHA      string    `json:"commit_sha"`
	CommitSubject  string    `json:"commit_subject,omitempty"`
	AgentctlStatus string    `json:"agentctl_status,omitempty"`
	RunStatus      string    `json:"run_status,omitempty"`
	PRURL          string    `json:"pr_url,omitempty"`
	ObservedAt     time.Time `json:"observed_at"`
}

// remoteWatchResult is the outcome of one watch. It names refs and commits
// only: no remote URL, credentials or prompt text.
type remoteWatchResult struct {
	ExecutionID    string             `json:"id"`
	WatchState     string             `json:"watch_state"`
	Until          string             `json:"until"`
	Repo           string             `json:"repo,omitempty"`
	RunTag         string             `json:"run_tag,omitempty"`
	SessionID      string             `json:"session_id,omitempty"`
	SessionURL     string             `json:"session_url,omitempty"`
	Branch         string             `json:"branch,omitempty"`
	Ref            string             `json:"ref,omitempty"`
	CommitSHA      string             `json:"commit_sha,omitempty"`
	CommitSubject  string             `json:"commit_subject,omitempty"`
	AgentctlStatus string             `json:"agentctl_status,omitempty"`
	Correlation    string             `json:"correlation,omitempty"`
	RunID          string             `json:"run_id,omitempty"`
	RunStatus      string             `json:"run_status,omitempty"`
	AgentStatus    string             `json:"agent_status,omitempty"`
	PRURL          string             `json:"pr_url,omitempty"`
	StallReason    string             `json:"stall_reason,omitempty"`
	BaselineStatus string             `json:"baseline_status"`
	Polls          int                `json:"polls"`
	RemoteErrors   int                `json:"remote_errors"`
	ElapsedSeconds int64              `json:"elapsed_seconds"`
	Events         []remoteWatchEvent `json:"events"`
}

// remoteWatcher follows one claude-cloud session's pushes.
type remoteWatcher struct {
	cwd      string
	tag      string
	baseline map[string]string
	// inferable allows inferred_single_branch: only with a captured baseline.
	inferable bool
	inspect   func(ctx context.Context, cwd, ref, sha string) (remoteCommit, error)
	list      func(ctx context.Context, cwd string) (map[string]string, error)

	commits     map[string]remoteCommit
	correlation string
	matchedRef  string
	matchedSHA  string
	initialSHA  string
	polled      bool
	unread      int // pushed tips this poll could not read
}

// poll lists the origin once and returns the event this poll produced, if
// any. Inspection failures leave a ref for the next poll.
func (w *remoteWatcher) poll(ctx context.Context) (*remoteWatchEvent, error) {
	refs, err := w.list(ctx, w.cwd)
	if err != nil {
		return nil, err
	}
	first := !w.polled
	w.polled = true
	if w.matchedRef == "" {
		changed := make([]string, 0)
		for ref, sha := range refs {
			if w.baseline[ref] != sha {
				changed = append(changed, ref)
			}
		}
		sort.Strings(changed)
		var tagged []string
		var firstTagged, onlyUntagged remoteCommit
		untagged := 0
		for _, ref := range changed {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			commit, ok := w.commit(ctx, ref, refs[ref])
			if !ok {
				continue
			}
			switch {
			case commit.Runs[w.tag]:
				if len(tagged) == 0 {
					firstTagged = commit
				}
				tagged = append(tagged, ref)
			case len(commit.Runs) == 0:
				onlyUntagged = commit
				untagged++
			}
		}
		var matchedCommit remoteCommit
		switch {
		case len(tagged) != 0:
			w.matchedRef, w.correlation, matchedCommit = tagged[0], correlationTrailer, firstTagged
		case w.inferable && len(changed) == 1 && untagged == 1:
			w.matchedRef, w.correlation, matchedCommit = changed[0], correlationInferredSingle, onlyUntagged
		default:
			return nil, nil
		}
		w.matchedSHA = refs[w.matchedRef]
		if first {
			w.initialSHA = w.matchedSHA
		}
		return w.event(watchFirstPush, matchedCommit), nil
	}
	// If we previously correlated only by single-branch inference, keep checking
	// other changed refs so a later push carrying the exact Agentctl-Run trailer
	// upgrades correlation instead of staying stuck on an unrelated untagged ref.
	if w.correlation == correlationInferredSingle && w.tag != "" {
		var changed []string
		for ref, sha := range refs {
			if ref != w.matchedRef && w.baseline[ref] != sha {
				changed = append(changed, ref)
			}
		}
		sort.Strings(changed)
		for _, ref := range changed {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			commit, inspected := w.commit(ctx, ref, refs[ref])
			if inspected && commit.Runs[w.tag] {
				w.matchedRef, w.matchedSHA = ref, refs[ref]
				w.correlation = correlationTrailer
				return w.event(watchFirstPush, commit), nil
			}
		}
	}
	sha, ok := refs[w.matchedRef]
	if !ok || sha == w.matchedSHA {
		return nil, nil
	}
	commit, inspected := w.commit(ctx, w.matchedRef, sha)
	if !inspected {
		return nil, nil
	}
	if w.correlation == correlationInferredSingle && w.tag != "" && commit.Runs[w.tag] {
		w.correlation = correlationTrailer
	}
	w.matchedSHA = sha
	return w.event(watchCommitUpdate, commit), nil
}

func (w *remoteWatcher) commit(ctx context.Context, ref, sha string) (remoteCommit, bool) {
	if commit, ok := w.commits[sha]; ok {
		return commit, true
	}
	commit, err := w.inspect(ctx, w.cwd, ref, sha)
	// A tip that moved between ls-remote and fetch (the by-ref fallback) is
	// not this SHA: its trailers would be reported under the listed commit.
	// The next poll lists the new tip and reads it under its own SHA.
	if err != nil || commit.SHA != sha {
		w.unread++
		return remoteCommit{}, false
	}
	if len(w.commits) > 4*maxWatchRefs {
		w.commits = map[string]remoteCommit{}
	}
	w.commits[sha] = commit
	return commit, true
}

// event names the watch state of a matched tip. A status trailer only counts
// when the tip carries this run's tag, or carries no run tag on a branch the
// watch inferred.
func (w *remoteWatcher) event(state string, commit remoteCommit) *remoteWatchEvent {
	status := ""
	if commit.Run == w.tag || commit.Run == "" {
		status = commit.Status
	}
	switch status {
	case "done":
		state = watchDone
	case "blocked":
		state = watchBlocked
	}
	return &remoteWatchEvent{WatchState: state, Branch: strings.TrimPrefix(w.matchedRef, "refs/heads/"), CommitSHA: w.matchedSHA, CommitSubject: commit.Subject, AgentctlStatus: status, ObservedAt: time.Now().UTC()}
}

// watchRemote polls until the event --until asks for, or a stall timeout.
// first-push stops at the first matched push; update stops at the first tip
// that differs from the one present when the watch started; done stops at an
// Agentctl-Status of done or blocked.
func (w *remoteWatcher) watchRemote(ctx context.Context, opts remoteWatchOptions, result *remoteWatchResult) error {
	deadline := time.Now().Add(opts.firstPushTimeout)
	reason := "no_first_push"
	for time.Now().Before(deadline) {
		pollCtx, cancel := context.WithDeadline(ctx, deadline)
		event, err := w.poll(pollCtx)
		cancel()
		result.Polls++
		result.RemoteErrors += w.unread
		w.unread = 0
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := time.Now()
		if !now.Before(deadline) {
			break
		}
		if err != nil {
			result.RemoteErrors++
		}
		if event != nil {
			deadline = now.Add(opts.stallTimeout)
			reason = "no_progress"
			result.Correlation = w.correlation
			if len(result.Events) == maxWatchEvents {
				result.Events = append(result.Events[:0], result.Events[1:]...)
			}
			result.Events = append(result.Events, *event)
			result.WatchState, result.Branch, result.Ref, result.CommitSHA, result.CommitSubject, result.AgentctlStatus = event.WatchState, event.Branch, w.matchedRef, event.CommitSHA, event.CommitSubject, event.AgentctlStatus
			terminal := event.WatchState == watchDone || event.WatchState == watchBlocked
			switch opts.until {
			case "first-push":
				return nil
			case "update":
				if event.CommitSHA != w.initialSHA {
					return nil
				}
			default:
				if terminal {
					return nil
				}
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		timer := time.NewTimer(min(opts.pollInterval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	result.WatchState, result.StallReason = watchStallTimeout, reason
	return nil
}

func parseRemoteWatchArgs(args []string) (remoteWatchOptions, *output.Error) {
	opts := remoteWatchOptions{pollInterval: 30 * time.Second, firstPushTimeout: 10 * time.Minute, stallTimeout: 20 * time.Minute, until: "done"}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if flag == "--watch-remote" {
			continue
		}
		if i+1 >= len(args) {
			return opts, missingFlagValue("await", flag)
		}
		i++
		value := args[i]
		var target *time.Duration
		switch flag {
		case "--cwd":
			if value == "" {
				return opts, output.NewError(output.CodeUsage, "--cwd requires a nonempty checkout path", false)
			}
			opts.cwd = value
			continue
		case "--poll-interval":
			target = &opts.pollInterval
		case "--first-push-timeout":
			target = &opts.firstPushTimeout
		case "--stall-timeout":
			target = &opts.stallTimeout
		case "--until":
			switch value {
			case "first-push", "done", "update":
				opts.until = value
			default:
				return opts, output.NewError(output.CodeUsage, "--until must be first-push, done or update", false)
			}
			continue
		default:
			return opts, output.NewError(output.CodeUsage, "--watch-remote takes only --cwd, --poll-interval, --first-push-timeout, --stall-timeout and --until", false).WithDetail("flag", flag)
		}
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return opts, output.NewError(output.CodeUsage, flag+" must be a positive Go duration", false).WithDetail("flag", flag)
		}
		*target = duration
	}
	return opts, nil
}

// remoteWatchFlag reports whether await args ask for --watch-remote.
func remoteWatchFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--watch-remote" {
			return true
		}
	}
	return false
}

// awaitWatchRemote waits for a claude-cloud or antigravity-cloud submission
// receipt, then watches the session's claude/... or antigravity/... pushes read-only from a matching checkout.
func (a *app) awaitWatchRemote(ctx context.Context, renderer output.Renderer, c common, id ids.ExecutionID, args []string) int {
	opts, problem := parseRemoteWatchArgs(args)
	if problem != nil {
		return a.fail(renderer, problem)
	}
	if execution, ok := a.cursorCloudExecution(ctx, c, id); ok {
		return a.awaitWatchCursorCloud(ctx, renderer, c, execution, opts)
	}
	execution, problem := a.awaitCloudReceipt(ctx, c, id)
	if problem != nil {
		return a.fail(renderer, problem)
	}
	receipt := execution.CloudReceipt
	watch := model.CloudWatch{BaselineStatus: model.CloudWatchBaselineUnavailable}
	if receipt.Watch != nil {
		watch = cloneCloudWatch(*receipt.Watch)
	}
	tag := firstNonEmptyString(watch.RunTag, receipt.RunTag)
	result := remoteWatchResult{ExecutionID: execution.ID.String(), Until: opts.until, Repo: firstNonEmptyString(watch.Repo, receipt.Repo), RunTag: tag, SessionID: receipt.SessionID, SessionURL: receipt.SessionURL, BaselineStatus: watch.BaselineStatus, Events: []remoteWatchEvent{}}
	cwd := opts.cwd
	if cwd == "" && execution.CWD != nil {
		cwd = *execution.CWD
	}
	cwd, problem = remoteWatchCheckout(cwd, result.Repo)
	if problem != nil {
		return a.fail(renderer, problem.WithDetail("execution_id", id.String()).WithDetail("repo", result.Repo))
	}
	watcher := &remoteWatcher{cwd: cwd, tag: tag, baseline: watch.BaselineRefs, inferable: watch.BaselineStatus == model.CloudWatchBaselineCaptured,
		inspect: inspectRemoteCommit, list: func(ctx context.Context, cwd string) (map[string]string, error) {
			return lsRemoteCloudRefs(ctx, cwd, cloudBranchPrefix(execution.Adapter))
		}, commits: map[string]remoteCommit{}}
	if watcher.baseline == nil {
		watcher.baseline = map[string]string{}
	}
	started := time.Now()
	err := watcher.watchRemote(ctx, opts, &result)
	result.ElapsedSeconds = int64(time.Since(started).Seconds())
	if err != nil {
		return a.fail(renderer, output.Wrap(output.CodeExecutionCancelled, "remote watch cancelled", false, err).WithDetail("execution_id", id.String()))
	}
	actions := remoteWatchActions(execution, result, opts.cwd, c.journalPath)
	if result.WatchState == watchStallTimeout {
		message := "the cloud session pushed nothing within --first-push-timeout"
		if result.StallReason == "no_progress" {
			message = "the cloud session pushed no new commit within --stall-timeout"
		}
		failure := output.NewError(output.CodeTimeout, message, true).WithDetail("execution_id", id.String()).WithDetail("diagnostic_code", "cloud_watch_stall_timeout").WithDetail("watch", result).WithActions(actions...)
		return a.fail(renderer, failure)
	}
	fields := []output.Field{{Name: "watch_state", Value: result.WatchState}, {Name: "branch", Value: result.Branch}, {Name: "commit_sha", Value: result.CommitSHA}, {Name: "correlation", Value: result.Correlation}}
	if result.CommitSubject != "" {
		fields = append(fields, output.Field{Name: "commit_subject", Value: result.CommitSubject})
	}
	if err := renderer.Success(output.Success{Result: result, NextActions: actions, Lines: []output.Line{{Lead: execution.ID.String(), Fields: fields}}}); err != nil {
		return a.fail(renderer, output.Wrap(output.CodeInternal, "write remote watch", false, err))
	}
	if result.WatchState == watchDone || result.WatchState == watchBlocked {
		if problem := a.acknowledgeRecoveredExecution(ctx, c, execution, execution.ID, store.AcknowledgementAwait); problem != nil {
			_, _ = fmt.Fprintln(a.stderr, "agentctl: terminal state delivered but acknowledgement failed:", problem)
		}
	}
	return 0
}

// cursorCloudExecution reports a cursor-cloud execution, which is watched
// through the Cloud Agents API rather than Git pushes.
func (a *app) cursorCloudExecution(ctx context.Context, c common, id ids.ExecutionID) (model.Execution, bool) {
	journal, problem := a.openReadContext(ctx, c)
	if problem != nil {
		return model.Execution{}, false
	}
	defer journal.Close()
	execution, err := journal.GetExecution(ctx, id)
	return execution, err == nil && execution.Adapter == "cursor-cloud"
}

// awaitCloudReceipt reads the execution until its launch has a receipt. A
// claude-cloud launch settles within its PTY handshake bound.
func (a *app) awaitCloudReceipt(ctx context.Context, c common, id ids.ExecutionID) (model.Execution, *output.Error) {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		journal, problem := a.openReadContext(ctx, c)
		if problem != nil {
			return model.Execution{}, problem
		}
		execution, err := journal.GetExecution(ctx, id)
		_ = journal.Close()
		if err != nil {
			return model.Execution{}, mapStoreError("read awaited execution", err)
		}
		if !asyncCloudSession(execution.Adapter) || execution.RemoteForwarded() {
			return execution, output.NewError(output.CodeCapabilityUnavailable, "--watch-remote watches a local claude-cloud or antigravity-cloud session's Git pushes or a cursor-cloud agent's run", false).WithDetail("execution_id", id.String()).WithDetail("adapter", execution.Adapter).WithDetail("diagnostic_code", "watch_remote_unavailable")
		}
		switch execution.State {
		case model.StateCompleted:
			if execution.CloudReceipt == nil {
				return execution, outcomeError(output.CodeExecutionUnknown, "cloud session has no recorded receipt to watch", execution)
			}
			return execution, nil
		case model.StateFailed:
			return execution, outcomeError(output.CodeExecutionFailed, "cloud session launch failed", execution)
		case model.StateCancelled:
			return execution, outcomeError(output.CodeExecutionCancelled, "cloud session launch was cancelled", execution)
		case model.StateOrphaned:
			return execution, outcomeError(output.CodeExecutionUnknown, "cloud session launch is orphaned", execution)
		}
		if time.Now().After(deadline) {
			return execution, outcomeError(output.CodeTimeout, "cloud session launch has not produced a receipt", execution)
		}
		select {
		case <-ctx.Done():
			return execution, output.Wrap(output.CodeExecutionCancelled, "await cancelled", false, ctx.Err()).WithDetail("execution_id", id.String())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Resolve relative paths once: Git runs with both command.Dir and -C set.
func remoteWatchCheckout(cwd, repo string) (string, *output.Error) {
	path, err := filepath.Abs(cwd)
	if info, statErr := os.Stat(path); cwd == "" || err != nil || statErr != nil || !info.IsDir() {
		return "", output.NewError(output.CodeInvalidState, "watch directory is missing or inaccessible; use --cwd <path-to-checkout-of-repo>", false).WithDetail("diagnostic_code", "watch_remote_cwd_missing")
	}
	if _, problem := resolveClaudeCloudCheckout(path, repo); problem != nil {
		return "", output.NewError(output.CodeUsage, "watch directory must have a GitHub origin matching the session repository; use --cwd <path-to-checkout-of-repo>", false).WithDetail("diagnostic_code", "watch_remote_repo_mismatch")
	}
	return path, nil
}

func remoteWatchActions(execution model.Execution, result remoteWatchResult, cwd, journal string) []output.NextAction {
	id := execution.ID.String()
	follow := output.NextAction{Label: "Send the cloud session a follow-up turn", Argv: []string{"agentctl", "continue", id, "--request-key", "<key>", "--prompt-file", "<path>"}, Mutates: true, SideEffectClass: output.ExternalSideEffect, Preconditions: []string{"choose a new request key for this turn"}}
	rewatch := output.NextAction{Label: "Keep watching until the session reports done or blocked", Argv: []string{"agentctl", "await", id, "--watch-remote", "--until", "done"}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}
	if cwd != "" {
		rewatch.Argv = append(rewatch.Argv, "--cwd", cwd)
	}
	if execution.Adapter == "antigravity-cloud" {
		// No follow-up or teleport route exists.
		status := output.NextAction{Label: "Inspect the session receipt", Argv: []string{"agentctl", "status", id}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}
		if journal != "" {
			scope := []string{"--journal", absoluteJournalPath(journal)}
			status.Argv = append(status.Argv, scope...)
			rewatch.Argv = append(rewatch.Argv, scope...)
		}
		switch result.WatchState {
		case watchDone, watchBlocked:
			return []output.NextAction{status}
		case watchStallTimeout:
			return []output.NextAction{status, rewatch}
		}
		return []output.NextAction{rewatch}
	}
	switch result.WatchState {
	case watchDone, watchBlocked:
		actions := []output.NextAction{}
		if result.WatchState == watchBlocked {
			actions = append(actions, follow)
		}
		if execution.Delegation != nil && execution.Delegation.NativePlan != nil && result.SessionID != "" {
			if recipe := execution.Delegation.NativePlan.Recipe(); len(recipe) > 0 {
				actions = append(actions, output.NextAction{Label: "Teleport the session's branch into the local checkout", Argv: []string{recipe[0], "--teleport", result.SessionID}, Mutates: true, SideEffectClass: output.LocalOperationalWrite, Preconditions: []string{"clean local checkout", "interactive terminal"}})
			}
		}
		if result.WatchState == watchDone {
			actions = append(actions, follow)
		}
		return actions
	case watchStallTimeout:
		return []output.NextAction{follow, {Label: "Inspect the session receipt", Argv: []string{"agentctl", "status", id}, SideEffectClass: output.ReadOnly, Preconditions: []string{}}, rewatch}
	default:
		return []output.NextAction{rewatch, follow}
	}
}
