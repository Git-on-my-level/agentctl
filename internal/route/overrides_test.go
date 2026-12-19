package route

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/capacity"
)

func TestOverridesAutoExpiryTimeResetAndCreditsConsumed(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	resetAt := now.Add(24 * time.Hour)
	advancedReset := now.Add(168 * time.Hour)
	creditsInit := 1.0

	facts := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now,
		Accounts: []capacity.Account{
			{
				ID:                    "codex-2",
				Windows:               []capacity.Window{{Name: "weekly", UsedRatio: 0.90, ResetsAt: &resetAt}},
				ResetCreditsAvailable: 1.0,
			},
		},
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "route-overrides.json")

	// 1. Time-based expiry (--expires 2h).
	exp := now.Add(2 * time.Hour)
	ovTime, _, err := AddOverride(path, RouteOverride{
		ID:        "ov-time",
		Action:    OverrideActionPrefer,
		Target:    "claude-2",
		Work:      []string{"coding"},
		ExpiresAt: &exp,
		Reason:    "drain claude",
	}, facts, now)
	if err != nil {
		t.Fatalf("AddOverride time: %v", err)
	}

	// 2. Until-reset expiry (--until-reset codex-2).
	ovReset, _, err := AddOverride(path, RouteOverride{
		ID:                "ov-reset",
		Action:            OverrideActionDrain,
		Target:            "codex-2",
		UntilResetAccount: "codex-2",
		UntilResetAt:      &resetAt,
		Reason:            "drain before weekly reset",
	}, facts, now)
	if err != nil {
		t.Fatalf("AddOverride reset: %v", err)
	}

	// 3. Until-reset-consumed expiry (--until-reset-consumed codex-2).
	ovConsumed, _, err := AddOverride(path, RouteOverride{
		ID:                        "ov-consumed",
		Action:                    OverrideActionPin,
		Target:                    "codex-2",
		UntilResetConsumedAccount: "codex-2",
		InitialResetCredits:       &creditsInit,
		Reason:                    "burn expiring reset credit",
	}, facts, now)
	if err != nil {
		t.Fatalf("AddOverride consumed: %v", err)
	}

	// All 3 active at now + 1h.
	loaded, err := LoadOverrides(path)
	if err != nil {
		t.Fatalf("LoadOverrides: %v", err)
	}
	active, expired := ActiveOverrides(loaded, facts, now.Add(time.Hour))
	if len(active) != 3 || len(expired) != 0 {
		t.Fatalf("at +1h: active=%d expired=%d want 3, 0", len(active), len(expired))
	}

	// At now + 2h: ov-time expires; ov-reset and ov-consumed remain active.
	active, expired = ActiveOverrides(loaded, facts, now.Add(2*time.Hour))
	if len(active) != 2 || len(expired) != 1 || expired[0].ID != ovTime.ID {
		t.Fatalf("at +2h: active=%d expired=%+v", len(active), expired)
	}

	// Advance resets_at in facts: ov-reset auto-expires even before 24h wall clock!
	factsResetAdvanced := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now.Add(time.Hour),
		Accounts: []capacity.Account{
			{
				ID:                    "codex-2",
				Windows:               []capacity.Window{{Name: "weekly", UsedRatio: 0.05, ResetsAt: &advancedReset}},
				ResetCreditsAvailable: 1.0,
			},
		},
	}
	if dead, reason := IsOverrideExpired(ovReset, factsResetAdvanced, now.Add(time.Hour)); !dead || reason != "reset_advanced" {
		t.Fatalf("expected reset_advanced expiry, got dead=%v reason=%q", dead, reason)
	}

	// Decrement reset_credits_available in facts: ov-consumed auto-expires!
	factsConsumed := &capacity.Facts{
		SchemaVersion: 1,
		GeneratedAt:   now.Add(time.Hour),
		Accounts: []capacity.Account{
			{
				ID:                    "codex-2",
				Windows:               []capacity.Window{{Name: "weekly", UsedRatio: 0.02, ResetsAt: &advancedReset}},
				ResetCreditsAvailable: 0.0,
			},
		},
	}
	if dead, reason := IsOverrideExpired(ovConsumed, factsConsumed, now.Add(time.Hour)); !dead || reason != "reset_credit_consumed" {
		t.Fatalf("expected reset_credit_consumed expiry, got dead=%v reason=%q", dead, reason)
	}

	// Lazy prune on next write: adding a new override at now + 3h with factsConsumed
	// automatically prunes all 3 expired overrides from disk!
	later := now.Add(10 * time.Hour)
	_, pruned, err := AddOverride(path, RouteOverride{
		ID:        "ov-fresh",
		Action:    OverrideActionExclude,
		Target:    "cursor-1",
		ExpiresAt: &later,
	}, factsConsumed, now.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("AddOverride fresh: %v", err)
	}
	if pruned != 3 {
		t.Fatalf("pruned=%d want 3", pruned)
	}
	reloaded, err := LoadOverrides(path)
	if err != nil {
		t.Fatalf("LoadOverrides after prune: %v", err)
	}
	if len(reloaded) != 1 || reloaded[0].ID != "ov-fresh" {
		t.Fatalf("expected only ov-fresh on disk, got %+v", reloaded)
	}

	// Clear by ID.
	removed, _, err := ClearOverrides(path, "ov-fresh", false, factsConsumed, now.Add(3*time.Hour))
	if err != nil || removed != 1 {
		t.Fatalf("ClearOverrides by id: removed=%d err=%v", removed, err)
	}
	reloaded, _ = LoadOverrides(path)
	if len(reloaded) != 0 {
		t.Fatalf("expected empty overrides after clear, got %+v", reloaded)
	}
}

func TestParseOverrideDurationDays(t *testing.T) {
	if got, err := ParseOverrideDuration("2d"); err != nil || got != 48*time.Hour {
		t.Fatalf("2d: got %v err %v", got, err)
	}
	if got, err := ParseOverrideDuration("6h"); err != nil || got != 6*time.Hour {
		t.Fatalf("6h: got %v err %v", got, err)
	}
	if _, err := ParseOverrideDuration("-1h"); err == nil {
		t.Fatal("expected error for negative duration")
	}
}
