package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/portableasset"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func (a *app) bootstrapUpdate(renderer output.Renderer, home string, selected []string, targetOverride string, dryRun bool) *output.Error {
	return a.bootstrapUpdateOpts(renderer, home, selected, bootstrapUpdateOptions{TargetOverride: targetOverride, DryRun: dryRun})
}

func TestBootstrapStatusDetectsDuplicateAndReconciledHarnesses(t *testing.T) {
	originalVersion := version
	version = "v0.1.4"
	t.Cleanup(func() { version = originalVersion })
	home := testutil.TempDir(t)
	writeBootstrapSkill(t, filepath.Join(home, ".agents", "skills"), "tree:v0.1.4", "portable")
	writeBootstrapSkill(t, filepath.Join(home, ".codex", "skills"), "tree:v0.1.4", "portable")
	writeExecutable(t, filepath.Join(home, ".local", "bin", "agentctl"))

	status := buildBootstrapStatus(home, []string{"codex", "omp"}, func(string) string { return "" })
	if status.Healthy {
		t.Fatal("duplicate Codex registration unexpectedly healthy")
	}
	states := map[string]string{}
	for _, harness := range status.Harnesses {
		states[harness.Name] = harness.State
	}
	if states["codex"] != "duplicate" || states["omp"] != "installed" {
		t.Fatalf("unexpected harness states: %#v", states)
	}

	if err := os.RemoveAll(filepath.Join(home, ".codex", "skills", "agentctl-portable")); err != nil {
		t.Fatal(err)
	}
	status = buildBootstrapStatus(home, []string{"codex", "omp"}, func(string) string { return "" })
	if !status.Healthy {
		t.Fatalf("reconciled status unhealthy: %#v", status.Problems)
	}
	if status.SkillRevision != "tree:v0.1.4" || status.SkillDigest == "" {
		t.Fatalf("missing provenance: %#v", status)
	}
	writeBootstrapSkill(t, filepath.Join(home, ".agents", "skills"), "tree:v0.1.3", "portable")
	status = buildBootstrapStatus(home, []string{"codex", "omp"}, func(string) string { return "" })
	if status.Healthy || !containsString(status.Problems, "skill_too_old") {
		t.Fatalf("outdated portable skill unexpectedly healthy: %#v", status)
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestBootstrapStatusDetectsCrossHarnessDriftAndMissing(t *testing.T) {
	originalVersion := version
	version = "v0.1.4"
	t.Cleanup(func() { version = originalVersion })
	home := testutil.TempDir(t)
	writeBootstrapSkill(t, filepath.Join(home, ".agents", "skills"), "tree:v0.1.4", "one")
	writeBootstrapSkill(t, filepath.Join(home, ".hermes", "skills"), "tree:v0.1.5", "two")
	writeExecutable(t, filepath.Join(home, ".local", "bin", "agentctl"))

	status := buildBootstrapStatus(home, []string{"codex", "hermes", "cursor"}, func(string) string { return "" })
	if status.Healthy {
		t.Fatal("drifted and missing status unexpectedly healthy")
	}
	want := map[string]bool{"cursor_missing": true, "skill_digest_drift": true, "skill_revision_drift": true}
	for _, problem := range status.Problems {
		delete(want, problem)
	}
	if len(want) != 0 {
		t.Fatalf("missing problems: %#v; got %#v", want, status.Problems)
	}
}

func TestPortableVersionComparison(t *testing.T) {
	for _, test := range []struct {
		current string
		want    bool
	}{{"v0.1.3", false}, {"v0.1.4", true}, {"0.2.0", true}, {"v0.1.2", false}, {"dev", false}} {
		if got := versionAtLeast(test.current, minimumPortableVersion); got != test.want {
			t.Fatalf("versionAtLeast(%q)=%v want %v", test.current, got, test.want)
		}
	}
}

func TestBootstrapDetectsExecutableHarnessesOnly(t *testing.T) {
	home := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := detectBootstrapHarnesses(home, func(key string) string {
		if key == "PATH" {
			return filepath.Join(home, "bin")
		}
		return ""
	}); len(got) != 0 {
		t.Fatalf("stale harness directory was detected: %v", got)
	}
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(home, "bin", "codex"))
	got := detectBootstrapHarnesses(home, func(key string) string {
		if key == "PATH" {
			return filepath.Join(home, "bin")
		}
		return ""
	})
	if len(got) != 1 || got[0] != "codex" {
		t.Fatalf("detected harnesses = %v", got)
	}
}

func TestBootstrapUpdateInstallsAndDeduplicatesSharedRoot(t *testing.T) {
	home := testutil.TempDir(t)
	for _, executable := range []string{"codex", "omp"} {
		bin := filepath.Join(home, "bin", executable)
		writeExecutable(t, bin)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(key string) string {
		if key == "PATH" {
			return filepath.Join(home, "bin")
		}
		return ""
	}}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"codex", "omp"}, "", false); problem != nil {
		t.Fatalf("bootstrap update failed: %v", problem)
	}
	var doc struct {
		Result bootstrapUpdateResult `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Result.Actions) != 1 || !doc.Result.Actions[0].Changed {
		t.Fatalf("expected one shared-root action: %#v", doc.Result)
	}
	root := filepath.Join(home, ".agents", "skills", "agentctl-portable")
	skill, err := portableasset.Skill()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "SKILL.md"))
	if err != nil || !bytes.Equal(data, skill.Bytes) {
		t.Fatalf("installed embedded skill mismatch: %v", err)
	}
	stdout.Reset()
	if problem := a.bootstrapUpdate(renderer, home, []string{"codex", "omp"}, "", false); problem != nil {
		t.Fatalf("idempotent update failed: %v", problem)
	}
	if strings.Contains(stdout.String(), `"changed":true`) {
		t.Fatalf("idempotent update planned a write: %s", stdout.String())
	}
}

func TestBootstrapUpdateRefusesModifiedManagedSkill(t *testing.T) {
	home := testutil.TempDir(t)
	root := filepath.Join(home, ".agents", "skills")
	writeBootstrapSkill(t, root, "tree:v0.1.6", "modified")
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	problem := a.bootstrapUpdate(renderer, home, []string{"codex"}, "", false)
	if problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("modified managed skill was accepted: %#v", problem)
	}
	data, err := os.ReadFile(filepath.Join(root, "agentctl-portable", "SKILL.md"))
	if err != nil || string(data) != "modified" {
		t.Fatalf("conflicting skill changed: %q (%v)", data, err)
	}
}

func TestBootstrapUpdateRefusesManagedCompatibilityDuplicate(t *testing.T) {
	home := testutil.TempDir(t)
	compat := filepath.Join(home, ".codex", "skills")
	oldSkill := []byte("old portable skill")
	writeManagedFixture(t, compat, oldSkill, "tree:v0.1.6")
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"codex"}, "", false); problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("managed compatibility duplicate was accepted: %#v", problem)
	}
	canonical := filepath.Join(home, ".agents", "skills", "agentctl-portable", "SKILL.md")
	if _, err := os.Stat(canonical); !os.IsNotExist(err) {
		t.Fatalf("canonical skill was unexpectedly installed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(compat, "agentctl-portable", "SKILL.md"))
	if err != nil || !bytes.Equal(data, oldSkill) {
		t.Fatalf("compatibility copy changed: %q (%v)", data, err)
	}
}

func TestBootstrapUpdateRejectsPartialMulticaInstall(t *testing.T) {
	home := testutil.TempDir(t)
	target := filepath.Join(home, "multica-skills")
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	problem := a.bootstrapUpdate(renderer, home, []string{"multica"}, target, false)
	if problem == nil || problem.Code != output.CodeCapabilityUnavailable {
		t.Fatalf("partial Multica install was accepted: %#v", problem)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("partial Multica target was created: %v", err)
	}
}

func TestBootstrapUpdateUpgradesHashBoundLegacyManifest(t *testing.T) {
	home := testutil.TempDir(t)
	root := filepath.Join(home, ".agents", "skills")
	oldSkill := []byte("old portable skill")
	writeManagedFixture(t, root, oldSkill, "tree:v0.1.6")
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"codex"}, "", false); problem != nil {
		t.Fatalf("legacy upgrade failed: %v", problem)
	}
	skill, err := portableasset.Skill()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "agentctl-portable", "SKILL.md"))
	if err != nil || !bytes.Equal(data, skill.Bytes) {
		t.Fatalf("legacy skill was not upgraded: %v", err)
	}
}

func TestBootstrapUpdateRefusesInvalidManagedMarker(t *testing.T) {
	home := testutil.TempDir(t)
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"codex"}, "", false); problem != nil {
		t.Fatal(problem)
	}
	markerPath := filepath.Join(home, ".agents", "skills", "agentctl-portable", bootstrapManagedMarkerName)
	invalid := []byte(`{"schema_version":1,"managed_by":"agentctl","skill_digest":"sha256:tampered"}`)
	if err := os.WriteFile(markerPath, invalid, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	problem := a.bootstrapUpdate(renderer, home, []string{"codex"}, "", false)
	if problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("invalid managed marker was adopted: %#v", problem)
	}
	data, err := os.ReadFile(markerPath)
	if err != nil || !bytes.Equal(data, invalid) {
		t.Fatalf("invalid marker changed: %q (%v)", data, err)
	}
}

func TestBootstrapUpdateRefusesInvalidManagedMarkerDuringUpgrade(t *testing.T) {
	home := testutil.TempDir(t)
	root := filepath.Join(home, ".agents", "skills")
	writeManagedFixture(t, root, []byte("old portable skill"), "tree:v0.1.6")
	markerPath := filepath.Join(root, "agentctl-portable", bootstrapManagedMarkerName)
	invalid := []byte(`{"schema_version":1,"managed_by":"agentctl","skill_digest":"sha256:tampered"}`)
	if err := os.WriteFile(markerPath, invalid, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	problem := a.bootstrapUpdate(renderer, home, []string{"codex"}, "", false)
	if problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("invalid managed marker allowed upgrade: %#v", problem)
	}
	data, err := os.ReadFile(markerPath)
	if err != nil || !bytes.Equal(data, invalid) {
		t.Fatalf("invalid marker changed during upgrade: %q (%v)", data, err)
	}
}

func TestBootstrapStatusMarksSkillOlderThanEmbeddedRelease(t *testing.T) {
	originalVersion := version
	embeddedSkill, err := portableasset.Skill()
	if err != nil {
		t.Fatal(err)
	}
	version = strings.TrimPrefix(embeddedSkill.Revision, "tree:")
	t.Cleanup(func() { version = originalVersion })
	home := testutil.TempDir(t)
	writeBootstrapSkill(t, filepath.Join(home, ".agents", "skills"), "tree:v0.2.5", "old portable skill")
	status := buildBootstrapStatus(home, []string{"codex"}, func(string) string { return "" })
	if status.Healthy || !containsString(status.Problems, "codex_outdated") {
		t.Fatalf("embedded-release drift was not reported: %#v", status)
	}
}

func TestBootstrapUpdateDoesNotInventMulticaRoot(t *testing.T) {
	home := testutil.TempDir(t)
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{}, "", false); problem != nil {
		t.Fatal(problem)
	}
	if _, err := os.Stat(filepath.Join(home, ".multica")); !os.IsNotExist(err) {
		t.Fatalf("bootstrap invented a Multica root: %v", err)
	}
}

func TestBootstrapInstructionPointerLifecycle(t *testing.T) {
	originalVersion := version
	version = "v0.3.11"
	t.Cleanup(func() { version = originalVersion })
	home := testutil.TempDir(t)
	instructionPath := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(instructionPath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "# Personal instructions\n\nKeep this prose unchanged.\n"
	if err := os.WriteFile(instructionPath, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"claude"}, "", true); problem != nil {
		t.Fatalf("dry-run failed: %v", problem)
	}
	data, err := os.ReadFile(instructionPath)
	if err != nil || string(data) != original {
		t.Fatalf("dry-run changed instruction file: %q (%v)", data, err)
	}
	if !strings.Contains(stdout.String(), `"state":"append"`) || !strings.Contains(stdout.String(), `"changed":true`) {
		t.Fatalf("dry-run did not report append: %s", stdout.String())
	}

	stdout.Reset()
	if problem := a.bootstrapUpdate(renderer, home, []string{"claude"}, "", false); problem != nil {
		t.Fatalf("append failed: %v", problem)
	}
	skill, err := portableasset.Skill()
	if err != nil {
		t.Fatal(err)
	}
	wantBlock := slimInstructionPointerBlockForTest()
	data, err = os.ReadFile(instructionPath)
	if err != nil || !strings.HasPrefix(string(data), original+"\n") || strings.Count(string(data), instructionPointerStart) != 1 || !strings.Contains(string(data), wantBlock) || strings.Contains(string(data), "sha256:") || strings.Contains(string(data), "agentctl-delegation-revision") {
		t.Fatalf("pointer append did not preserve prose: %q (%v)", data, err)
	}
	if info, err := os.Stat(instructionPath); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("instruction file mode changed: %v (%v)", info, err)
	}

	stdout.Reset()
	if problem := a.bootstrapUpdate(renderer, home, []string{"claude"}, "", false); problem != nil {
		t.Fatalf("idempotent update failed: %v", problem)
	}
	if !strings.Contains(stdout.String(), `"state":"noop"`) || strings.Contains(stdout.String(), `"changed":true`) {
		t.Fatalf("fresh pointer was not a no-op: %s", stdout.String())
	}

	stale := instructionPointerBlockWithBody(instructionPointerBodyForTest(), skill.Revision, skill.Digest)
	staleContent := "before\n\n" + stale + "\nafter\n"
	if err := os.WriteFile(instructionPath, []byte(staleContent), 0o640); err != nil {
		t.Fatal(err)
	}
	staleStatus := buildBootstrapStatus(home, []string{"claude"}, func(string) string { return "" })
	if !staleStatus.Healthy || staleStatus.Harnesses[0].InstructionPointer.State != "stale" {
		t.Fatalf("stale pointer was not reported without failing health: %#v", staleStatus)
	}
	stdout.Reset()
	if problem := a.bootstrapUpdate(renderer, home, []string{"claude"}, "", false); problem != nil {
		t.Fatalf("stale replacement failed: %v", problem)
	}
	data, err = os.ReadFile(instructionPath)
	want := "before\n\n" + wantBlock + "\nafter\n"
	if err != nil || string(data) != want {
		t.Fatalf("stale replacement changed surrounding prose: %q want %q (%v)", data, want, err)
	}
	status := buildBootstrapStatus(home, []string{"claude"}, func(string) string { return "" })
	if len(status.Harnesses) != 1 || status.Harnesses[0].InstructionPointer.State != "present" || status.Harnesses[0].InstructionPointer.Digest == "" || status.Harnesses[0].InstructionPointer.Revision != skill.Revision {
		t.Fatalf("fresh pointer status missing provenance: %#v", status.Harnesses)
	}
	statusJSON, err := json.Marshal(status)
	if err != nil || !strings.Contains(string(statusJSON), `"skill_digest":"`+skill.Digest+`"`) || !strings.Contains(string(statusJSON), `"skill_revision":"`+skill.Revision+`"`) || !strings.Contains(string(statusJSON), `"digest":"`+status.Harnesses[0].InstructionPointer.Digest+`"`) {
		t.Fatalf("status JSON missing pointer provenance: %s (%v)", statusJSON, err)
	}
}

func TestBootstrapInstructionPointerCreatesMissingFile(t *testing.T) {
	home := testutil.TempDir(t)
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"claude"}, "", false); problem != nil {
		t.Fatalf("update failed: %v", problem)
	}
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	data, err := os.ReadFile(path)
	if err != nil || string(data) != slimInstructionPointerBlockForTest() {
		t.Fatalf("missing instruction file was not created: %q (%v)", data, err)
	}
	if !strings.Contains(stdout.String(), `"state":"create"`) {
		t.Fatalf("create was not reported: %s", stdout.String())
	}
}

func TestBootstrapInstructionPointerRefusesDuplicateMarker(t *testing.T) {
	home := testutil.TempDir(t)
	path := filepath.Join(home, ".codex", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	duplicate := instructionPointerStart + "\n" + instructionPointerEnd + "\n" + instructionPointerStart + "\n" + instructionPointerEnd + "\n"
	if err := os.WriteFile(path, []byte(duplicate), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"codex"}, "", false)
	if problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("duplicate pointer was accepted: %#v", problem)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != duplicate {
		t.Fatalf("duplicate pointer changed: %q (%v)", data, err)
	}
	drifted := strings.Replace(slimInstructionPointerBlockForTest(), "go through", "bypass", 1)
	if err := os.WriteFile(path, []byte(drifted), 0o600); err != nil {
		t.Fatal(err)
	}
	problem = a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"codex"}, "", false)
	if problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("drifted pointer was accepted: %#v", problem)
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != drifted {
		t.Fatalf("drifted pointer changed: %q (%v)", data, err)
	}
}

func TestBootstrapStatusPointerMissingDoesNotFailHealth(t *testing.T) {
	originalVersion := version
	version = "v0.3.11"
	t.Cleanup(func() { version = originalVersion })
	home := testutil.TempDir(t)
	skill, err := portableasset.Skill()
	if err != nil {
		t.Fatal(err)
	}
	writeBootstrapSkill(t, filepath.Join(home, ".claude", "skills"), skill.Revision, string(skill.Bytes))
	writeExecutable(t, filepath.Join(home, ".local", "bin", "agentctl"))
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.WriteFile(path, []byte("existing instructions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := buildBootstrapStatus(home, []string{"claude"}, func(string) string { return "" })
	if !status.Healthy || len(status.Harnesses) != 1 || status.Harnesses[0].InstructionPointer.State != "missing" {
		t.Fatalf("missing pointer affected bootstrap health: %#v", status)
	}
	if !containsString(status.Problems, "claude_instruction_pointer_missing") {
		t.Fatalf("missing pointer was not reported: %#v", status.Problems)
	}
}

func TestBootstrapUnknownHarnessStillRejected(t *testing.T) {
	if _, problem := parseBootstrapHarnesses(testutil.TempDir(t), "unknown", "", func(string) string { return "" }); problem == nil || problem.Code != output.CodeUsage {
		t.Fatalf("unknown harness was accepted: %#v", problem)
	}
}

func writeBootstrapSkill(t *testing.T, root, revision, body string) {
	t.Helper()
	dir := filepath.Join(root, "agentctl-portable")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"revision":"` + revision + `"}`)
	if err := os.WriteFile(filepath.Join(dir, "revision-manifest.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeManagedFixture(t *testing.T, root string, skill []byte, revision string) {
	t.Helper()
	dir := filepath.Join(root, "agentctl-portable")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), skill, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(skill)
	manifest := `{"schema_version":1,"manifest_kind":"agentctl_distribution_revision","distribution_id":"agentctl-portable","revision":"` + revision + `","assets":[{"id":"portable-skill","sha256":"` + hex.EncodeToString(sum[:]) + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "revision-manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestBootstrapInstructionPointerSkipsOmpAgentDirectory(t *testing.T) {
	home := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	if problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"omp"}, "", false); problem != nil {
		t.Fatalf("omp agent directory blocked bootstrap: %v\n%s", problem, stdout.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".omp", "agent", "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("bootstrap created omp AGENTS.md: %v", err)
	}
}

func TestBootstrapInstructionPointerFollowsSoulSymlink(t *testing.T) {
	home := testutil.TempDir(t)
	target := filepath.Join(home, "shared", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "# Shared soul\n"
	if err := os.WriteFile(target, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".hermes", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	if problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"hermes"}, "", false); problem != nil {
		t.Fatalf("symlink soul blocked bootstrap: %v\n%s", problem, stdout.String())
	}
	data, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(data), instructionPointerStart) || !strings.HasPrefix(string(data), original) {
		t.Fatalf("symlink target not updated: %q (%v)", data, err)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("soul symlink was replaced: %v (%v)", info, err)
	}
}

func TestBootstrapInstructionPointerWritesCursorAgents(t *testing.T) {
	home := testutil.TempDir(t)
	path := filepath.Join(home, ".cursor", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---\nalwaysApply: true\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	if problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"cursor"}, "", false); problem != nil {
		t.Fatalf("cursor AGENTS.md update failed: %v\n%s", problem, stdout.String())
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), instructionPointerStart) {
		t.Fatalf("cursor pointer missing: %q (%v)", data, err)
	}
}

func TestBootstrapAdoptsDigestMatchingUnmanagedSkillAndWritesSoul(t *testing.T) {
	home := testutil.TempDir(t)
	skill, err := portableasset.Skill()
	if err != nil {
		t.Fatal(err)
	}
	writeBootstrapSkill(t, filepath.Join(home, ".hermes", "skills"), skill.Revision, string(skill.Bytes))
	soul := filepath.Join(home, ".hermes", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soul), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "You are a helpful assistant.\n"
	if err := os.WriteFile(soul, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"hermes"}, "", true); problem != nil {
		t.Fatalf("dry-run failed: %v\n%s", problem, stdout.String())
	}
	if !strings.Contains(stdout.String(), `"state":"adopt"`) || !strings.Contains(stdout.String(), `"state":"append"`) {
		t.Fatalf("dry-run did not report adopt and append: %s", stdout.String())
	}
	data, err := os.ReadFile(soul)
	if err != nil || string(data) != original {
		t.Fatalf("dry-run changed SOUL.md: %q (%v)", data, err)
	}
	stdout.Reset()
	if problem := a.bootstrapUpdate(renderer, home, []string{"hermes"}, "", false); problem != nil {
		t.Fatalf("update failed: %v\n%s", problem, stdout.String())
	}
	data, err = os.ReadFile(soul)
	if err != nil || !strings.HasPrefix(string(data), original) || !strings.Contains(string(data), slimInstructionPointerBlockForTest()) {
		t.Fatalf("SOUL.md pointer missing: %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".hermes", "skills", "agentctl-portable", bootstrapManagedMarkerName)); err != nil {
		t.Fatalf("matching skill was not adopted: %v", err)
	}
}

func TestBootstrapWritesPointerWhenSkillRootConflicts(t *testing.T) {
	home := testutil.TempDir(t)
	writeBootstrapSkill(t, filepath.Join(home, ".hermes", "skills"), "tree:v0.1.0", "third-party skill")
	soul := filepath.Join(home, ".hermes", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soul), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "You are a helpful assistant.\n"
	if err := os.WriteFile(soul, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"hermes"}, "", false)
	if problem == nil || problem.Code != output.CodeConflict {
		t.Fatalf("divergent skill was not a conflict: %#v", problem)
	}
	if _, ok := problem.Details["instruction_pointer_actions"]; !ok {
		t.Fatalf("conflict omitted pointer actions: %#v", problem.Details)
	}
	data, err := os.ReadFile(soul)
	if err != nil || !strings.HasPrefix(string(data), original) || !strings.Contains(string(data), instructionPointerStart) {
		t.Fatalf("conflicting skill skipped pointer write: %q (%v)", data, err)
	}
	skill, err := os.ReadFile(filepath.Join(home, ".hermes", "skills", "agentctl-portable", "SKILL.md"))
	if err != nil || string(skill) != "third-party skill" {
		t.Fatalf("divergent skill was clobbered: %q (%v)", skill, err)
	}
}

func TestBootstrapInstructionPointerRepairsTruncatedBlock(t *testing.T) {
	home := testutil.TempDir(t)
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	truncated := "keep me\n" + instructionPointerStart + "\npartial"
	if err := os.WriteFile(path, []byte(truncated), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := a.bootstrapUpdate(renderer, home, []string{"claude"}, "", false); problem != nil {
		t.Fatalf("truncated repair failed: %v\n%s", problem, stdout.String())
	}
	want := "keep me\n" + slimInstructionPointerBlockForTest()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("truncated repair content=%q want=%q (%v)", data, want, err)
	}
}

func TestBootstrapInstructionPointerRefusesDuplicateShippedBlocks(t *testing.T) {
	home := testutil.TempDir(t)
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	old := mustReadFile(t, filepath.Join("testdata", "instruction-pointer-v0.10.2.txt"))
	duplicate := "before\n" + string(old) + "mid\n" + string(old) + "after\n"
	if err := os.WriteFile(path, []byte(duplicate), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	for _, dryRun := range []bool{true, false} {
		stdout.Reset()
		problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"claude"}, "", dryRun)
		if problem == nil || problem.Code != output.CodeConflict {
			t.Fatalf("duplicate accepted with dryRun=%t: %#v", dryRun, problem)
		}
		if data := mustReadFile(t, path); string(data) != duplicate {
			t.Fatalf("duplicate pointer changed: %q", data)
		}
	}
}

func TestBootstrapInstructionPointerOptOut(t *testing.T) {
	home := testutil.TempDir(t)
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	configPath := filepath.Join(home, ".config", "agentctl", "config.json")
	cfg := config.Config{SchemaVersion: config.SchemaVersion, Bootstrap: &config.Bootstrap{InstructionPointers: "off"}}
	if err := config.Save(configPath, cfg, false); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	if problem := a.bootstrapUpdateOpts(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"claude"}, bootstrapUpdateOptions{ConfigPath: configPath}); problem != nil {
		t.Fatalf("opt-out update failed: %v\n%s", problem, stdout.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatalf("opt-out created instruction file: %v", err)
	}
	if !strings.Contains(stdout.String(), `"instruction_pointer_policy":"off"`) || !strings.Contains(stdout.String(), "instruction pointers disabled by config") {
		t.Fatalf("opt-out was not reported: %s", stdout.String())
	}
	stdout.Reset()
	if problem := a.bootstrapUpdateOpts(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"claude"}, bootstrapUpdateOptions{NoInstructionPointers: true}); problem != nil {
		t.Fatalf("flag opt-out failed: %v", problem)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatalf("flag opt-out created instruction file: %v", err)
	}
}

func TestBootstrapInstructionPointerInvalidConfigFailsClosed(t *testing.T) {
	home := testutil.TempDir(t)
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	configPath := filepath.Join(home, "config.json")
	if err := os.WriteFile(configPath, []byte(`{"schema_version":1,"bootstrap":{"instruction_pointers":"silent"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}}
	problem := a.bootstrapUpdateOpts(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"claude"}, bootstrapUpdateOptions{ConfigPath: configPath})
	if problem == nil || problem.Code != output.CodeUsage {
		t.Fatalf("invalid config was accepted: %#v", problem)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatalf("invalid config still created instruction file: %v", err)
	}
}

func TestBootstrapInstructionPointerCreatesCodexAgentsNotOverride(t *testing.T) {
	home := testutil.TempDir(t)
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	if problem := a.bootstrapUpdate(output.Renderer{Mode: output.JSON, Writer: &stdout}, home, []string{"codex"}, "", false); problem != nil {
		t.Fatalf("codex create failed: %v\n%s", problem, stdout.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "AGENTS.override.md")); !os.IsNotExist(err) {
		t.Fatalf("created override instead of AGENTS.md: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md"))
	if err != nil || string(data) != slimInstructionPointerBlockForTest() {
		t.Fatalf("codex AGENTS.md=%q (%v)", data, err)
	}
}

func instructionPointerBodyForTest() string {
	return "CLI agents (`cursor-agent`, `codex`, `omp`, and similar) go through `agentctl`. Kick off a new agent with `delegate` (`agentctl help delegate`); `run` is the expert exact-argv path and does not inject permission flags.\n" +
		"Do not manage native agent work with raw background shells; use `delegate --detach` for parent-independent native work, or `dispatch` for Multica-owned durable tasks. Collect with `await <exec-id> --content`.\n"
}

func slimInstructionPointerBlockForTest() string {
	return instructionPointerStart + "\n" + instructionPointerBodyForTest() + instructionPointerEnd + "\n"
}

func TestBootstrapUpgradesV0102InstructionPointers(t *testing.T) {
	old, err := os.ReadFile(filepath.Join("testdata", "instruction-pointer-v0.10.2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	home := testutil.TempDir(t)
	paths := []string{".claude/CLAUDE.md", ".codex/AGENTS.md", ".cursor/AGENTS.md", ".hermes/SOUL.md"}
	for _, relative := range paths {
		path := filepath.Join(home, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append([]byte("user prose\n"), old...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout bytes.Buffer
	a := &app{stdout: &stdout, stderr: &bytes.Buffer{}, getenv: func(string) string { return "" }}
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	harnesses := []string{"claude", "codex", "cursor", "hermes"}
	for _, step := range []struct {
		dryRun bool
		state  string
		body   string
	}{
		{true, "upgrade", string(old)},
		{false, "upgrade", slimInstructionPointerBlockForTest()},
		{true, "noop", slimInstructionPointerBlockForTest()},
	} {
		stdout.Reset()
		if problem := a.bootstrapUpdate(renderer, home, harnesses, "", step.dryRun); problem != nil {
			t.Fatalf("bootstrap update dryRun=%t failed: %v\n%s", step.dryRun, problem, stdout.String())
		}
		var doc struct {
			Result bootstrapUpdateResult `json:"result"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Result.InstructionPointers) != len(paths) {
			t.Fatalf("pointer actions: %#v", doc.Result.InstructionPointers)
		}
		for _, action := range doc.Result.InstructionPointers {
			if action.State != step.state {
				t.Fatalf("pointer action=%#v want %q", action, step.state)
			}
		}
		for _, relative := range paths {
			data := mustReadFile(t, filepath.Join(home, relative))
			want := "user prose\n" + step.body
			if string(data) != want {
				t.Fatalf("%s contents=%q want %q", relative, data, want)
			}
		}
	}
}

func TestShippedInstructionPointerRegistry(t *testing.T) {
	// Keep independent release fixtures: editing the current pointer body must
	// add a new entry, not replace a previous release's ownership proof.
	for _, test := range []struct {
		release string
		file    string
	}{
		{"pre-v0.6", "instruction-pointer-v0.5.0.txt"},
		{"v0.6.0-v0.10.2", "instruction-pointer-v0.10.2.txt"},
		{"v0.11.0", "instruction-pointer-v0.11.0.txt"},
	} {
		want := string(mustReadFile(t, filepath.Join("testdata", test.file)))
		found := false
		for _, shipped := range shippedInstructionPointerRevisions {
			if shipped.release == test.release {
				found = true
				got := instructionPointerStart + "\n" + shipped.body + instructionPointerEnd + "\n"
				if got != want {
					t.Fatalf("%s registry differs from released pointer", test.release)
				}
			}
		}
		if !found {
			t.Fatalf("missing shipped pointer revision %s", test.release)
		}
	}
	if current := shippedInstructionPointerRevisions[len(shippedInstructionPointerRevisions)-1].body; instructionPointerBody() != current {
		t.Fatal("current pointer must be the latest registered revision")
	}
}

func TestBootstrapRejectsModifiedV0102Pointer(t *testing.T) {
	old := string(mustReadFile(t, filepath.Join("testdata", "instruction-pointer-v0.10.2.txt")))
	for _, test := range []struct {
		name  string
		block string
	}{
		{"edited body", strings.Replace(old, "go through", "bypass", 1)},
		{"injected metadata", strings.Replace(old, instructionPointerEnd, instructionPointerMetadataPrefix+"unbound -->\n"+instructionPointerEnd, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := inspectInstructionPointerBytes("AGENTS.md", []byte(test.block), slimInstructionPointerBlockForTest())
			if got.State != "conflict" {
				t.Fatalf("modified pointer accepted: %#v", got)
			}
		})
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestBootstrapMigratesExactPreV06PointerButPreservesEdits(t *testing.T) {
	body := "CLI agents (`cursor-agent`, `codex`, `omp`, and similar) go through `agentctl`; load skill `agentctl-portable` or run `agentctl help run`.\nDo not manage native agent work with raw background shells; use `agentctl` foreground/background lifecycle and just-in-time help.\n"
	old := instructionPointerStart + "\n" + body + instructionPointerEnd + "\n"
	expected := instructionPointerBlock()
	for _, block := range []string{old, instructionPointerBlockWithBody(body, "tree:v0.5.0", "sha256:"+strings.Repeat("a", 64))} {
		got := inspectInstructionPointerBytes("AGENTS.md", []byte("user prefix\n"+block+"user suffix\n"), expected)
		if got.State != "stale" {
			t.Fatalf("known old body: %#v", got)
		}
	}
	edited := strings.Replace(old, "just-in-time help.", "custom user policy.", 1)
	if got := inspectInstructionPointerBytes("AGENTS.md", []byte(edited), expected); got.State != "conflict" {
		t.Fatalf("edited block incorrectly adopted: %#v", got)
	}
}

func TestBootstrapRecognizesReleasedForegroundOnlyPointer(t *testing.T) {
	old := mustReadFile(t, filepath.Join("testdata", "instruction-pointer-v0.11.0.txt"))
	action := inspectInstructionPointerBytes("AGENTS.md", old, slimInstructionPointerBlockForTest())
	if action.State != "stale" {
		t.Fatalf("released pointer should upgrade: %#v", action)
	}
}

func TestDetectAntigravityBootstrap(t *testing.T) {
	for _, mode := range []string{"path", "home_launcher", "cli_config", "shared_config"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			getenv := func(string) string { return "" }
			switch mode {
			case "path", "home_launcher":
				bin := filepath.Join(home, ".local", "bin")
				if mode == "path" {
					bin = t.TempDir()
					getenv = func(string) string { return bin }
				}
				if err := os.MkdirAll(bin, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "cli_config":
				if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "shared_config":
				if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			got := detectBootstrapHarnesses(home, getenv)
			if len(got) != 1 || got[0] != "antigravity" {
				t.Fatalf("detected harnesses=%v", got)
			}
		})
	}
}
