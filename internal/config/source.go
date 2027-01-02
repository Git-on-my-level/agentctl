package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Git-on-my-level/agentctl/internal/redact"
)

// Version 1 hashed the entire live file. Version 2 hashes canonical config
// with host-local policy removed; the bundle bytes retain their own digest.
const SourceSchemaVersion = 2

const defaultSourceBundle = "config-bundle.json"

var scpRemotePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._/-]+$`)

var (
	ErrSourceGit  = errors.New("agentctl config source Git operation failed")
	ErrSourceAuth = errors.New("agentctl config source Git authentication failed")
)

// SourceSpec is the reviewed, non-secret declaration for a Git-backed config.
// Git and SSH remain solely responsible for credentials and authentication.
type SourceSpec struct {
	Remote       string `json:"remote"`
	Ref          string `json:"ref"`
	BundlePath   string `json:"bundle_path"`
	CheckoutPath string `json:"checkout_path"`
}

// SourceState binds the bundle-owned live config to the exact Git revision and
// bundle bytes that last produced it. Schema 1's LiveSHA256 covers raw live file
// bytes; schema 2's covers canonical config without Journal or Bootstrap.
type SourceState struct {
	SchemaVersion int        `json:"schema_version"`
	Spec          SourceSpec `json:"source"`
	AppliedCommit string     `json:"applied_commit"`
	BundleSHA256  string     `json:"bundle_sha256"`
	LiveSHA256    string     `json:"live_config_sha256"`
	AppliedAt     time.Time  `json:"applied_at"`
}

type SourcePlan struct {
	Operation       string            `json:"operation"`
	Source          SourceSpec        `json:"source"`
	ConfigPath      string            `json:"config_path"`
	StatePath       string            `json:"state_path"`
	PlanEffects     SourceSideEffects `json:"plan_invocation_side_effects"`
	ApplyEffects    SourceSideEffects `json:"apply_invocation_side_effects"`
	RemoteValidated bool              `json:"remote_validated"`
	Safety          []string          `json:"safety"`
}

type SourceSideEffects struct {
	NetworkAccess bool `json:"network_access"`
	Mutates       bool `json:"mutates"`
}

type SourceStatus struct {
	Configured      bool       `json:"configured"`
	InSync          bool       `json:"in_sync"`
	Source          SourceSpec `json:"source,omitempty"`
	StatePath       string     `json:"state_path"`
	ConfigPath      string     `json:"config_path"`
	AppliedCommit   string     `json:"applied_commit,omitempty"`
	CheckoutCommit  string     `json:"checkout_commit,omitempty"`
	BundleSHA256    string     `json:"bundle_sha256,omitempty"`
	CheckoutSHA256  string     `json:"checkout_bundle_sha256,omitempty"`
	LiveSHA256      string     `json:"live_config_sha256,omitempty"`
	ExpectedLiveSHA string     `json:"expected_live_config_sha256,omitempty"`
	CheckoutClean   bool       `json:"checkout_clean"`
	Drift           []string   `json:"drift,omitempty"`
	LastAppliedAt   *time.Time `json:"last_applied_at,omitempty"`
}

type SourceUpdate struct {
	Changed bool         `json:"changed"`
	Status  SourceStatus `json:"status"`
}

// RestoreSource replaces only a drifted live config with the exact validated
// bundle already pinned in the managed checkout. It performs no network work
// and never advances the configured Git revision.
func RestoreSource(ctx context.Context, configPath string) (SourceUpdate, error) {
	return RestoreSourceWithGit(ctx, NativeSourceGit{}, configPath)
}

func RestoreSourceWithGit(ctx context.Context, git SourceGit, configPath string) (SourceUpdate, error) {
	if git == nil {
		return SourceUpdate{}, errors.New("nil Git runner")
	}
	cleanConfig, err := cleanSavePath(configPath)
	if err != nil {
		return SourceUpdate{}, err
	}
	lock, err := acquireSourceLock(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	defer lock.Close()
	statePath, err := SourceStatePath(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	state, err := LoadSourceState(statePath)
	if err != nil {
		return SourceUpdate{}, err
	}
	if err := verifyManagedCheckout(ctx, git, state.Spec); err != nil {
		return SourceUpdate{}, err
	}
	commitBytes, err := git.Run(ctx, state.Spec.CheckoutPath, "rev-parse", "HEAD^{commit}")
	if err != nil {
		return SourceUpdate{}, err
	}
	if strings.TrimSpace(string(commitBytes)) != state.AppliedCommit {
		return SourceUpdate{}, fmt.Errorf("%w: managed checkout revision differs from applied state", ErrConflict)
	}
	if err := secureManagedBundleMode(state.Spec); err != nil {
		return SourceUpdate{}, err
	}
	bundlePath := filepath.Join(state.Spec.CheckoutPath, filepath.FromSlash(state.Spec.BundlePath))
	bundle, provenance, err := LoadBundle(bundlePath)
	if err != nil {
		return SourceUpdate{}, err
	}
	if provenance.SHA256 != state.BundleSHA256 {
		return SourceUpdate{}, fmt.Errorf("%w: managed checkout bundle differs from applied state", ErrConflict)
	}
	materialized := MaterializeBundle(bundle)
	existing, beforeLoadErr := Load(cleanConfig)
	if beforeLoadErr == nil {
		materialized = applyHostLocalConfig(existing, materialized)
	}
	expected, err := appliedSourceConfigSHA256(ctx, git, state)
	if err != nil {
		return SourceUpdate{}, err
	}
	afterDigest, err := sourceConfigSHA256(materialized)
	if err != nil {
		return SourceUpdate{}, err
	}
	// Older source materialization omitted Anx. A verified pinned bundle can
	// repair that omission, including schema-2 state written before the fix.
	previousMaterialization := materialized
	previousMaterialization.Anx = nil
	previousDigest, err := sourceConfigSHA256(previousMaterialization)
	if err != nil {
		return SourceUpdate{}, err
	}
	if afterDigest != expected && previousDigest != expected {
		return SourceUpdate{}, fmt.Errorf("%w: restored config digest does not match applied state", ErrConflict)
	}
	before, _ := fileSHA256(cleanConfig)
	if err := Save(cleanConfig, materialized, true); err != nil {
		return SourceUpdate{}, err
	}
	after, err := fileSHA256(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	migrated := state.SchemaVersion != SourceSchemaVersion || state.LiveSHA256 != afterDigest
	if migrated {
		state.SchemaVersion, state.LiveSHA256 = SourceSchemaVersion, afterDigest
		if err := SaveSourceState(statePath, state, true); err != nil {
			return SourceUpdate{}, err
		}
	}
	status, err := SourceStatusWithGit(ctx, git, cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	return SourceUpdate{Changed: migrated || beforeLoadErr != nil || before != after, Status: status}, nil
}

// SourceGit is argv-based so no config value is ever interpreted by a shell.
type SourceGit interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

type NativeSourceGit struct{ Binary string }

func (g NativeSourceGit) Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	binary := strings.TrimSpace(g.Binary)
	if binary == "" {
		binary = "git"
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	cmd.Env = gitSourceEnvironment()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		text := strings.TrimSpace(stdout.String() + stderr.String())
		kind := ErrSourceGit
		lower := strings.ToLower(text)
		for _, marker := range []string{"permission denied", "authentication failed", "could not read username", "publickey", "access denied"} {
			if strings.Contains(lower, marker) {
				kind = ErrSourceAuth
				break
			}
		}
		return nil, fmt.Errorf("%w: git %s: %v: %s", kind, strings.Join(redactSourceGitArgs(args), " "), err, redactSourceGitText(text))
	}
	return stdout.Bytes(), nil
}

func DefaultSourceCheckout() (string, error) {
	if root := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); root != "" {
		return filepath.Join(root, "agentctl", "config-source"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "agentctl", "config-source"), nil
}

func SourceStatePath(configPath string) (string, error) {
	clean, err := cleanSavePath(configPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(clean), "config-source.json"), nil
}

func NormalizeSourceSpec(spec SourceSpec) (SourceSpec, error) {
	spec.Remote = strings.TrimSpace(spec.Remote)
	spec.Ref = strings.TrimSpace(spec.Ref)
	if spec.Ref == "" {
		spec.Ref = "main"
	}
	spec.BundlePath = strings.TrimSpace(spec.BundlePath)
	if spec.BundlePath == "" {
		spec.BundlePath = defaultSourceBundle
	}
	if spec.CheckoutPath == "" {
		checkout, err := DefaultSourceCheckout()
		if err != nil {
			return SourceSpec{}, err
		}
		spec.CheckoutPath = checkout
	}
	abs, err := filepath.Abs(filepath.Clean(spec.CheckoutPath))
	if err != nil {
		return SourceSpec{}, fmt.Errorf("resolve checkout path: %w", err)
	}
	spec.CheckoutPath = abs
	if abs == filepath.VolumeName(abs)+string(filepath.Separator) {
		return SourceSpec{}, errors.New("checkout path must not be a filesystem root")
	}
	if err := validateSourceRemote(spec.Remote); err != nil {
		return SourceSpec{}, err
	}
	if filepath.IsAbs(spec.Remote) {
		spec.Remote = filepath.Clean(spec.Remote)
	}
	if err := validateSourceRef(spec.Ref); err != nil {
		return SourceSpec{}, err
	}
	cleanBundle := filepath.ToSlash(filepath.Clean(spec.BundlePath))
	if filepath.IsAbs(spec.BundlePath) || strings.ContainsAny(spec.BundlePath, "\r\n\x00\\") || cleanBundle == "." || cleanBundle == ".." || strings.HasPrefix(cleanBundle, "../") || strings.HasPrefix(cleanBundle, ".git/") || cleanBundle == ".git" {
		return SourceSpec{}, errors.New("bundle path must be a repository-relative file outside .git")
	}
	spec.BundlePath = cleanBundle
	return spec, nil
}

func PlanSource(configPath string, spec SourceSpec, operation string) (SourcePlan, error) {
	cleanConfig, err := cleanSavePath(configPath)
	if err != nil {
		return SourcePlan{}, err
	}
	normalized, err := NormalizeSourceSpec(spec)
	if err != nil {
		return SourcePlan{}, err
	}
	statePath, err := SourceStatePath(cleanConfig)
	if err != nil {
		return SourcePlan{}, err
	}
	return SourcePlan{
		Operation: operation, Source: normalized, ConfigPath: cleanConfig, StatePath: statePath,
		PlanEffects:     SourceSideEffects{NetworkAccess: false, Mutates: false},
		ApplyEffects:    SourceSideEffects{NetworkAccess: true, Mutates: true},
		RemoteValidated: false,
		Safety:          []string{"plan validates local syntax and paths only; it does not verify remote access or bundle contents", "update is fast-forward only", "dirty managed checkouts fail closed", "live config drift fails closed", "Git and SSH own credentials"},
	}, nil
}

func InitSource(ctx context.Context, configPath string, spec SourceSpec, now time.Time) (SourceUpdate, error) {
	return InitSourceWithGit(ctx, NativeSourceGit{}, configPath, spec, now)
}

func InitSourceWithGit(ctx context.Context, git SourceGit, configPath string, spec SourceSpec, now time.Time) (SourceUpdate, error) {
	if git == nil {
		return SourceUpdate{}, errors.New("nil Git runner")
	}
	cleanConfig, err := cleanSavePath(configPath)
	if err != nil {
		return SourceUpdate{}, err
	}
	spec, err = NormalizeSourceSpec(spec)
	if err != nil {
		return SourceUpdate{}, err
	}
	lock, err := acquireSourceLock(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	defer lock.Close()
	statePath, err := SourceStatePath(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	if _, err := LoadSourceState(statePath); err == nil {
		return SourceUpdate{}, fmt.Errorf("%w: config source is already initialized", ErrConflict)
	} else if !errors.Is(err, ErrNotFound) {
		return SourceUpdate{}, err
	}
	if _, err := os.Lstat(spec.CheckoutPath); err == nil {
		return SourceUpdate{}, fmt.Errorf("%w: checkout path already exists", ErrConflict)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return SourceUpdate{}, fmt.Errorf("inspect checkout path: %w", err)
	}
	checkoutParent := filepath.Dir(spec.CheckoutPath)
	if err := ensureOwnerPath(checkoutParent); err != nil {
		return SourceUpdate{}, err
	}
	stagingPath := filepath.Join(checkoutParent, "."+filepath.Base(spec.CheckoutPath)+".tmp-"+randomSuffix())
	if err := os.Mkdir(stagingPath, 0o700); err != nil {
		return SourceUpdate{}, fmt.Errorf("create staged config source checkout: %w", err)
	}
	removeStaging := true
	defer func() {
		if removeStaging {
			_ = os.RemoveAll(stagingPath)
		}
	}()
	stagedSpec := spec
	stagedSpec.CheckoutPath = stagingPath
	if _, err := git.Run(ctx, stagingPath, "init", "--quiet"); err != nil {
		return SourceUpdate{}, err
	}
	if _, err := git.Run(ctx, stagingPath, "remote", "add", "origin", spec.Remote); err != nil {
		return SourceUpdate{}, err
	}
	commit, bundle, bundleDigest, err := fetchSource(ctx, git, stagedSpec)
	if err != nil {
		return SourceUpdate{}, err
	}
	materialized := MaterializeBundle(bundle)
	configExisted := false
	var previousConfig Config
	if existing, loadErr := Load(cleanConfig); loadErr == nil {
		configExisted = true
		previousConfig = existing
		materialized = applyHostLocalConfig(existing, materialized)
		if !configsEqual(existing, materialized) && !configCanBeEnrichedBy(existing, materialized) {
			return SourceUpdate{}, fmt.Errorf("%w: existing live config conflicts with Git bundle; initialization may add missing profiles or profile fields but never replace or remove existing values", ErrConflict)
		}
	} else if !errors.Is(loadErr, ErrNotFound) {
		return SourceUpdate{}, loadErr
	}
	if _, err := git.Run(ctx, stagingPath, "checkout", "--detach", "--force", commit); err != nil {
		return SourceUpdate{}, err
	}
	if err := secureManagedBundleMode(stagedSpec); err != nil {
		return SourceUpdate{}, err
	}
	if err := os.Rename(stagingPath, spec.CheckoutPath); err != nil {
		return SourceUpdate{}, fmt.Errorf("activate config source checkout: %w", err)
	}
	removeStaging = false
	rollbackCheckout := true
	defer func() {
		if rollbackCheckout {
			_ = os.RemoveAll(spec.CheckoutPath)
		}
	}()
	rollbackLive := false
	defer func() {
		if !rollbackLive {
			return
		}
		if configExisted {
			_ = Save(cleanConfig, previousConfig, true)
		} else {
			_ = os.Remove(cleanConfig)
		}
	}()
	if !configExisted || !configsEqual(previousConfig, materialized) {
		if err := Save(cleanConfig, materialized, configExisted); err != nil {
			return SourceUpdate{}, err
		}
		rollbackLive = true
	}
	liveDigest, err := sourceConfigSHA256(materialized)
	if err != nil {
		return SourceUpdate{}, err
	}
	state := SourceState{SchemaVersion: SourceSchemaVersion, Spec: spec, AppliedCommit: commit, BundleSHA256: bundleDigest, LiveSHA256: liveDigest, AppliedAt: now.UTC()}
	if err := SaveSourceState(statePath, state, false); err != nil {
		_ = os.Remove(statePath)
		return SourceUpdate{}, err
	}
	rollbackCheckout = false
	rollbackLive = false
	status, err := SourceStatusWithGit(ctx, git, cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	return SourceUpdate{Changed: true, Status: status}, nil
}

func UpdateSource(ctx context.Context, configPath string, now time.Time) (SourceUpdate, error) {
	return UpdateSourceWithGit(ctx, NativeSourceGit{}, configPath, now)
}

func UpdateSourceWithGit(ctx context.Context, git SourceGit, configPath string, now time.Time) (SourceUpdate, error) {
	if git == nil {
		return SourceUpdate{}, errors.New("nil Git runner")
	}
	cleanConfig, err := cleanSavePath(configPath)
	if err != nil {
		return SourceUpdate{}, err
	}
	lock, err := acquireSourceLock(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	defer lock.Close()
	statePath, err := SourceStatePath(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	state, err := LoadSourceState(statePath)
	if err != nil {
		return SourceUpdate{}, err
	}
	previousConfig, err := Load(cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	currentLive, err := sourceConfigSHA256(previousConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	expected, err := appliedSourceConfigSHA256(ctx, git, state)
	if err != nil {
		return SourceUpdate{}, err
	}
	if currentLive != expected {
		return SourceUpdate{}, fmt.Errorf("%w: live config drifted since the last source update", ErrConflict)
	}
	previousState := state
	if err := verifyManagedCheckout(ctx, git, state.Spec); err != nil {
		return SourceUpdate{}, err
	}
	commit, bundle, bundleDigest, err := fetchSource(ctx, git, state.Spec)
	if err != nil {
		return SourceUpdate{}, err
	}
	if commit != state.AppliedCommit {
		if _, err := git.Run(ctx, state.Spec.CheckoutPath, "merge-base", "--is-ancestor", state.AppliedCommit, commit); err != nil {
			return SourceUpdate{}, fmt.Errorf("%w: fetched revision is not a fast-forward of the applied commit", ErrConflict)
		}
	}
	materialized := applyHostLocalConfig(previousConfig, MaterializeBundle(bundle))
	if commit == state.AppliedCommit && bundleDigest == state.BundleSHA256 && configsEqual(previousConfig, materialized) {
		if err := secureManagedBundleMode(state.Spec); err != nil {
			return SourceUpdate{}, err
		}
		migrated := state.SchemaVersion != SourceSchemaVersion
		if migrated {
			state.SchemaVersion, state.LiveSHA256 = SourceSchemaVersion, currentLive
			if err := SaveSourceState(statePath, state, true); err != nil {
				return SourceUpdate{}, err
			}
		}
		status, err := SourceStatusWithGit(ctx, git, cleanConfig)
		if err != nil {
			return SourceUpdate{}, err
		}
		return SourceUpdate{Changed: migrated, Status: status}, nil
	}
	if _, err := git.Run(ctx, state.Spec.CheckoutPath, "checkout", "--detach", "--force", commit); err != nil {
		return SourceUpdate{}, err
	}
	if err := secureManagedBundleMode(state.Spec); err != nil {
		return SourceUpdate{}, err
	}
	rollback := func(cause error) error {
		var rollbackErrors []error
		if restoreErr := SaveSourceState(statePath, previousState, true); restoreErr != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore config source state: %w", restoreErr))
		}
		if restoreErr := Save(cleanConfig, previousConfig, true); restoreErr != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore live config: %w", restoreErr))
		}
		if _, restoreErr := git.Run(ctx, state.Spec.CheckoutPath, "checkout", "--detach", "--force", previousState.AppliedCommit); restoreErr != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore managed checkout: %w", restoreErr))
		}
		if len(rollbackErrors) != 0 {
			return errors.Join(cause, fmt.Errorf("config source rollback incomplete: %w", errors.Join(rollbackErrors...)))
		}
		return cause
	}
	if err := Save(cleanConfig, materialized, true); err != nil {
		return SourceUpdate{}, rollback(err)
	}
	liveDigest, err := sourceConfigSHA256(materialized)
	if err != nil {
		return SourceUpdate{}, rollback(err)
	}
	changed := commit != state.AppliedCommit || bundleDigest != state.BundleSHA256 || liveDigest != state.LiveSHA256
	state.SchemaVersion = SourceSchemaVersion
	state.AppliedCommit, state.BundleSHA256, state.LiveSHA256, state.AppliedAt = commit, bundleDigest, liveDigest, now.UTC()
	if err := SaveSourceState(statePath, state, true); err != nil {
		return SourceUpdate{}, rollback(err)
	}
	status, err := SourceStatusWithGit(ctx, git, cleanConfig)
	if err != nil {
		return SourceUpdate{}, err
	}
	return SourceUpdate{Changed: changed, Status: status}, nil
}

func SourceStatusReadOnly(ctx context.Context, configPath string) (SourceStatus, error) {
	return SourceStatusWithGit(ctx, NativeSourceGit{}, configPath)
}

func SourceStatusWithGit(ctx context.Context, git SourceGit, configPath string) (SourceStatus, error) {
	cleanConfig, err := cleanSavePath(configPath)
	if err != nil {
		return SourceStatus{}, err
	}
	statePath, err := SourceStatePath(cleanConfig)
	if err != nil {
		return SourceStatus{}, err
	}
	result := SourceStatus{ConfigPath: cleanConfig, StatePath: statePath, InSync: true}
	state, err := LoadSourceState(statePath)
	if errors.Is(err, ErrNotFound) {
		return result, nil
	}
	if err != nil {
		return SourceStatus{}, err
	}
	result.Configured = true
	result.Source = state.Spec
	result.AppliedCommit = state.AppliedCommit
	result.BundleSHA256 = state.BundleSHA256
	result.LastAppliedAt = &state.AppliedAt
	if git == nil {
		return SourceStatus{}, errors.New("nil Git runner")
	}
	expected, expectedErr := appliedSourceConfigSHA256(ctx, git, state)
	if expectedErr != nil {
		result.Drift = append(result.Drift, "applied_bundle")
	} else {
		result.ExpectedLiveSHA = expected
	}
	if liveConfig, loadErr := Load(cleanConfig); loadErr != nil {
		result.Drift = append(result.Drift, "live_config_unmanaged_or_invalid")
	} else if live, digestErr := sourceConfigSHA256(liveConfig); digestErr == nil {
		result.LiveSHA256 = live
		if expectedErr == nil && live != expected {
			result.Drift = append(result.Drift, "live_config")
		}
	} else {
		result.Drift = append(result.Drift, "live_config_missing_or_unreadable")
	}
	if _, statErr := os.Lstat(state.Spec.CheckoutPath); statErr != nil {
		result.Drift = append(result.Drift, "checkout_missing_or_unreadable")
		result.InSync = false
		return result, nil
	}
	commitBytes, commitErr := git.Run(ctx, state.Spec.CheckoutPath, "rev-parse", "HEAD^{commit}")
	if commitErr != nil {
		result.Drift = append(result.Drift, "checkout_revision")
	} else {
		result.CheckoutCommit = strings.TrimSpace(string(commitBytes))
		if result.CheckoutCommit != state.AppliedCommit {
			result.Drift = append(result.Drift, "checkout_revision")
		}
	}
	cleanBytes, cleanErr := git.Run(ctx, state.Spec.CheckoutPath, "status", "--porcelain", "--untracked-files=all")
	result.CheckoutClean = cleanErr == nil && strings.TrimSpace(string(cleanBytes)) == ""
	if !result.CheckoutClean {
		result.Drift = append(result.Drift, "checkout_dirty")
	}
	bundlePath := filepath.Join(state.Spec.CheckoutPath, filepath.FromSlash(state.Spec.BundlePath))
	if _, provenance, bundleErr := LoadBundle(bundlePath); bundleErr != nil {
		result.Drift = append(result.Drift, "checkout_bundle")
	} else {
		result.CheckoutSHA256 = provenance.SHA256
		if provenance.SHA256 != state.BundleSHA256 {
			result.Drift = append(result.Drift, "checkout_bundle")
		}
	}
	result.InSync = len(result.Drift) == 0
	return result, nil
}

func LoadSourceState(path string) (SourceState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return SourceState{}, ErrNotFound
	}
	if err != nil {
		return SourceState{}, fmt.Errorf("inspect config source state: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return SourceState{}, fmt.Errorf("%w: source state must be a regular owner-only 0600 file", ErrUnmanaged)
	}
	if err := ensureOwnerPath(filepath.Dir(path)); err != nil {
		return SourceState{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return SourceState{}, fmt.Errorf("read config source state: %w", err)
	}
	var state SourceState
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return SourceState{}, fmt.Errorf("parse config source state: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return SourceState{}, errors.New("parse config source state: trailing JSON document")
	}
	if (state.SchemaVersion != 1 && state.SchemaVersion != SourceSchemaVersion) || state.AppliedCommit == "" || state.BundleSHA256 == "" || state.LiveSHA256 == "" || state.AppliedAt.IsZero() {
		return SourceState{}, errors.New("invalid config source state")
	}
	normalized, err := NormalizeSourceSpec(state.Spec)
	if err != nil || normalized != state.Spec {
		return SourceState{}, errors.New("invalid non-canonical config source state")
	}
	return state, nil
}

func SaveSourceState(path string, state SourceState, overwrite bool) error {
	if state.SchemaVersion != 1 && state.SchemaVersion != SourceSchemaVersion {
		return errors.New("invalid config source state schema")
	}
	parent := filepath.Dir(path)
	if err := ensureOwnerPath(parent); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("%w: source state destination is unmanaged", ErrUnmanaged)
		}
		if !overwrite {
			return fmt.Errorf("%w: source state already exists", ErrConflict)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect config source state: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config source state: %w", err)
	}
	tmp := path + ".tmp-" + randomSuffix()
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, ConfigFileMode)
	if err != nil {
		return fmt.Errorf("create config source temporary file: %w", err)
	}
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmp)
		}
	}()
	if err := file.Chmod(ConfigFileMode); err != nil {
		_ = file.Close()
		return fmt.Errorf("set config source state mode: %w", err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return fmt.Errorf("write config source state: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync config source state: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close config source state: %w", err)
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return ErrUnsafePath
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: source state destination is unmanaged", ErrUnmanaged)
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("inspect config source state: %w", statErr)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace config source state: %w", err)
	}
	remove = false
	return syncDirectory(parent)
}

func fetchSource(ctx context.Context, git SourceGit, spec SourceSpec) (string, Bundle, string, error) {
	if _, err := git.Run(ctx, spec.CheckoutPath, "fetch", "--no-tags", "--prune", "origin", spec.Ref); err != nil {
		return "", Bundle{}, "", err
	}
	commitBytes, err := git.Run(ctx, spec.CheckoutPath, "rev-parse", "FETCH_HEAD^{commit}")
	if err != nil {
		return "", Bundle{}, "", err
	}
	commit := strings.TrimSpace(string(commitBytes))
	bundleBytes, err := git.Run(ctx, spec.CheckoutPath, "show", commit+":"+spec.BundlePath)
	if err != nil {
		return "", Bundle{}, "", fmt.Errorf("read config bundle from fetched revision: %w", err)
	}
	if int64(len(bundleBytes)) > BundleMaxBytes {
		return "", Bundle{}, "", fmt.Errorf("config bundle exceeds %d-byte limit", BundleMaxBytes)
	}
	bundle, err := decodeBundle(bundleBytes)
	if err != nil {
		return "", Bundle{}, "", err
	}
	digest := sha256.Sum256(bundleBytes)
	return commit, bundle, hex.EncodeToString(digest[:]), nil
}

// secureManagedBundleMode strips group and world write bits from the bundle in
// agentctl's own checkout. Git creates files with the process umask, so a host
// with umask 0002 checks the bundle out 0664, which LoadBundle rightly rejects
// for an arbitrary bundle path. Git tracks only the executable bit, so this
// leaves the checkout clean.
func secureManagedBundleMode(spec SourceSpec) error {
	path := filepath.Join(spec.CheckoutPath, filepath.FromSlash(spec.BundlePath))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 == 0 {
		return nil
	}
	if err := os.Chmod(path, info.Mode().Perm()&^0o022); err != nil {
		return fmt.Errorf("secure managed config bundle mode: %w", err)
	}
	return nil
}

func verifyManagedCheckout(ctx context.Context, git SourceGit, spec SourceSpec) error {
	// Read the stored URL rather than `remote get-url`: that command applies
	// url.<base>.insteadOf rules, so a remote rewritten by the operator's Git
	// config would never equal the remote recorded in source state.
	// Require exactly one stored URL: with several, `git config --get` returns the
	// last value while `git fetch` uses the first, so the checked URL can differ
	// from the one that supplies the live configuration.
	remoteBytes, err := git.Run(ctx, spec.CheckoutPath, "config", "--get-all", "remote.origin.url")
	if err != nil {
		return err
	}
	// Trim only the final newline: an empty extra value is still an extra URL.
	urls := strings.Split(strings.TrimSuffix(string(remoteBytes), "\n"), "\n")
	if len(urls) != 1 || urls[0] != spec.Remote {
		return fmt.Errorf("%w: managed checkout remote differs from source state", ErrConflict)
	}
	statusBytes, err := git.Run(ctx, spec.CheckoutPath, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(statusBytes)) != "" {
		return fmt.Errorf("%w: managed checkout has local changes", ErrConflict)
	}
	return nil
}

func MaterializeBundle(bundle Bundle) Config {
	cfg := Config{SchemaVersion: SchemaVersion, DefaultProfile: bundle.DefaultProfile, Profiles: make(map[string]Profile, len(bundle.Profiles))}
	if bundle.Skills != nil {
		copy := *bundle.Skills
		cfg.Skills = &copy
	}
	if bundle.Anx != nil {
		copy := *bundle.Anx
		cfg.Anx = &copy
	}
	for name, profile := range bundle.Profiles {
		cfg.Profiles[name] = profile.profile()
	}
	return cfg
}

func applyHostLocalConfig(existing, materialized Config) Config {
	if existing.Journal != nil {
		copy := *existing.Journal
		materialized.Journal = &copy
	}
	if existing.Bootstrap != nil {
		copy := *existing.Bootstrap
		materialized.Bootstrap = &copy
	}
	return materialized
}

// sourceConfigSHA256 covers every live setting except the host-local sections
// that source init/update/restore preserve. Formatting is not source ownership.
func sourceConfigSHA256(cfg Config) (string, error) {
	cfg.Journal, cfg.Bootstrap = nil, nil
	data, err := marshalConfig(cfg)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Legacy state has only a whole-file digest, so recover its bundle-owned
// baseline from the exact applied Git object, never the current live config or
// a newly fetched bundle. Verify the recorded bundle digest before trusting it.
// This is read-only and requires no network, including in status/doctor.
func appliedSourceConfigSHA256(ctx context.Context, git SourceGit, state SourceState) (string, error) {
	if state.SchemaVersion == SourceSchemaVersion {
		return state.LiveSHA256, nil
	}
	data, err := git.Run(ctx, state.Spec.CheckoutPath, "show", state.AppliedCommit+":"+state.Spec.BundlePath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != state.BundleSHA256 {
		return "", fmt.Errorf("%w: applied bundle differs from source state", ErrConflict)
	}
	if int64(len(data)) > BundleMaxBytes {
		return "", fmt.Errorf("config bundle exceeds %d-byte limit", BundleMaxBytes)
	}
	bundle, err := decodeBundle(data)
	if err != nil {
		return "", err
	}
	// Released schema-1 writers omitted Anx from materialization. Compare to
	// their historical output before update/restore applies the corrected one.
	previousMaterialization := MaterializeBundle(bundle)
	previousMaterialization.Anx = nil
	return sourceConfigSHA256(previousMaterialization)
}

func configsEqual(a, b Config) bool {
	aBytes, aErr := marshalConfig(a)
	bBytes, bErr := marshalConfig(b)
	return aErr == nil && bErr == nil && bytes.Equal(aBytes, bBytes)
}

// configCanBeEnrichedBy permits a first-time source setup to adopt a live
// config when the fetched bundle only adds missing values. Existing profile
// fields remain authoritative for this check: any replacement or removal still
// fails closed.
func configCanBeEnrichedBy(existing, desired Config) bool {
	if existing.SchemaVersion != desired.SchemaVersion {
		return false
	}
	if existing.DefaultProfile != "" && existing.DefaultProfile != desired.DefaultProfile {
		return false
	}
	if existing.Skills != nil && !reflect.DeepEqual(existing.Skills, desired.Skills) {
		return false
	}
	if existing.Anx != nil && !reflect.DeepEqual(existing.Anx, desired.Anx) {
		return false
	}
	for name, current := range existing.Profiles {
		target, ok := desired.Profiles[name]
		if !ok {
			return false
		}
		if current.Multica != nil && !reflect.DeepEqual(current.Multica, target.Multica) {
			return false
		}
		if current.AgentPreferences != nil && !reflect.DeepEqual(current.AgentPreferences, target.AgentPreferences) {
			return false
		}
		if current.Delegation != nil && !reflect.DeepEqual(current.Delegation, target.Delegation) {
			return false
		}
		if current.Capacity != nil && !reflect.DeepEqual(current.Capacity, target.Capacity) {
			return false
		}
		if current.Admission != nil && !reflect.DeepEqual(current.Admission, target.Admission) {
			return false
		}
		for adapterName, adapter := range current.Adapters {
			if targetAdapter, ok := target.Adapters[adapterName]; !ok || !reflect.DeepEqual(targetAdapter, adapter) {
				return false
			}
		}
	}
	return true
}

func fileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read digest input: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func validateSourceRemote(remote string) error {
	if remote == "" || strings.ContainsAny(remote, "\r\n\x00") {
		return errors.New("source remote is required and must not contain control characters")
	}
	if filepath.IsAbs(remote) {
		return nil
	}
	if scpRemotePattern.MatchString(remote) {
		return nil
	}
	parsed, err := url.Parse(remote)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("source remote must be an absolute HTTPS/SSH URL, SCP-style SSH remote, or absolute local path without credentials")
	}
	if parsed.Scheme != "https" && parsed.Scheme != "ssh" {
		return errors.New("source remote scheme must be https or ssh")
	}
	return nil
}

func validateSourceRef(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " ~^:?*[\\\r\n\x00") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return errors.New("source ref is not a safe Git branch or tag name")
	}
	return nil
}

func gitSourceEnvironment() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") || strings.HasPrefix(entry, "GIT_OPTIONAL_LOCKS=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

func redactSourceGitArgs(args []string) []string {
	result := append([]string(nil), args...)
	for i, value := range result {
		if strings.Contains(value, "://") || scpRemotePattern.MatchString(value) {
			result[i] = "<redacted-remote>"
		}
	}
	return result
}

func redactSourceGitText(value string) string {
	fields := strings.Fields(redact.Text(value))
	for i, field := range fields {
		if strings.Contains(field, "://") || scpRemotePattern.MatchString(field) {
			fields[i] = "<redacted-remote>"
		}
	}
	return strings.Join(fields, " ")
}

type sourceLock struct{ file *os.File }

func acquireSourceLock(configPath string) (*sourceLock, error) {
	parent := filepath.Dir(configPath)
	if err := ensureOwnerPath(parent); err != nil {
		return nil, err
	}
	path := filepath.Join(parent, "config-source.lock")
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%w: config source lock is unmanaged", ErrUnmanaged)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("inspect config source lock: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, ConfigFileMode)
	if err != nil {
		return nil, fmt.Errorf("open config source lock: %w", err)
	}
	if err := file.Chmod(ConfigFileMode); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure config source lock: %w", err)
	}
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("%w: another config source operation is active", ErrConflict)
		}
		return nil, fmt.Errorf("lock config source: %w", err)
	}
	return &sourceLock{file: file}, nil
}

func (l *sourceLock) Close() {
	if l == nil || l.file == nil {
		return
	}
	_ = unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
	_ = l.file.Close()
}
