//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestDataCompactDryRunAndApply(t *testing.T) {
	root := testutil.TempDir(t)
	journal := filepath.Join(root, "state", "journal.db")
	seedRecentVariety(t, journal, time.Now().UTC().Add(-time.Hour))
	run := func(args ...string) (string, int) {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		code := a.run(context.Background(), append([]string{"--output", "json", "--journal", journal, "data", "compact"}, args...))
		return stdout.String(), code
	}
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	out, code := run("--dry-run")
	if code != 0 {
		t.Fatalf("dry run exit=%d %s", code, out)
	}
	assertResultMatchesSchemaShape(t, out, "data-compact-result.schema.json")
	var preview struct {
		NextActions []struct {
			Argv []string `json:"argv"`
		} `json:"next_actions"`
	}
	if err := json.Unmarshal([]byte(out), &preview); err != nil || len(preview.NextActions) != 1 || strings.Join(preview.NextActions[0].Argv, " ") != "agentctl --journal "+journal+" data compact --apply" {
		t.Fatalf("apply action must keep the selected journal: %s", out)
	}
	after, _ := os.ReadFile(journal)
	if !bytes.Equal(before, after) {
		t.Fatal("dry run modified the journal")
	}
	if _, err := os.Stat(journal + ".compact"); !os.IsNotExist(err) {
		t.Fatalf("dry run left a work dir: %v", err)
	}
	out, code = run("--apply", "--attempts", "2")
	if code != 0 {
		t.Fatalf("apply exit=%d %s", code, out)
	}
	assertResultMatchesSchemaShape(t, out, "data-compact-result.schema.json")
	var doc struct {
		Result struct {
			Applied    bool   `json:"applied"`
			TxID       uint64 `json:"txid"`
			BackupPath string `json:"backup_path"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.Result.Applied || doc.Result.BackupPath == "" || doc.Result.TxID < 2 {
		t.Fatalf("apply result %s err=%v", out, err)
	}
	if _, err := os.Stat(doc.Result.BackupPath); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	// The compacted journal still serves reads.
	if doc, out, code := readRecentExport(t, journal, "--limit", "3"); code != 0 || doc.Result.Total != 24 {
		t.Fatalf("recent after compaction exit=%d %s", code, out)
	}
	for _, args := range [][]string{{}, {"--dry-run", "--apply"}, {"--dry-run", "--attempts", "3"}, {"--apply", "--attempts", "0"}, {"--apply", "--lock-wait", "1ms"}, {"--apply", "--bogus"}} {
		if out, code := run(args...); code == 0 {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
}
