// Package updatecheck performs a bounded, fail-open check for newer agentctl
// releases. Its cache is deliberately separate from the execution journal so
// update discovery cannot interfere with execution ownership or recovery.
package updatecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultEndpoint       = "https://api.github.com/repos/Git-on-my-level/agentctl/releases/latest"
	defaultReleasePageURL = "https://github.com/Git-on-my-level/agentctl/releases/latest"
	stateSchema           = 1
	maxResponseSize       = 64 << 10
	retryInterval         = time.Hour
	staleLockAge          = 2 * time.Minute
)

type Notice struct {
	CurrentVersion string
	LatestVersion  string
	ReleaseURL     string
}

type Options struct {
	CurrentVersion string
	StatePath      string
	Endpoint       string
	ReleasePageURL string
	Force          bool
	DiscoveryOnly  bool
	Now            func() time.Time
	Client         *http.Client
	Getenv         func(string) string
}

// PendingApply is a durable, pinned install request. WaitingOn contains process
// identities (pid:N), not execution ids: the guard also covers remote dispatches.
type PendingApply struct {
	Version   string   `json:"version"`
	Explicit  bool     `json:"explicit"`
	WaitingOn []string `json:"waiting_on"`
	// AwaitOwnersEpoch is the installed epoch this candidate was found unable to
	// share a journal with, so a retry from it can skip downloading it again.
	AwaitOwnersEpoch int `json:"await_owners_epoch,omitempty"`
}

type cacheState struct {
	Pending           *PendingApply `json:"pending,omitempty"`
	LastErrorRollback string        `json:"last_error_rollback,omitempty"`
	LastErrorStage    string        `json:"last_error_stage,omitempty"`
	LastErrorExitCode int           `json:"last_error_exit_code,omitempty"`
	SchemaVersion     int           `json:"schema_version"`
	LastAttemptAt     time.Time     `json:"last_attempt_at,omitempty"`
	CheckedOn         string        `json:"checked_on,omitempty"`
	LatestVersion     string        `json:"latest_version,omitempty"`
	ReleaseURL        string        `json:"release_url,omitempty"`
	NotifiedOn        string        `json:"notified_on,omitempty"`
	InstalledVersion  string        `json:"installed_version,omitempty"`
	InstalledAt       time.Time     `json:"installed_at,omitzero"`
	LastErrorCode     string        `json:"last_error_code,omitempty"`
	LastErrorAt       time.Time     `json:"last_error_at,omitempty"`
}

type releaseDocument struct {
	TagName string `json:"tag_name"`
}

type checkError struct {
	code  string
	cause error
}

var errUpdateCheckBusy = errors.New("update check is already in progress")

func (e *checkError) Error() string { return e.cause.Error() }
func (e *checkError) Unwrap() error { return e.cause }

func classifyCheckError(code string, err error) error {
	if err == nil {
		return nil
	}
	return &checkError{code: code, cause: err}
}

// Check returns at most one notice per UTC day. Operational failures are
// returned for tests and diagnostics, but callers should fail open.
func Check(ctx context.Context, options Options) (*Notice, error) {
	current, ok := parseVersion(options.CurrentVersion)
	if !ok || strings.TrimSpace(options.StatePath) == "" || updateCheckDisabled(options.Getenv) {
		return nil, nil
	}
	if err := ensurePrivateRoot(filepath.Dir(options.StatePath)); err != nil {
		return nil, classifyCheckError("state_access_failed", err)
	}
	now := time.Now().UTC()
	if options.Now != nil {
		now = options.Now().UTC()
	}
	today := now.Format("2006-01-02")
	state, stateErr := readState(options.StatePath)
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return nil, classifyCheckError("state_read_failed", stateErr)
	}
	if state.CheckedOn == today && !options.Force {
		notice, err := cachedNotice(options.StatePath, state, current, today, options.DiscoveryOnly)
		return notice, classifyCheckError("state_write_failed", err)
	}
	if !options.Force && !state.LastAttemptAt.IsZero() && now.Sub(state.LastAttemptAt) < retryInterval {
		notice, err := cachedNotice(options.StatePath, state, current, today, options.DiscoveryOnly)
		return notice, classifyCheckError("state_write_failed", err)
	}

	release, acquired, err := acquireLock(options.StatePath+".lock", now)
	if err != nil {
		return nil, classifyCheckError("state_lock_failed", err)
	}
	if !acquired {
		if options.Force {
			return nil, classifyCheckError("state_lock_failed", errUpdateCheckBusy)
		}
		return nil, nil
	}
	defer release()

	// Another process may have completed the daily check before this process
	// acquired the lock.
	state, stateErr = readState(options.StatePath)
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return nil, classifyCheckError("state_read_failed", stateErr)
	}
	if state.CheckedOn == today && !options.Force {
		notice, err := cachedNoticeLocked(options.StatePath, state, current, today, options.DiscoveryOnly)
		return notice, classifyCheckError("state_write_failed", err)
	}
	if !options.Force && !state.LastAttemptAt.IsZero() && now.Sub(state.LastAttemptAt) < retryInterval {
		notice, err := cachedNoticeLocked(options.StatePath, state, current, today, options.DiscoveryOnly)
		return notice, classifyCheckError("state_write_failed", err)
	}

	state.SchemaVersion = stateSchema
	state.LastAttemptAt = now
	latest, fetchErr := fetchLatest(ctx, options)
	if fetchErr != nil {
		writeErr := writeState(options.StatePath, state)
		notice, noticeErr := cachedNoticeLocked(options.StatePath, state, current, today, options.DiscoveryOnly)
		return notice, classifyCheckError("release_check_failed", errors.Join(fetchErr, writeErr, noticeErr))
	}
	state.CheckedOn = today
	state.LatestVersion = latest
	state.ReleaseURL = releaseURL(latest)
	if parsedLatest, valid := parseVersion(latest); valid && parsedLatest.greaterThan(current) {
		if !options.DiscoveryOnly {
			if state.NotifiedOn == today && !options.Force {
				return nil, classifyCheckError("state_write_failed", writeState(options.StatePath, state))
			}
			state.NotifiedOn = today
		}
		notice := &Notice{CurrentVersion: options.CurrentVersion, LatestVersion: latest, ReleaseURL: state.ReleaseURL}
		return notice, classifyCheckError("state_write_failed", writeState(options.StatePath, state))
	}
	state.NotifiedOn = ""
	return nil, classifyCheckError("state_write_failed", writeState(options.StatePath, state))
}

// A cached fast-path snapshot may precede a concurrent apply. Before updating
// notification bookkeeping, acquire discovery's lock and read the latest state.
func cachedNotice(path string, snapshot cacheState, current semanticVersion, today string, discoveryOnly bool) (*Notice, error) {
	if discoveryOnly {
		return cachedNoticeLocked(path, snapshot, current, today, true)
	}
	release, acquired, err := acquireLock(path+".lock", time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if !acquired {
		// Another invocation owns notification/bookkeeping.
		return nil, nil
	}
	defer release()
	state, err := readState(path)
	if err != nil {
		return nil, err
	}
	return cachedNoticeLocked(path, state, current, today, false)
}

// Caller holds .lock whenever discoveryOnly is false.
func cachedNoticeLocked(path string, state cacheState, current semanticVersion, today string, discoveryOnly bool) (*Notice, error) {
	latest, valid := parseVersion(state.LatestVersion)
	if !valid || !latest.greaterThan(current) || (!discoveryOnly && state.NotifiedOn == today) {
		return nil, nil
	}
	if discoveryOnly {
		return &Notice{CurrentVersion: current.String(), LatestVersion: state.LatestVersion, ReleaseURL: state.ReleaseURL}, nil
	}
	state.NotifiedOn = today
	return &Notice{CurrentVersion: current.String(), LatestVersion: state.LatestVersion, ReleaseURL: state.ReleaseURL}, writeState(path, state)
}

func fetchLatest(ctx context.Context, options Options) (string, error) {
	endpoint := options.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	client := options.Client
	if client == nil {
		client = &http.Client{Timeout: time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "agentctl/"+options.CurrentVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		apiErr := &releaseHTTPError{status: resp.StatusCode}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			pageURL := options.ReleasePageURL
			if pageURL == "" && options.Endpoint == "" {
				pageURL = defaultReleasePageURL
			}
			if pageURL != "" {
				latest, fallbackErr := fetchLatestFromReleasePage(ctx, client, pageURL)
				if fallbackErr == nil {
					return latest, nil
				}
				return "", errors.Join(apiErr, fallbackErr)
			}
		}
		return "", apiErr
	}
	var document releaseDocument
	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	if err := decoder.Decode(&document); err != nil {
		return "", err
	}
	version, valid := canonicalReleaseVersion(document.TagName)
	if !valid {
		return "", errors.New("release check returned an invalid version")
	}
	return version, nil
}

type releaseHTTPError struct{ status int }

func (e *releaseHTTPError) Error() string {
	return fmt.Sprintf("release check returned HTTP %d", e.status)
}

// GitHub's public latest-release redirect is usable when its API quota is
// exhausted. Accept only a version tag on the same origin and repository path.
func fetchLatestFromReleasePage(ctx context.Context, client *http.Client, page string) (string, error) {
	start, err := url.Parse(page)
	if err != nil || (start.Scheme != "https" && start.Scheme != "http") || start.Host == "" || !strings.HasSuffix(start.Path, "/releases/latest") {
		return "", errors.New("invalid release page URL")
	}
	pageClient := *client
	if client.Timeout == time.Second {
		pageClient.Timeout = 5 * time.Second
	}
	priorRedirect := pageClient.CheckRedirect
	pageClient.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) > 5 || request.URL.Scheme != start.Scheme || request.URL.Host != start.Host {
			return errors.New("release redirect left its origin")
		}
		if priorRedirect != nil {
			return priorRedirect(request, via)
		}
		return nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, page, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "agentctl-updater")
	response, err := pageClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", &releaseHTTPError{status: response.StatusCode}
	}
	final := response.Request.URL
	tagPrefix := strings.TrimSuffix(start.Path, "/latest") + "/tag/"
	if final.Scheme != start.Scheme || final.Host != start.Host || !strings.HasPrefix(final.Path, tagPrefix) || final.RawQuery != "" {
		return "", errors.New("release redirect did not resolve to a version tag")
	}
	tag := strings.TrimPrefix(final.Path, tagPrefix)
	version, valid := canonicalReleaseVersion(tag)
	if !valid {
		return "", errors.New("release redirect did not resolve to a version tag")
	}
	return version, nil
}

func updateCheckDisabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch strings.ToLower(strings.TrimSpace(getenv("AGENTCTL_UPDATE_CHECK"))) {
	case "off", "0", "false", "disabled":
		return true
	default:
		return false
	}
}

func readState(path string) (cacheState, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return cacheState{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return cacheState{}, errors.New("update cache is not a private regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return cacheState{}, err
	}
	defer file.Close()
	var state cacheState
	if err := json.NewDecoder(io.LimitReader(file, 16<<10)).Decode(&state); err != nil {
		return cacheState{}, err
	}
	if state.SchemaVersion != stateSchema {
		return cacheState{}, errors.New("unsupported update cache schema")
	}
	return state, nil
}

// writeState commits a snapshot. Production callers hold path+".lock" and
// read that snapshot under the lock before modifying it; tests may seed fixtures.
func writeState(path string, state cacheState) error {
	root := filepath.Dir(path)
	if err := ensurePrivateRoot(root); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(root, ".update-check.*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if err := json.NewEncoder(temporary).Encode(state); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("update cache destination must be a regular non-symlink file")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return os.Rename(temporaryPath, path)
}

func acquireLock(path string, now time.Time) (func(), bool, error) {
	root := filepath.Dir(path)
	if err := ensurePrivateRoot(root); err != nil {
		return func() {}, false, err
	}
	for range 4 {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(file, os.Getpid())
			owned, statErr := file.Stat()
			_ = file.Close()
			return func() {
				if statErr == nil {
					if current, err := os.Lstat(path); err == nil && !os.SameFile(owned, current) {
						return
					}
				}
				_ = os.Remove(path)
			}, true, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return func() {}, false, err
		}
		info, statErr := os.Lstat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= staleLockAge {
			return func() {}, false, nil
		}
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return func() {}, false, removeErr
		}
	}
	return func() {}, false, nil
}

func ensurePrivateRoot(path string) error {
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return err
	}
	volume := filepath.VolumeName(absolute)
	anchor := volume + string(os.PathSeparator)
	relative, err := filepath.Rel(anchor, absolute)
	if err != nil {
		return err
	}
	current := anchor
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("update cache path contains a symlink")
		}
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
		return errors.New("update cache directory is not a private regular directory")
	}
	return nil
}

func releaseURL(version string) string {
	return "https://github.com/Git-on-my-level/agentctl/releases/tag/" + version
}

type semanticVersion [3]uint64

func parseVersion(value string) (semanticVersion, bool) {
	value = strings.TrimPrefix(strings.TrimSpace(value), "v")
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return semanticVersion{}, false
	}
	var parsed semanticVersion
	for index, part := range parts {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return semanticVersion{}, false
		}
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return semanticVersion{}, false
		}
		parsed[index] = number
	}
	return parsed, true
}

// Only canonical shipped tags may be used to construct release URLs or paths.
// Formatting numeric components also breaks the data flow from remote text.
func canonicalReleaseVersion(raw string) (string, bool) {
	version, valid := parseVersion(raw)
	if !valid {
		return "", false
	}
	canonical := fmt.Sprintf("v%d.%d.%d", version[0], version[1], version[2])
	return canonical, canonical == raw
}

// DevBuildVersion reports an installed version that is not a canonical vX.Y.Z
// release tag. Git-describe builds such as v0.14.0-1-g073be4b match. Those
// builds skip the release check, so status must not present a cached latest.
func DevBuildVersion(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	_, ok := canonicalReleaseVersion(value)
	return !ok
}

func (version semanticVersion) greaterThan(other semanticVersion) bool {
	for index := range version {
		if version[index] != other[index] {
			return version[index] > other[index]
		}
	}
	return false
}

func (version semanticVersion) String() string {
	return fmt.Sprintf("v%d.%d.%d", version[0], version[1], version[2])
}
