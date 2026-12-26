package route

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
	"golang.org/x/sys/unix"
)

const (
	// OverrideFileSchemaVersion is the current schema version for route-overrides.json.
	OverrideFileSchemaVersion = 1

	OverrideActionPrefer  = "prefer"
	OverrideActionPin     = "pin"
	OverrideActionDrain   = "drain"
	OverrideActionExclude = "exclude"
	OverrideActionReserve = "reserve"

	// DefaultDrainOverrideCeiling is applied to "drain" overrides when no explicit
	// ceiling is supplied.
	DefaultDrainOverrideCeiling = 0.99

	maxOverrideFileBytes = 1 << 20
	maxOverrides         = 256
)

// OverrideFile is the on-disk JSON envelope for auto-expiring route overrides.
type OverrideFile struct {
	SchemaVersion int             `json:"schema_version"`
	Overrides     []RouteOverride `json:"overrides"`
}

// RouteOverride is one temporary, auto-expiring routing prescription.
type RouteOverride struct {
	ID                        string     `json:"id"`
	Action                    string     `json:"action"`
	Target                    string     `json:"target"`
	AccountOnly               bool       `json:"account_only,omitempty"`
	Work                      []string   `json:"work,omitempty"`
	State                     []string   `json:"state,omitempty"`
	ReservePerDay             *float64   `json:"reserve_per_day,omitempty"`
	Ceiling                   *float64   `json:"ceiling,omitempty"`
	CreatedAt                 time.Time  `json:"created_at"`
	ExpiresAt                 *time.Time `json:"expires_at,omitempty"`
	UntilResetAccount         string     `json:"until_reset_account,omitempty"`
	UntilResetAt              *time.Time `json:"until_reset_at,omitempty"`
	UntilResetConsumedAccount string     `json:"until_reset_consumed_account,omitempty"`
	InitialResetCredits       *float64   `json:"initial_reset_credits,omitempty"`
	Reason                    string     `json:"reason,omitempty"`
}

// DefaultOverridesPath returns the route overrides path without creating it.
func DefaultOverridesPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("AGENTCTL_ROUTE_OVERRIDES")); explicit != "" {
		return filepath.Clean(explicit), nil
	}
	if root := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); root != "" {
		return filepath.Join(root, "agentctl", "route-overrides.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "agentctl", "route-overrides.json"), nil
}

// Validate checks shape, action vocabulary, bounds, and presence of at least
// one auto-expiry stop condition.
func (o RouteOverride) Validate() error {
	action := strings.ToLower(strings.TrimSpace(o.Action))
	if o.AccountOnly && action != OverrideActionReserve && action != OverrideActionDrain {
		return errors.New("account_only requires a reserve or drain action")
	}
	switch action {
	case OverrideActionPrefer, OverrideActionPin, OverrideActionDrain, OverrideActionExclude, OverrideActionReserve:
	default:
		return fmt.Errorf("override action must be prefer, pin, drain, exclude, or reserve (got %q)", o.Action)
	}
	target := strings.TrimSpace(o.Target)
	if target == "" || len(target) > 128 || strings.IndexFunc(target, unicode.IsControl) >= 0 {
		return errors.New("override target must be a nonempty printable string")
	}
	if o.Ceiling != nil && (math.IsNaN(*o.Ceiling) || math.IsInf(*o.Ceiling, 0) || *o.Ceiling <= 0 || *o.Ceiling > 1) {
		return errors.New("override ceiling must be above 0 and at most 1")
	}
	if v := o.ReservePerDay; v != nil && !(*v >= 0 && *v <= 1) {
		return errors.New("override reserve_per_day must be between 0 and 1")
	}
	if action == OverrideActionReserve && o.ReservePerDay == nil && o.Ceiling == nil {
		return errors.New("reserve override requires --reserve-per-day or --ceiling")
	}
	if o.InitialResetCredits != nil && (math.IsNaN(*o.InitialResetCredits) || math.IsInf(*o.InitialResetCredits, 0) || *o.InitialResetCredits <= 0) {
		return errors.New("override initial_reset_credits must be a positive finite number")
	}
	hasExpiry := o.ExpiresAt != nil && !o.ExpiresAt.IsZero()
	hasUntilReset := strings.TrimSpace(o.UntilResetAccount) != "" && o.UntilResetAt != nil && !o.UntilResetAt.IsZero()
	hasUntilConsumed := strings.TrimSpace(o.UntilResetConsumedAccount) != "" && o.InitialResetCredits != nil
	if !hasExpiry && !hasUntilReset && !hasUntilConsumed {
		return errors.New("override requires at least one stop condition (--expires, --until-reset, or --until-reset-consumed)")
	}
	return nil
}

// MatchesScope reports whether this override applies to the given (work, state).
func (o RouteOverride) MatchesScope(work, state string) bool {
	if len(o.Work) > 0 && !containsFold(o.Work, work) {
		return false
	}
	if len(o.State) > 0 && !containsFold(o.State, state) {
		return false
	}
	return true
}

// IsOverrideExpired checks whether any stop condition has been reached:
// 1. now >= expires_at
// 2. until_reset_account: account.resets_at > until_reset_at OR now >= until_reset_at
// 3. until_reset_consumed_account: account.reset_credits_available < initial_reset_credits
func IsOverrideExpired(ov RouteOverride, facts *capacity.Facts, now time.Time) (bool, string) {
	if ov.ExpiresAt != nil && !ov.ExpiresAt.IsZero() && !now.Before(*ov.ExpiresAt) {
		return true, "expired"
	}
	if acct := strings.TrimSpace(ov.UntilResetAccount); acct != "" && ov.UntilResetAt != nil && !ov.UntilResetAt.IsZero() {
		if !now.Before(*ov.UntilResetAt) {
			return true, "reset_elapsed"
		}
		if resetsAt, ok := AccountLongResetAt(facts, acct); ok && resetsAt != nil && resetsAt.After(*ov.UntilResetAt) {
			return true, "reset_advanced"
		}
	}
	if acct := strings.TrimSpace(ov.UntilResetConsumedAccount); acct != "" && ov.InitialResetCredits != nil {
		if credits, ok := AccountResetCredits(facts, acct); ok && credits < *ov.InitialResetCredits {
			return true, "reset_credit_consumed"
		}
	}
	return false, ""
}

// ActiveOverrides partitions overrides into active and expired slices without
// writing to disk.
func ActiveOverrides(overrides []RouteOverride, facts *capacity.Facts, now time.Time) (active []RouteOverride, expired []RouteOverride) {
	for _, ov := range overrides {
		if dead, _ := IsOverrideExpired(ov, facts, now); dead {
			expired = append(expired, ov)
		} else {
			active = append(active, ov)
		}
	}
	return active, expired
}

// MatchingOverrides returns active overrides whose work/state scope matches.
func MatchingOverrides(overrides []RouteOverride, facts *capacity.Facts, work, state string, now time.Time) []RouteOverride {
	active, _ := ActiveOverrides(overrides, facts, now)
	var matched []RouteOverride
	for _, ov := range active {
		if ov.MatchesScope(work, state) {
			matched = append(matched, ov)
		}
	}
	return matched
}

// AccountLongResetAt returns the latest reset timestamp for an account's long
// window (non-5h if any exists, otherwise 5h).
func AccountLongResetAt(facts *capacity.Facts, accountID string) (*time.Time, bool) {
	if facts == nil {
		return nil, false
	}
	want := strings.ToLower(strings.TrimSpace(accountID))
	for i := range facts.Accounts {
		acct := &facts.Accounts[i]
		if strings.ToLower(strings.TrimSpace(acct.ID)) != want {
			continue
		}
		var longReset *time.Time
		var shortReset *time.Time
		for _, w := range acct.Windows {
			if w.ResetsAt == nil {
				continue
			}
			if capacity.IsShortWindow(w.Name) {
				if shortReset == nil || w.ResetsAt.After(*shortReset) {
					t := *w.ResetsAt
					shortReset = &t
				}
			} else {
				if longReset == nil || w.ResetsAt.After(*longReset) {
					t := *w.ResetsAt
					longReset = &t
				}
			}
		}
		if longReset != nil {
			return longReset, true
		}
		return shortReset, shortReset != nil
	}
	return nil, false
}

// AccountResetCredits returns the account's reset_credits_available from facts.
func AccountResetCredits(facts *capacity.Facts, accountID string) (float64, bool) {
	if facts == nil {
		return 0, false
	}
	want := strings.ToLower(strings.TrimSpace(accountID))
	for i := range facts.Accounts {
		acct := &facts.Accounts[i]
		if strings.ToLower(strings.TrimSpace(acct.ID)) == want {
			return acct.ResetCreditsAvailable, true
		}
	}
	return 0, false
}

// LoadOverrides reads the overrides file read-only. A missing file returns an
// empty slice with nil error. Both the canonical object envelope and a raw
// JSON array are accepted.
func LoadOverrides(path string) ([]RouteOverride, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat route overrides: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("route overrides path must be a regular non-symlink file")
	}
	if info.Size() > maxOverrideFileBytes {
		return nil, errors.New("route overrides file exceeds size limit")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read route overrides: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat open route overrides: %w", err)
	}
	if !opened.Mode().IsRegular() {
		return nil, errors.New("route overrides path must be a regular non-symlink file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxOverrideFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read route overrides: %w", err)
	}
	if len(raw) > maxOverrideFileBytes {
		return nil, errors.New("route overrides file exceeds size limit")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []RouteOverride
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("decode route overrides array: %w", err)
		}
		return list, nil
	}
	var doc OverrideFile
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, fmt.Errorf("decode route overrides: %w", err)
	}
	if doc.SchemaVersion != 0 && doc.SchemaVersion != OverrideFileSchemaVersion {
		return nil, fmt.Errorf("unsupported route overrides schema_version %d", doc.SchemaVersion)
	}
	return doc.Overrides, nil
}

// SaveOverrides lazily prunes expired overrides and writes the active set
// atomically with owner-only 0600 permissions.
func SaveOverrides(path string, overrides []RouteOverride, facts *capacity.Facts, now time.Time) (int, error) {
	if strings.TrimSpace(path) == "" {
		return 0, errors.New("route overrides path is required")
	}
	active, expired := ActiveOverrides(overrides, facts, now)
	if len(active) > maxOverrides {
		return 0, fmt.Errorf("route overrides exceed %d-entry limit", maxOverrides)
	}
	if active == nil {
		active = []RouteOverride{}
	}
	doc := OverrideFile{
		SchemaVersion: OverrideFileSchemaVersion,
		Overrides:     active,
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("encode route overrides: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, fmt.Errorf("create route overrides dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".route-overrides-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("create temp route overrides: %w", err)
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
		return 0, fmt.Errorf("chmod temp route overrides: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("write temp route overrides: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("sync temp route overrides: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("close temp route overrides: %w", err)
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return 0, errors.New("route overrides destination must be a regular non-symlink file")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return 0, fmt.Errorf("inspect route overrides destination: %w", statErr)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return 0, fmt.Errorf("rename route overrides: %w", err)
	}
	cleanup = false
	return len(expired), nil
}

// AddOverride validates ov, assigns an ID and CreatedAt if missing, lazily
// prunes expired entries, appends ov, and persists atomically.
func AddOverride(path string, ov RouteOverride, facts *capacity.Facts, now time.Time) (RouteOverride, int, error) {
	ov.Action = strings.ToLower(strings.TrimSpace(ov.Action))
	ov.Target = strings.TrimSpace(ov.Target)
	ov.UntilResetAccount = strings.TrimSpace(ov.UntilResetAccount)
	ov.UntilResetConsumedAccount = strings.TrimSpace(ov.UntilResetConsumedAccount)
	ov.Reason = strings.TrimSpace(ov.Reason)
	if ov.CreatedAt.IsZero() {
		ov.CreatedAt = now.UTC()
	}
	if strings.TrimSpace(ov.ID) == "" {
		ov.ID = generateOverrideID(now)
	}
	if err := ov.Validate(); err != nil {
		return RouteOverride{}, 0, err
	}
	if dead, reason := IsOverrideExpired(ov, facts, now); dead {
		return RouteOverride{}, 0, fmt.Errorf("override is already expired (%s)", reason)
	}
	var pruned int
	if err := withOverridesLock(path, func() error {
		existing, err := LoadOverrides(path)
		if err != nil {
			return err
		}
		existing = append(existing, ov)
		pruned, err = SaveOverrides(path, existing, facts, now)
		return err
	}); err != nil {
		return RouteOverride{}, 0, err
	}
	return ov, pruned, nil
}

// ClearOverrides removes one override by ID (or all when clearAll is true),
// lazily prunes expired overrides, and persists atomically.
func ClearOverrides(path string, id string, clearAll bool, facts *capacity.Facts, now time.Time) (removed int, pruned int, err error) {
	want := strings.TrimSpace(id)
	if !clearAll && want == "" {
		return 0, 0, errors.New("specify an override id or --all")
	}
	err = withOverridesLock(path, func() error {
		existing, loadErr := LoadOverrides(path)
		if loadErr != nil {
			return loadErr
		}
		active, expired := ActiveOverrides(existing, facts, now)
		pruned = len(expired)
		if clearAll {
			removed = len(active)
			_, saveErr := SaveOverrides(path, nil, facts, now)
			return saveErr
		}
		kept := make([]RouteOverride, 0, len(active))
		for _, ov := range active {
			if ov.ID == want {
				removed++
				continue
			}
			kept = append(kept, ov)
		}
		if removed == 0 {
			pruned = 0
			return fmt.Errorf("override %q not found", want)
		}
		_, saveErr := SaveOverrides(path, kept, facts, now)
		return saveErr
	})
	if err != nil {
		return 0, 0, err
	}
	return removed, pruned, nil
}

func withOverridesLock(path string, fn func() error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create route overrides dir: %w", err)
	}
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open route overrides lock: %w", err)
	}
	defer f.Close()
	if info, statErr := f.Stat(); statErr != nil {
		return fmt.Errorf("stat route overrides lock: %w", statErr)
	} else if !info.Mode().IsRegular() {
		return errors.New("route overrides lock must be a regular non-symlink file")
	}
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod route overrides lock: %w", err)
	}
	for {
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("lock route overrides: %w", err)
		}
		break
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	return fn()
}

// ParseOverrideDuration parses a positive duration, accepting a trailing "d"
// for 24-hour days (e.g. "3d", "1.5d") in addition to Go durations ("6h", "30m").
func ParseOverrideDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("duration is required")
	}
	var d time.Duration
	if strings.HasSuffix(s, "d") {
		num, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err != nil || math.IsNaN(num) || math.IsInf(num, 0) || num <= 0 || num > float64(math.MaxInt64)/float64(24*time.Hour) {
			return 0, fmt.Errorf("invalid day duration %q", raw)
		}
		d = time.Duration(num * float64(24*time.Hour))
	} else {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
		}
		d = parsed
	}
	if d <= 0 {
		return 0, errors.New("duration must be positive")
	}
	if d > 365*24*time.Hour {
		return 0, errors.New("duration must not exceed 365d")
	}
	return d, nil
}

func generateOverrideID(now time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("ov-%s-%s", now.UTC().Format("20060102-150405"), hex.EncodeToString(buf[:]))
}

func containsFold(items []string, target string) bool {
	want := strings.ToLower(strings.TrimSpace(target))
	for _, item := range items {
		if strings.ToLower(strings.TrimSpace(item)) == want {
			return true
		}
	}
	return false
}
