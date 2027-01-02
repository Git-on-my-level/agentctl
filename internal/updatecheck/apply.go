package updatecheck

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	defaultReleaseBase = "https://github.com/Git-on-my-level/agentctl/releases/download"
	maxChecksumBytes   = 1 << 20
	maxArchiveBytes    = 128 << 20
	maxExtractedBytes  = 256 << 20
)

type ApplyOptions struct {
	Check          Options
	Executable     string
	ReleaseBaseURL string
	Client         *http.Client
	// LiveOwners reports other execution owners. Replacing the executable does
	// not disturb them; sharing the journal with a release they cannot read can
	// (#110). The guard applies unless the candidate reports JournalCompatEpoch.
	LiveOwners    func() (int, error)
	OwnerIDs      func() ([]string, error)
	Explicit      bool
	resumePending bool
	resumeMode    Mode
	// AllowLiveOwners installs even when LiveOwners reports owners (`agentctl update now --allow-live-owners`).
	AllowLiveOwners bool
	// JournalCompatEpoch is this release's store.CompatEpoch. Zero always guards.
	JournalCompatEpoch int
	// VerifySignature overrides release binary signature verification for tests.
	// When nil, Darwin verifies Developer ID identity; Linux is a no-op.
	VerifySignature func(ctx context.Context, installedPath, candidatePath string) error
}

type ApplyResult struct {
	CurrentVersion   string `json:"current_version"`
	InstalledVersion string `json:"installed_version,omitempty"`
	Updated          bool   `json:"updated"`
}

type ApplyError struct {
	Code      string
	Stage     string
	ExitCode  int
	Retryable bool
	SafeCause string
	Cause     error
}

func (e *ApplyError) Error() string { return e.Cause.Error() }
func (e *ApplyError) Unwrap() error { return e.Cause }

// Apply checks once and installs a verified release only over an installation
// owned by the packaged agentctl installer.
func Apply(ctx context.Context, options ApplyOptions) (ApplyResult, error) {
	result := ApplyResult{CurrentVersion: options.Check.CurrentVersion}
	if _, valid := parseVersion(options.Check.CurrentVersion); !valid || options.Check.StatePath == "" {
		return result, nil
	}
	// Serialize the entire transaction, including intent and installer execution.
	release, acquired, lockErr := acquireLock(options.Check.StatePath+".apply-lock", time.Now().UTC())
	if lockErr != nil {
		return result, recordApplyError(options.Check.StatePath, "state_lock_failed", lockErr)
	}
	if !acquired {
		return result, recordApplyError(options.Check.StatePath, "state_lock_failed", errUpdateCheckBusy)
	}
	defer release()
	var pending *PendingApply
	if options.resumePending {
		state, err := readState(options.Check.StatePath)
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		if err != nil {
			return result, err
		}
		pending = state.Pending
		if pending == nil || options.resumeMode == ModeOff || (options.resumeMode != ModeAuto && !pending.Explicit) {
			return result, nil
		}
	}

	if _, valid := parseVersion(options.Check.CurrentVersion); valid && options.Check.StatePath != "" {
		executable := options.Executable
		if executable == "" {
			executable, _ = os.Executable()
		}
		if executable != "" {
			if _, ownershipErr := managedPrefix(executable); ownershipErr == nil {
				if err := ReconcileInstalledVersion(options.Check.StatePath, options.Check.CurrentVersion); err != nil {
					if errors.Is(err, errUpdateCheckBusy) {
						return result, recordApplyError(options.Check.StatePath, "state_lock_failed", err)
					}
					return result, recordApplyError(options.Check.StatePath, "state_reconcile_failed", err)
				}
				result.InstalledVersion = options.Check.CurrentVersion
			}
		}
	}
	options.Check.DiscoveryOnly = true
	var notice *Notice
	var err error
	if pending != nil {
		target, valid := parseVersion(pending.Version)
		current, currentValid := parseVersion(options.Check.CurrentVersion)
		if !valid || !currentValid {
			return result, errors.New("invalid pending update version")
		}
		if !target.greaterThan(current) {
			return result, recordInstalled(options.Check.StatePath, options.Check.CurrentVersion)
		}
		notice = &Notice{LatestVersion: pending.Version}
	} else {
		notice, err = Check(ctx, options.Check)
	}
	if err != nil {
		code := "release_check_failed"
		var checkFailure *checkError
		if errors.As(err, &checkFailure) {
			code = checkFailure.code
		}
		return result, recordApplyError(options.Check.StatePath, code, err)
	}
	if notice == nil {
		if result.InstalledVersion != "" && !updateCheckDisabled(options.Check.Getenv) {
			if err := clearCurrentUpdateFailure(options.Check.StatePath, options.Check.CurrentVersion, options.Check.Now); err != nil {
				return result, recordApplyError(options.Check.StatePath, "state_record_failed", err)
			}
		}
		return result, nil
	}
	version, valid := canonicalReleaseVersion(notice.LatestVersion)
	if !valid {
		return result, recordApplyError(options.Check.StatePath, "invalid_release_version", errors.New("release check returned a noncanonical version"))
	}
	executable := options.Executable
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return result, recordApplyError(options.Check.StatePath, "executable_unavailable", err)
		}
	}
	prefix, err := managedPrefix(executable)
	if err != nil {
		return result, recordApplyError(options.Check.StatePath, "unmanaged_install", err)
	}

	if err := recordPending(options, version); err != nil {
		return result, recordApplyError(options.Check.StatePath, "state_record_failed", err)
	}
	// Compatibility is only known from the candidate, so an epoch-aware release
	// downloads first and decides below, unless a prior attempt already decided.
	if options.JournalCompatEpoch == 0 || pendingAwaitsOwners(options.Check.StatePath, version, options.JournalCompatEpoch) {
		if err := checkLiveOwners(options); err != nil {
			return result, err
		}
	}
	client := options.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	base := strings.TrimRight(options.ReleaseBaseURL, "/")
	if base == "" {
		base = defaultReleaseBase
	}
	archiveName := fmt.Sprintf("agentctl_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	checksums, err := download(ctx, client, base+"/"+version+"/SHA256SUMS", maxChecksumBytes)
	if err != nil {
		return result, recordApplyError(options.Check.StatePath, "checksum_download_failed", err)
	}
	wantHash, err := checksumFor(checksums, archiveName)
	if err != nil {
		return result, recordApplyError(options.Check.StatePath, "checksum_missing", err)
	}
	archive, err := download(ctx, client, base+"/"+version+"/"+archiveName, maxArchiveBytes)
	if err != nil {
		return result, recordApplyError(options.Check.StatePath, "archive_download_failed", err)
	}
	digest := sha256.Sum256(archive)
	if !strings.EqualFold(hex.EncodeToString(digest[:]), wantHash) {
		return result, recordApplyError(options.Check.StatePath, "checksum_mismatch", errors.New("release archive checksum mismatch"))
	}

	root, err := os.MkdirTemp(filepath.Dir(options.Check.StatePath), ".agentctl-update.*")
	if err != nil {
		return result, recordApplyError(options.Check.StatePath, "staging_failed", err)
	}
	defer os.RemoveAll(root)
	if err := os.Chmod(root, 0o700); err != nil {
		return result, recordApplyError(options.Check.StatePath, "staging_failed", err)
	}
	if err := extractArchive(archive, root); err != nil {
		return result, recordApplyError(options.Check.StatePath, "archive_invalid", err)
	}
	packageRoot := filepath.Join(root, strings.TrimSuffix(archiveName, ".tar.gz"))
	binary := filepath.Join(packageRoot, "agentctl")
	if !regularExecutable(binary) {
		return result, recordApplyError(options.Check.StatePath, "archive_invalid", errors.New("release archive omitted executable binary"))
	}
	verifySignature := options.VerifySignature
	if verifySignature == nil {
		verifySignature = verifyReleaseSignature
	}
	if err := verifySignature(ctx, executable, binary); err != nil {
		return result, recordApplyError(options.Check.StatePath, "signature_invalid", err)
	}
	// Owners can start during the downloads, so count again under the install
	// lock and keep it until the binary is replaced. An owner starting meanwhile
	// waits in OwnerBarrier. A release that shares the journal needs neither.
	if !candidateSharesJournal(ctx, binary, options.JournalCompatEpoch) {
		if err := mutateApplyState(options.Check.StatePath, func(state *cacheState) {
			if state.Pending != nil {
				state.Pending.AwaitOwnersEpoch = options.JournalCompatEpoch
			}
		}); err != nil {
			return result, recordApplyError(options.Check.StatePath, "state_record_failed", err)
		}
		unlock, err := lockInstall(ctx, options.Check.StatePath, installLockWait)
		if err != nil {
			return result, recordApplyError(options.Check.StatePath, "install_lock_failed", err)
		}
		defer unlock()
		if err := checkLiveOwners(options); err != nil {
			return result, err
		}
	}
	// Invoke the verified candidate binary's embedded self-installer so no
	// unauthenticated shell script from the release archive is ever executed.
	command := exec.CommandContext(ctx, binary, "_install-self", "--prefix", prefix, "--name", filepath.Base(executable))
	command.Env = replaceEnvironment(os.Environ(), "AGENTCTL_UPDATE_MODE", "off")
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		return command.Process.Signal(syscall.SIGTERM)
	}
	command.WaitDelay = 5 * time.Second
	var output boundedBuffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Run(); err != nil {
		return result, recordApplyError(options.Check.StatePath, "install_failed", installerDiagnostic(err, output.String()))
	}
	result.InstalledVersion, result.Updated = version, true
	if err := recordInstalled(options.Check.StatePath, version); err != nil {
		return result, recordApplyError(options.Check.StatePath, "state_record_failed", err)
	}
	return result, nil
}

func pendingAwaitsOwners(path, version string, epoch int) bool {
	state, err := readState(path)
	return err == nil && state.Pending != nil && state.Pending.Version == version && state.Pending.AwaitOwnersEpoch == epoch
}

// candidateSharesJournal asks a verified, staged release for its compatibility
// epoch. Any failure to answer means the guard stays on.
func candidateSharesJournal(ctx context.Context, binary string, epoch int) bool {
	if epoch == 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(probeCtx, binary, "_journal-compat")
	command.Env = replaceEnvironment(os.Environ(), "AGENTCTL_UPDATE_MODE", "off")
	command.WaitDelay = time.Second
	stdout, err := command.Output()
	if err != nil {
		return false
	}
	var reply struct {
		Epoch int `json:"journal_compat_epoch"`
	}
	return json.Unmarshal(stdout, &reply) == nil && reply.Epoch == epoch
}

// checkLiveOwners defers the update while other agentctl execution owners run, unless AllowLiveOwners.
func checkLiveOwners(options ApplyOptions) error {
	if (options.LiveOwners == nil && options.OwnerIDs == nil) || options.AllowLiveOwners {
		return nil
	}
	var owners int
	var err error
	if options.OwnerIDs != nil {
		var ownerIDs []string
		ownerIDs, err = options.OwnerIDs()
		owners = len(ownerIDs)
		if err == nil {
			if writeErr := mutateApplyState(options.Check.StatePath, func(state *cacheState) {
				if state.Pending != nil {
					state.Pending.WaitingOn = ownerIDs
				}
			}); writeErr != nil {
				return recordApplyError(options.Check.StatePath, "state_record_failed", writeErr)
			}
		}
	} else {
		owners, err = options.LiveOwners()
	}
	if err != nil {
		return recordApplyError(options.Check.StatePath, "live_owners_unknown", err)
	}
	if owners > 0 {
		return recordApplyError(options.Check.StatePath, "live_owners_deferred", fmt.Errorf("%d agentctl execution owner processes are running", owners))
	}
	return nil
}

// ReconcileInstalledVersion records the running binary after a manual install.
func ReconcileInstalledVersion(path, current string) error {
	if _, valid := parseVersion(current); !valid {
		return nil
	}
	release, acquired, err := acquireLock(path+".lock", time.Now().UTC())
	if err != nil {
		return err
	}
	if !acquired {
		return errUpdateCheckBusy
	}
	defer release()
	state, err := readState(path)
	if errors.Is(err, os.ErrNotExist) {
		state = cacheState{SchemaVersion: stateSchema}
	} else if err != nil {
		return err
	}
	if state.InstalledVersion == current {
		return nil
	}
	state.InstalledVersion = current
	state.InstalledAt = time.Time{}
	clearUpdateFailure(&state)
	return writeState(path, state)
}

func clearCurrentUpdateFailure(path, current string, clock func() time.Time) error {
	if _, valid := parseVersion(current); path == "" || !valid {
		return nil
	}
	now := time.Now().UTC()
	if clock != nil {
		now = clock().UTC()
	}
	release, acquired, err := acquireLock(path+".lock", now)
	if err != nil {
		return err
	}
	if !acquired {
		return nil // another updater owns the optional error cleanup
	}
	defer release()
	state, err := readState(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	latest, latestValid := parseVersion(state.LatestVersion)
	observed, currentValid := parseVersion(current)
	if state.LastErrorCode == "" || !latestValid || !currentValid || state.CheckedOn != now.Format("2006-01-02") || latest.greaterThan(observed) {
		return nil
	}
	clearUpdateFailure(&state)
	return writeState(path, state)
}

func clearUpdateFailure(state *cacheState) {
	state.LastErrorCode, state.LastErrorAt = "", time.Time{}
	state.LastErrorStage, state.LastErrorExitCode = "", 0
	state.LastErrorRollback = ""
}

func download(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("User-Agent", "agentctl-updater")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > limit {
		return nil, errors.New("download exceeds size limit")
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > limit {
		return nil, errors.New("download exceeds size limit")
	}
	return content, nil
}

func checksumFor(manifest []byte, name string) (string, error) {
	found := ""
	for _, line := range strings.Split(string(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		if len(fields[0]) != sha256.Size*2 {
			return "", errors.New("invalid SHA256SUMS entry")
		}
		if _, err := hex.DecodeString(fields[0]); err != nil || found != "" {
			return "", errors.New("invalid or duplicate SHA256SUMS entry")
		}
		found = strings.ToLower(fields[0])
	}
	if found == "" {
		return "", fmt.Errorf("SHA256SUMS does not contain %s", name)
	}
	return found, nil
}

func extractArchive(content []byte, destination string) error {
	gz, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	var total int64
	for count := 0; ; count++ {
		if count >= 512 {
			return errors.New("release archive contains too many entries")
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// Archive names are POSIX paths. Reject every occurrence before using a
		// tainted entry in filesystem operations; release packages never require
		// a literal double-dot filename.
		if strings.Contains(header.Name, "..") {
			return errors.New("release archive contains an unsafe path")
		}
		clean := filepath.Clean(header.Name)
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return errors.New("release archive contains an unsafe path")
		}
		target := filepath.Join(destination, clean)
		relative, err := filepath.Rel(destination, target)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return errors.New("release archive escapes the staging directory")
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if header.Size < 0 || header.Size > maxExtractedBytes-total {
				return errors.New("release archive expands beyond size limit")
			}
			total += header.Size
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(file, reader, header.Size)
			closeErr := file.Close()
			if copyErr != nil || closeErr != nil {
				return errors.Join(copyErr, closeErr)
			}
			if header.FileInfo().Mode()&0o111 != 0 {
				if err := os.Chmod(target, 0o700); err != nil {
					return err
				}
			}
		default:
			return errors.New("release archive contains a link or unsupported entry")
		}
	}
}

func managedPrefix(executable string) (string, error) {
	absolute, err := filepath.Abs(filepath.Clean(executable))
	if err != nil || absolute != executable {
		return "", errors.New("executable path is not absolute and clean")
	}
	if err := rejectSymlinkComponents(absolute); err != nil {
		return "", err
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("executable is not a regular managed file")
	}
	prefix := filepath.Dir(filepath.Dir(absolute))
	manifest := filepath.Join(prefix, "share", "agentctl", "install-manifest")
	if err := rejectSymlinkComponents(manifest); err != nil {
		return "", err
	}
	manifestInfo, err := os.Lstat(manifest)
	if err != nil || !manifestInfo.Mode().IsRegular() || manifestInfo.Mode().Perm()&0o077 != 0 || manifestInfo.Size() > 64<<10 {
		return "", errors.New("install manifest is not an owner-only regular file")
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		return "", err
	}
	wantTarget, wantHash := "target="+absolute, ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "sha256=") {
			wantHash = strings.TrimPrefix(line, "sha256=")
		}
	}
	if !linePresent(data, "manifest_version=1") || !linePresent(data, wantTarget) || len(wantHash) != sha256.Size*2 {
		return "", errors.New("install manifest does not own this executable")
	}
	content, err := os.ReadFile(absolute)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(content)
	if !strings.EqualFold(hex.EncodeToString(digest[:]), wantHash) {
		return "", errors.New("installed executable differs from its managed manifest")
	}
	return prefix, nil
}

func rejectSymlinkComponents(path string) error {
	volume := filepath.VolumeName(path)
	anchor := volume + string(os.PathSeparator)
	relative, err := filepath.Rel(anchor, path)
	if err != nil {
		return err
	}
	current := anchor
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("managed install path contains a symlink")
		}
	}
	return nil
}

func linePresent(content []byte, want string) bool {
	for _, line := range strings.Split(string(content), "\n") {
		if line == want {
			return true
		}
	}
	return false
}

func regularExecutable(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && info.Mode()&0o111 != 0
}

func replaceEnvironment(environment []string, name, value string) []string {
	prefix := name + "="
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, prefix+value)
}

func recordInstalled(path, installed string) error {
	return mutateApplyState(path, func(state *cacheState) {
		state.InstalledVersion = installed
		state.InstalledAt = time.Now().UTC()
		state.Pending = nil
		clearUpdateFailure(state)
	})
}

func recordApplyError(path, code string, cause error) error {
	retryable := retryableApplyError(code)
	stage, exitCode := code, -1
	if code == "state_lock_failed" {
		return &ApplyError{Code: code, Stage: stage, ExitCode: exitCode, Retryable: retryable, SafeCause: safeApplyCause(code, cause), Cause: cause}
	}
	var install *installerFailure
	if errors.As(cause, &install) {
		stage, exitCode = install.stage, install.exitCode
	}
	err := mutateApplyState(path, func(state *cacheState) {
		state.LastErrorCode = code
		state.LastErrorStage, state.LastErrorExitCode = stage, exitCode
		state.LastErrorRollback = ""
		if install != nil {
			state.LastErrorRollback = install.rollback
		}
		state.LastErrorAt = time.Now().UTC()
		if retryable {
			state.CheckedOn = ""
			state.LastAttemptAt = state.LastErrorAt
		} else {
			state.Pending = nil
		}
	})
	return &ApplyError{Code: code, Stage: stage, ExitCode: exitCode, Retryable: retryable, SafeCause: safeApplyCause(code, cause), Cause: errors.Join(cause, err)}
}

func safeApplyCause(code string, cause error) string {
	switch code {
	case "release_check_failed":
		var httpError *releaseHTTPError
		if errors.As(cause, &httpError) {
			return fmt.Sprintf("release lookup returned HTTP %d", httpError.status)
		}
		return "release lookup failed"
	case "state_reconcile_failed":
		return "installed version could not be reconciled"
	case "state_record_failed":
		return "installed version could not be recorded"
	case "state_access_failed":
		return "update state directory is not safely accessible"
	case "state_read_failed":
		return "update state could not be read safely"
	case "state_lock_failed":
		return "update state lock could not be acquired"
	case "invalid_release_version":
		return "release lookup returned a noncanonical version tag"
	case "state_write_failed":
		return "update state could not be written"
	case "executable_unavailable":
		return "current executable is unavailable"
	case "unmanaged_install":
		return "current executable is not a verified managed install"
	case "checksum_download_failed":
		return "release checksums could not be downloaded"
	case "checksum_missing":
		return "release archive checksum is missing or invalid"
	case "archive_download_failed":
		return "release archive could not be downloaded"
	case "checksum_mismatch":
		return "release archive checksum did not match"
	case "staging_failed":
		return "release staging could not be prepared"
	case "archive_invalid":
		return "release archive is invalid"
	case "signature_invalid":
		return "release binary signature verification failed"
	case "install_lock_failed":
		return "install lock could not be acquired"
	case "install_failed":
		return "packaged installer failed"
	case "live_owners_deferred":
		return "deferred: agentctl execution owners are running; retry when they finish"
	case "live_owners_unknown":
		return "deferred: running agentctl execution owners could not be counted"
	default:
		return "update failed"
	}
}

func retryableApplyError(code string) bool {
	switch code {
	case "release_check_failed", "state_reconcile_failed", "state_record_failed", "state_lock_failed", "state_write_failed", "checksum_download_failed", "archive_download_failed", "staging_failed", "install_lock_failed", "install_failed", "live_owners_deferred", "live_owners_unknown":
		return true
	default:
		return false
	}
}

type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(content []byte) (int, error) {
	const limit = 16 << 10
	original := len(content)
	if b.Len() < limit {
		remaining := limit - b.Len()
		if len(content) > remaining {
			content = content[:remaining]
		}
		_, _ = b.Buffer.Write(content)
	}
	return original, nil
}

// Installer output is inspected only for our fixed stage markers. No raw output
// is retained in update state or emitted in automatic notices.
type installerFailure struct {
	stage    string
	rollback string
	exitCode int
}

func (e *installerFailure) Error() string {
	return fmt.Sprintf("packaged installer stage %s exited %d", e.stage, e.exitCode)
}
func installerDiagnostic(err error, text string) error {
	d := &installerFailure{stage: "installer", exitCode: -1}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		d.exitCode = exit.ExitCode()
	}
	for _, line := range strings.Split(text, "\n") {
		switch strings.TrimSpace(line) {
		case "AGENTCTL_INSTALL_ROLLBACK=restored", "AGENTCTL_INSTALL_ROLLBACK=binary_restored_bootstrap_retained", "AGENTCTL_INSTALL_ROLLBACK=incomplete":
			d.rollback = strings.TrimPrefix(strings.TrimSpace(line), "AGENTCTL_INSTALL_ROLLBACK=")
		case "AGENTCTL_INSTALL_STAGE=validation", "AGENTCTL_INSTALL_STAGE=bootstrap_preflight", "AGENTCTL_INSTALL_STAGE=supervisor_preflight", "AGENTCTL_INSTALL_STAGE=binary_replace", "AGENTCTL_INSTALL_STAGE=manifest_write", "AGENTCTL_INSTALL_STAGE=bootstrap_apply", "AGENTCTL_INSTALL_STAGE=supervisor_apply":
			d.stage = strings.TrimPrefix(strings.TrimSpace(line), "AGENTCTL_INSTALL_STAGE=")
		}
	}
	return d
}

// State mutations share discovery's lock so a concurrent notify check cannot
// overwrite the pending request with an older snapshot.
func mutateApplyState(path string, mutate func(*cacheState)) error {
	release, acquired, err := acquireLock(path+".lock", time.Now().UTC())
	if err != nil {
		return err
	}
	if !acquired {
		return errUpdateCheckBusy
	}
	defer release()
	state, err := readState(path)
	if err != nil {
		return err
	}
	mutate(&state)
	return writeState(path, state)
}

func recordPending(options ApplyOptions, version string) error {
	return mutateApplyState(options.Check.StatePath, func(state *cacheState) {
		explicit, awaitEpoch := options.Explicit, 0
		if state.Pending != nil && state.Pending.Version == version {
			explicit = explicit || state.Pending.Explicit
			awaitEpoch = state.Pending.AwaitOwnersEpoch
		}
		state.Pending = &PendingApply{Version: version, Explicit: explicit, WaitingOn: []string{}, AwaitOwnersEpoch: awaitEpoch}
	})
}

// Resume replays only a recorded request. Notify permits explicit requests;
// off pauses them. It never discovers or authorizes a different release.
func Resume(ctx context.Context, options ApplyOptions, mode Mode) (ApplyResult, error) {
	if updateCheckDisabled(options.Check.Getenv) {
		return ApplyResult{}, nil
	}
	state, err := readState(options.Check.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return ApplyResult{}, nil
	}
	if err != nil {
		return ApplyResult{}, err
	}
	if state.Pending == nil || mode == ModeOff || (mode != ModeAuto && !state.Pending.Explicit) {
		return ApplyResult{}, nil
	}
	options.resumePending = true
	options.resumeMode = mode
	for {
		result, err := Apply(ctx, options)
		var failure *ApplyError
		if !errors.As(err, &failure) || (failure.Code != "state_lock_failed" && !errors.Is(err, errUpdateCheckBusy)) {
			return result, err
		}
		// A finishing owner's worker must not discard its last retry just because
		// another worker is still applying or deferring on a stale owner scan.
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		case <-timer.C:
		}
	}
}
