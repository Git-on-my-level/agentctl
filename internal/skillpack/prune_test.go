package skillpack

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var pruneNow = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)

func retire(names ...string) []Retired {
	result := []Retired{}
	for _, name := range names {
		result = append(result, Retired{Name: name, Since: "2026-11-19", Reason: "replaced"})
	}
	return result
}

// pruneFixture installs retired-skill, dropped-skill and kept-skill, then
// publishes a manifest that retires the first and drops the second.
func pruneFixture(t *testing.T) Options {
	t.Helper()
	repository, home := t.TempDir(), t.TempDir()
	fixtureGit(t, repository, "init", "--quiet", "-b", "main")
	commit := func(manifest Manifest) Source {
		source := writeFixture(t, repository, manifest)
		fixtureGit(t, repository, "add", "-A")
		fixtureGit(t, repository, "-c", "user.name=Agentctl Test", "-c", "user.email=agentctl@example.test", "commit", "--quiet", "-m", "fixture")
		source.Commit = fixtureGit(t, repository, "rev-parse", "HEAD")
		return source
	}
	skill := func(name string) Skill {
		return Skill{Name: name, Path: "skills/" + name, Targets: []string{"codex"}}
	}
	options := Options{Home: home, DetectedHarnesses: []string{"codex"}, Git: noHooksGit{}}
	options.Source = commit(Manifest{SchemaVersion: SchemaVersion, Skills: []Skill{skill("retired-skill"), skill("dropped-skill"), skill("kept-skill")}})
	if _, err := Reconcile(options); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"retired-skill", "dropped-skill"} {
		if err := os.RemoveAll(filepath.Join(repository, "skills", name)); err != nil {
			t.Fatal(err)
		}
	}
	options.Source = commit(Manifest{SchemaVersion: SchemaVersion, Skills: []Skill{skill("kept-skill")}, Retired: retire("retired-skill")})
	return options
}

func installed(options Options, name string) string {
	return filepath.Join(options.Home, ".agents", "skills", name)
}

func mustPlanPrune(t *testing.T, options Options) PruneReport {
	t.Helper()
	report, err := PlanPrune(options)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func entryStates(report PruneReport) map[string]string {
	states := map[string]string{}
	for _, entry := range report.Entries {
		states[filepath.Base(entry.Destination)] = entry.Selection + "/" + entry.State
	}
	return states
}

func TestManifestRetiredValidation(t *testing.T) {
	skills := []Skill{{Name: "kept-skill", Path: "skills/kept-skill", Targets: []string{"codex"}}}
	valid := Retired{Name: "old-skill", Since: "2026-11-19", Reason: "replaced"}
	if err := validateManifest(Manifest{SchemaVersion: 1, Skills: skills, Retired: []Retired{valid}}); err != nil {
		t.Fatal(err)
	}
	for name, entries := range map[string][]Retired{
		"both selected and retired": {{Name: "kept-skill", Since: valid.Since, Reason: valid.Reason}},
		"duplicate":                 {valid, valid},
		"reserved":                  {{Name: "agentctl-portable", Since: valid.Since, Reason: valid.Reason}},
		"lowercase hyphenated":      {{Name: "../escape", Since: valid.Since, Reason: valid.Reason}},
		"since date":                {{Name: "old-skill", Since: "2026-13-40", Reason: valid.Reason}},
		"single-line reason":        {{Name: "old-skill", Since: valid.Since, Reason: "two\nlines"}},
		"requires a single-line":    {{Name: "old-skill", Since: valid.Since, Reason: " "}},
		"retires more than":         make([]Retired, maxRetiredSkills+1),
	} {
		if err := validateManifest(Manifest{SchemaVersion: 1, Skills: skills, Retired: entries}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestPrunePlanClassifiesWithoutWriting(t *testing.T) {
	options := pruneFixture(t)
	writeTestFile(t, filepath.Join(installed(options, "dropped-skill"), "notes.md"), "local\n")
	// An unmarked copy of a retired name, an ordinary user skill, and a renamed
	// managed copy in an undetected harness root.
	claude := filepath.Join(options.Home, ".claude", "skills")
	writeTestFile(t, filepath.Join(claude, "retired-skill", "SKILL.md"), "mine\n")
	writeTestFile(t, filepath.Join(claude, "user-skill", "SKILL.md"), "mine\n")
	if err := os.CopyFS(filepath.Join(claude, "renamed"), os.DirFS(installed(options, "retired-skill"))); err != nil {
		t.Fatal(err)
	}
	// A clean copy below a category directory, and a symlink.
	hermes := filepath.Join(options.Home, ".hermes", "skills")
	if err := os.CopyFS(filepath.Join(hermes, "ops", "retired-skill"), os.DirFS(installed(options, "retired-skill"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(installed(options, "retired-skill"), filepath.Join(hermes, "retired-skill")); err != nil {
		t.Fatal(err)
	}
	report := mustPlanPrune(t, options)
	got := map[string]string{}
	for _, entry := range report.Entries {
		relative, _ := filepath.Rel(options.Home, entry.Destination)
		got[relative] = entry.Selection + "/" + entry.State
	}
	want := map[string]string{
		".agents/skills/retired-skill":     "retired/clean",
		".agents/skills/dropped-skill":     "unselected/drifted",
		".claude/skills/retired-skill":     "retired/unmarked",
		".claude/skills/renamed":           "retired/unmarked",
		".hermes/skills/ops/retired-skill": "retired/clean",
		".hermes/skills/retired-skill":     "retired/unmarked",
	}
	if len(got) != len(want) {
		t.Fatalf("entries=%v want=%v", got, want)
	}
	for path, state := range want {
		if got[path] != state {
			t.Errorf("%s=%q want %q", path, got[path], state)
		}
	}
	if report.Clean != 2 || report.Drifted != 1 || report.Unmarked != 3 || report.Applied || !strings.HasPrefix(report.Digest, "sha256:") {
		t.Fatalf("unexpected plan: %+v", report)
	}
	if again := mustPlanPrune(t, options); again.Digest != report.Digest {
		t.Fatal("plan digest is not deterministic")
	}
	if exists(t, skillBackupRoot(options.Home)) || !exists(t, installed(options, "retired-skill")) {
		t.Fatal("plan wrote to the home")
	}

	options.PruneHarnesses = []string{"omp"}
	if scoped := mustPlanPrune(t, options); len(scoped.Entries) != 2 || strings.Join(scoped.Harnesses, ",") != "codex,omp" || scoped.Digest == report.Digest {
		t.Fatalf("harness scope not applied: %+v", scoped)
	}
	options.PruneHarnesses = []string{"multica"}
	if _, err := PlanPrune(options); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("multica scope accepted: %v", err)
	}
}

func TestPruneApplyMovesOnlyCleanAndIsIdempotent(t *testing.T) {
	options := pruneFixture(t)
	unmarked := filepath.Join(options.Home, ".claude", "skills", "retired-skill", "SKILL.md")
	writeTestFile(t, unmarked, "mine\n")
	nested := filepath.Join(options.Home, ".hermes", "skills", "ops", "retired-skill")
	if err := os.CopyFS(nested, os.DirFS(installed(options, "retired-skill"))); err != nil {
		t.Fatal(err)
	}
	plan := mustPlanPrune(t, options)

	applied, err := ApplyPrune(options, plan.Digest, pruneNow)
	if err != nil || !applied.Applied || applied.Reason != "pruned" || len(applied.Pruned) != 3 {
		t.Fatalf("apply: %+v %v", applied, err)
	}
	stamp := filepath.Join(skillBackupRoot(options.Home), "20261120T080000Z")
	for _, relative := range []string{"codex+omp/retired-skill", "codex+omp/dropped-skill", "hermes/ops/retired-skill"} {
		if !exists(t, filepath.Join(stamp, relative, "SKILL.md")) || !exists(t, filepath.Join(stamp, relative, MarkerName)) {
			t.Errorf("backup %s is incomplete", relative)
		}
	}
	for _, path := range []string{installed(options, "retired-skill"), installed(options, "dropped-skill"), nested} {
		if exists(t, path) {
			t.Errorf("%s still installed", path)
		}
	}
	if !exists(t, unmarked) || !exists(t, installed(options, "kept-skill")) {
		t.Fatal("prune touched an unmarked or selected skill")
	}
	receipt, err := loadPruneReceipt(applied.ReceiptPath)
	if err != nil || receipt.State != "complete" || receipt.Trigger != "explicit" || receipt.PlanDigest != plan.Digest || len(receipt.Planned) != 3 || len(receipt.Pruned) != 3 {
		t.Fatalf("receipt: %+v %v", receipt, err)
	}

	retry, err := ApplyPrune(options, plan.Digest, pruneNow.Add(time.Minute))
	if err != nil || retry.Applied || retry.Reason != "already_applied" || retry.ReceiptPath != applied.ReceiptPath || len(retry.Pruned) != 3 {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	remaining := mustPlanPrune(t, options)
	nothing, err := ApplyPrune(options, remaining.Digest, pruneNow.Add(time.Minute))
	if err != nil || nothing.Applied || nothing.Reason != "nothing_to_prune" || nothing.ReceiptPath != "" {
		t.Fatalf("empty apply: %+v %v", nothing, err)
	}
	if stamps, _ := os.ReadDir(skillBackupRoot(options.Home)); len(stamps) != 1 {
		t.Fatalf("a retry wrote another backup: %v", stamps)
	}

	// An old digest must not claim success once a copy is installed again.
	writeTestFile(t, filepath.Join(installed(options, "retired-skill"), "SKILL.md"), "back\n")
	if _, err := ApplyPrune(options, plan.Digest, pruneNow.Add(time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale digest accepted: %v", err)
	}
}

func TestPruneApplyRefusals(t *testing.T) {
	options := pruneFixture(t)
	plan := mustPlanPrune(t, options)
	if _, err := ApplyPrune(options, " ", pruneNow); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty digest: %v", err)
	}
	// A taken backup path refuses before the first move.
	writeTestFile(t, filepath.Join(skillBackupRoot(options.Home), "20261120T080000Z", "codex+omp", "retired-skill", "SKILL.md"), "older\n")
	var conflict *PruneConflict
	if _, err := ApplyPrune(options, plan.Digest, pruneNow); !errors.As(err, &conflict) || conflict.Reason != "backup_exists" {
		t.Fatalf("occupied backup: %v", err)
	}
	lock, err := acquireLock(options.Home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPrune(options, plan.Digest, pruneNow.Add(time.Hour)); !errors.Is(err, ErrConflict) {
		t.Fatalf("concurrent apply: %v", err)
	}
	lock.Close()
	writeTestFile(t, filepath.Join(installed(options, "retired-skill"), "notes.md"), "edit\n")
	if _, err := ApplyPrune(options, plan.Digest, pruneNow.Add(time.Hour)); !errors.As(err, &conflict) || conflict.Reason != "digest_mismatch" || conflict.Digest != mustPlanPrune(t, options).Digest {
		t.Fatalf("edited copy: %v", err)
	}
	if !exists(t, installed(options, "retired-skill")) || !exists(t, installed(options, "dropped-skill")) {
		t.Fatal("a refused apply moved a skill")
	}
}

func TestPruneReportsSymlinkedRootAsSkipped(t *testing.T) {
	options := pruneFixture(t)
	if err := os.MkdirAll(filepath.Join(options.Home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(options.Home, ".agents", "skills"), filepath.Join(options.Home, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	report := mustPlanPrune(t, options)
	if len(report.Skipped) != 1 || !strings.Contains(report.Skipped[0].Reason, "symlink") || report.Clean != 2 {
		t.Fatalf("unexpected plan: %+v", report)
	}
}

func TestPruneRacedEditIsMovedBackAndReceiptIsPartial(t *testing.T) {
	options := pruneFixture(t)
	plan := mustPlanPrune(t, options)
	renameTree = func(from, to string) error {
		if strings.HasSuffix(from, "retired-skill") {
			writeTestFile(t, filepath.Join(from, "SKILL.md"), "raced\n")
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { renameTree = os.Rename })
	report, err := ApplyPrune(options, plan.Digest, pruneNow)
	var conflict *PruneConflict
	if !errors.As(err, &conflict) || conflict.Reason != "content_changed" {
		t.Fatalf("raced edit: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(installed(options, "retired-skill"), "SKILL.md")); string(data) != "raced\n" {
		t.Fatalf("raced edit was not preserved: %q", data)
	}
	receipt, err := loadPruneReceipt(report.ReceiptPath)
	if err != nil || receipt.State != "partial" || receipt.Error == "" || len(receipt.Pruned) != 1 || receipt.Pruned[0].Skill != "dropped-skill" || len(receipt.Planned) != 2 {
		t.Fatalf("partial receipt: %+v %v", receipt, err)
	}
	if _, err := ApplyPrune(options, plan.Digest, pruneNow.Add(time.Hour)); !errors.Is(err, ErrConflict) {
		t.Fatalf("partial prune reported as applied: %v", err)
	}
}

func TestPruneAcrossFilesystems(t *testing.T) {
	options := pruneFixture(t)
	plan := mustPlanPrune(t, options)
	renameTree = func(string, string) error { return &os.LinkError{Op: "rename", Err: unix.EXDEV} }
	t.Cleanup(func() { renameTree = os.Rename })
	report, err := ApplyPrune(options, plan.Digest, pruneNow)
	if err != nil || len(report.Pruned) != 2 {
		t.Fatalf("apply: %+v %v", report, err)
	}
	for _, copied := range report.Pruned {
		if err := verifyTree(copied.BackupPath, copied.ContentSHA256); err != nil || !exists(t, filepath.Join(copied.BackupPath, MarkerName)) {
			t.Fatalf("backup of %s: %v", copied.Skill, err)
		}
	}
	children, err := os.ReadDir(filepath.Join(options.Home, ".agents", "skills"))
	if err != nil || len(children) != 1 || children[0].Name() != "kept-skill" {
		t.Fatalf("leftovers in the skill root: %v %v", children, err)
	}

	// A failed verification restores the original and drops the partial copy.
	destination, backup := installed(options, "kept-skill"), filepath.Join(t.TempDir(), "kept-skill")
	if err := moveToBackup(destination, backup, "sha256:other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("unverified move: %v", err)
	}
	if !exists(t, filepath.Join(destination, MarkerName)) || exists(t, backup) {
		t.Fatal("failed cross-filesystem move was not undone")
	}
}

func TestInterruptedPruneReceiptCountsOnlyWithBackups(t *testing.T) {
	options := pruneFixture(t)
	plan := mustPlanPrune(t, options)
	applied, err := ApplyPrune(options, plan.Digest, pruneNow)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := loadPruneReceipt(applied.ReceiptPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt.State, receipt.Pruned = "in_progress", []PrunedCopy{}
	if err := savePruneReceipt(applied.ReceiptPath, receipt); err != nil {
		t.Fatal(err)
	}
	if retry, err := ApplyPrune(options, plan.Digest, pruneNow); err != nil || retry.Reason != "already_applied" || len(retry.Pruned) != 2 {
		t.Fatalf("crash after the last move: %+v %v", retry, err)
	}
	if err := os.RemoveAll(receipt.Planned[0].BackupPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPrune(options, plan.Digest, pruneNow); !errors.Is(err, ErrConflict) {
		t.Fatalf("unproven receipt accepted: %v", err)
	}
}

func TestAutoCleanPrunesOnlyCleanRetiredCopies(t *testing.T) {
	options := pruneFixture(t)
	options.Now = pruneNow
	if report, err := ReconcileAutoClean(options); err != nil || len(report.Pruned) != 0 || !exists(t, installed(options, "retired-skill")) {
		t.Fatalf("auto-clean pruned without the option: %+v %v", report, err)
	}
	plan := mustPlanPrune(t, options)
	drifted := filepath.Join(options.Home, ".cursor", "skills", "retired-skill")
	if err := os.CopyFS(drifted, os.DirFS(installed(options, "retired-skill"))); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(drifted, "notes.md"), "edit\n")
	options.AutoPruneRetired = true
	report, err := ReconcileAutoClean(options)
	if err != nil || len(report.Pruned) != 1 || report.Pruned[0].Destination != installed(options, "retired-skill") {
		t.Fatalf("auto prune: %+v %v", report.Pruned, err)
	}
	if !exists(t, installed(options, "dropped-skill")) || !exists(t, drifted) {
		t.Fatal("auto-clean removed an unselected or drifted copy")
	}
	receipts, _ := filepath.Glob(filepath.Join(skillBackupRoot(options.Home), "*", pruneReceiptName))
	if len(receipts) != 1 {
		t.Fatalf("receipts: %v", receipts)
	}
	if receipt, err := loadPruneReceipt(receipts[0]); err != nil || receipt.Trigger != "auto" || receipt.PlanDigest != "" {
		t.Fatalf("auto receipt: %+v %v", receipt, err)
	}
	// The automatic subset must not satisfy the explicit plan's digest.
	if _, err := ApplyPrune(options, plan.Digest, pruneNow.Add(time.Hour)); !errors.Is(err, ErrConflict) {
		t.Fatalf("auto prune satisfied an explicit plan: %v", err)
	}
	if again, err := ReconcileAutoClean(options); err != nil || len(again.Pruned) != 0 {
		t.Fatalf("second auto-clean: %+v %v", again.Pruned, err)
	}

	encoded, err := json.Marshal(report)
	if err != nil || strings.Contains(string(encoded), "backup_path") {
		t.Fatalf("skill-pack-report v1 JSON changed: %s %v", encoded, err)
	}
}

func TestDriftedRetiredCopyCanBeReviewedRestoredAndProposed(t *testing.T) {
	options := pruneFixture(t)
	skillFile := filepath.Join(installed(options, "retired-skill"), "SKILL.md")
	original, err := os.ReadFile(skillFile)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, skillFile, "local improvement\n")
	review, err := ReviewDrift(options, "retired-skill", "codex")
	if err != nil || len(review.Files) != 1 || review.Files[0].State != "modified" {
		t.Fatalf("review: %+v %v", review, err)
	}
	proposal, err := ProposeDrift(context.Background(), noHooksGit{}, options, "retired-skill", "", true, pruneNow)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(proposal.WorktreePath, "skills", "retired-skill", "SKILL.md")); string(data) != "local improvement\n" {
		t.Fatalf("proposal content: %q", data)
	}
	restored, err := RestoreDrift(options, "retired-skill", "", true, pruneNow)
	if err != nil || !restored.Applied {
		t.Fatalf("restore: %+v %v", restored, err)
	}
	if data, _ := os.ReadFile(skillFile); string(data) != string(original) {
		t.Fatalf("restored content: %q", data)
	}
	if states := entryStates(mustPlanPrune(t, options)); states["retired-skill"] != "retired/clean" {
		t.Fatalf("restored copy is not prunable: %v", states)
	}

	// Without the recorded revision there is no reviewed baseline to restore.
	markerPath := filepath.Join(installed(options, "retired-skill"), MarkerName)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	value, err := loadMarker(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, markerPath, strings.ReplaceAll(string(data), value.SourceCommit, strings.Repeat("0", 40)))
	writeTestFile(t, skillFile, "another edit\n")
	if _, err := RestoreDrift(options, "retired-skill", "", true, pruneNow.Add(time.Hour)); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("restore without a baseline: %v", err)
	}
	if data, _ := os.ReadFile(skillFile); string(data) != "another edit\n" {
		t.Fatalf("refused restore changed the copy: %q", data)
	}
}
