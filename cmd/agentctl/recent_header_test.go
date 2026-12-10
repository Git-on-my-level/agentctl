package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

// seedRecentVariety writes executions that differ in every header filter
// field, with created_at ties, terminal rows and acknowledgements.
func seedRecentVariety(t *testing.T, path string, base time.Time) {
	t.Helper()
	ctx := context.Background()
	journal, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	adapters := []string{"codex", "claude-code", "generic-process"}
	livenesses := []model.Liveness{model.LivenessAlive, model.LivenessUnreachable, model.LivenessExited}
	for i := 0; i < 24; i++ {
		at := base.Add(time.Duration(i/2) * time.Minute) // pairs share created_at
		execution := model.Execution{Authority: model.AuthorityNative, Mode: model.ModeDirect, Adapter: adapters[i%3], Acquisition: model.AcquisitionLaunched, State: model.StateRunning, Liveness: livenesses[i%3], CreatedAt: at, UpdatedAt: at, Capabilities: model.CapabilitySnapshot{NegotiatedAt: at, AdapterVersion: "0.1.0"}, Observation: model.Observation{Source: model.ObservationNativeStream, Integrity: model.IntegrityVerified, ObservedAt: at}}
		if i%4 == 0 {
			execution.Labels = []string{"audit"}
		}
		if i%5 == 0 {
			execution.Labels = append(execution.Labels, "wave")
		}
		if i%2 == 0 {
			execution.Caller = &model.ExecutionCaller{Harness: model.CallerHermes, Provenance: model.CallerDeclared}
		}
		created, _, err := journal.CreateExecution(ctx, execution, contracts.MutationKey{})
		if err != nil {
			t.Fatal(err)
		}
		if i%3 != 0 {
			continue
		}
		terminalAt := at.Add(30 * time.Second)
		next := created
		next.State, next.Liveness, next.TerminalAt, next.UpdatedAt = model.StateCompleted, model.LivenessExited, &terminalAt, terminalAt
		if i%2 == 1 {
			next.State = model.StateFailed
		}
		if _, err := journal.UpdateExecution(ctx, next, created.Revision); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if _, _, err := journal.AcknowledgeExecution(ctx, created.ID, store.AcknowledgementResult); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func runRecentRaw(t *testing.T, path string, now time.Time, args ...string) (map[string]any, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	a.now = func() time.Time { return now }
	code := a.run(context.Background(), append([]string{"--journal", path, "recent"}, args...))
	var doc map[string]any
	if code == 0 {
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
	}
	return doc, code
}

// The header path must return exactly what the full decode returns for every
// listing it serves, including totals, has_more, cursors and page contents.
func TestRecentHeaderPathMatchesFullDecode(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	seedRecentVariety(t, path, base)
	now := base.Add(3 * time.Hour)
	since, until := base.Add(3*time.Minute).Format(time.RFC3339), base.Add(9*time.Minute).Format(time.RFC3339)
	cases := [][]string{
		{}, {"--limit", "1"}, {"--limit", "5"}, {"--limit", "100"},
		{"--state", "terminal"}, {"--state", "nonterminal"}, {"--state", "completed"}, {"--state", "running"}, {"--state", "failed", "--limit", "2"},
		{"--liveness", "alive"}, {"--liveness", "unreachable", "--limit", "2"},
		{"--adapter", "codex"}, {"--adapter", "claude-code", "--state", "terminal"},
		{"--label", "audit"}, {"--label", "audit", "--label", "wave"},
		{"--since", since}, {"--until", until, "--limit", "3"}, {"--since", since, "--until", until},
	}
	for _, args := range cases {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			// Follow every page through the cursor on both paths.
			cursorFast, cursorFull := "", ""
			for page := 0; page < 30; page++ {
				fastArgs, fullArgs := append([]string{}, args...), append([]string{}, args...)
				if cursorFast != "" {
					fastArgs = append(fastArgs, "--cursor", cursorFast)
					fullArgs = append(fullArgs, "--cursor", cursorFull)
				}
				fast, fastCode := runRecentRaw(t, path, now, fastArgs...)
				recentForceFullScan = true
				full, fullCode := runRecentRaw(t, path, now, fullArgs...)
				recentForceFullScan = false
				fastJSON, _ := json.Marshal(fast)
				fullJSON, _ := json.Marshal(full)
				if fastCode != 0 || fastCode != fullCode || !bytes.Equal(fastJSON, fullJSON) {
					t.Fatalf("page %d header path differs:\nfast(%d) %s\nfull(%d) %s", page, fastCode, fastJSON, fullCode, fullJSON)
				}
				result := fast["result"].(map[string]any)
				next, _ := result["next_cursor"].(string)
				if next == "" {
					if page == 0 && len(args) == 0 {
						t.Fatal("default listing should page at limit 20")
					}
					return
				}
				cursorFast, cursorFull = next, next
			}
			t.Fatal("pagination did not terminate")
		})
	}
	// Summary, caller and unreconciled listings keep the full decode.
	for _, opts := range []recentOptions{{summary: true}, {caller: "hermes"}, {unreconciled: true}} {
		if recentHeaderOnly(opts) {
			t.Fatalf("%+v must use the full decode", opts)
		}
	}
}
