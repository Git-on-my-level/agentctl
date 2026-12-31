package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/store"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestDiscoverGitWorkspaceDistinguishesLinkedWorktreesAndOperations(t *testing.T) {
	repository := initWorkspaceRepository(t)
	siblingRoot := testutil.TempDir(t)
	t.Setenv("OMI_GIT_WRAPPER_ENV", filepath.Join(testutil.TempDir(t), "missing-wrapper-env"))
	t.Setenv("OMI_WORKTREES", siblingRoot)
	sibling := filepath.Join(siblingRoot, "sibling")
	runGit(t, repository, "worktree", "add", "-b", "sibling", sibling)

	rootWorkspace, err := discoverGitWorkspace(context.Background(), repository)
	if err != nil {
		t.Fatal(err)
	}
	siblingWorkspace, err := discoverGitWorkspace(context.Background(), sibling)
	if err != nil {
		t.Fatal(err)
	}
	if rootWorkspace.GitCommonDir != siblingWorkspace.GitCommonDir {
		t.Fatalf("linked worktrees have different common dirs: root=%s sibling=%s", rootWorkspace.GitCommonDir, siblingWorkspace.GitCommonDir)
	}
	if rootWorkspace.GitDir == siblingWorkspace.GitDir {
		t.Fatalf("linked worktrees share git dir: %s", rootWorkspace.GitDir)
	}
	if rootWorkspace.HeadOID == "" || siblingWorkspace.HeadRef != "refs/heads/sibling" {
		t.Fatalf("missing HEAD provenance: root=%+v sibling=%+v", rootWorkspace, siblingWorkspace)
	}
	if err := os.Mkdir(filepath.Join(siblingWorkspace.GitDir, "rebase-merge"), 0o700); err != nil {
		t.Fatal(err)
	}
	duringRebase, err := discoverGitWorkspace(context.Background(), sibling)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(duringRebase.OperationRefs, []string{"rebase"}) {
		t.Fatalf("operation refs=%v", duringRebase.OperationRefs)
	}
}

func TestDirectRunCapturesWorkspaceProvenance(t *testing.T) {
	repository := initWorkspaceRepository(t)
	journalRoot := testutil.TempDir(t)
	if err := os.Chmod(journalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(journalRoot, "journal.db")
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	code := a.run(context.Background(), []string{"--journal", journalPath, "run", "--cwd", repository, "--adapter", "generic-process", "--allow-missing-result", "--", "/bin/echo", "done"})
	if code != 0 {
		t.Fatalf("run exit=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var document struct {
		Result model.Execution `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document.Result.Workspace != nil {
		t.Fatalf("ordinary run output leaked local workspace paths: %s", stdout.String())
	}
	journal, err := store.Open(journalPath, store.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := journal.GetExecution(context.Background(), document.Result.ID)
	_ = journal.Close()
	if err != nil {
		t.Fatal(err)
	}
	if stored.Workspace == nil || stored.CWD == nil || *stored.CWD != repository || stored.Repository == nil || *stored.Repository != repository {
		t.Fatalf("cwd/repository provenance mismatch: %+v", stored)
	}
}

func TestWorkspaceOwnersIsNonExclusiveAndLegacyRowsAreVisible(t *testing.T) {
	repository := initWorkspaceRepository(t)
	workspace, err := discoverGitWorkspace(context.Background(), repository)
	if err != nil {
		t.Fatal(err)
	}
	journalRoot := testutil.TempDir(t)
	if err := os.Chmod(journalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(journalRoot, "journal.db")
	journal, err := store.Open(journalPath, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	active, _, err := journal.CreateExecution(context.Background(), workspaceTestExecution(now, workspace), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := journal.CreateExecution(context.Background(), workspaceTestExecution(now.Add(time.Second), nil), contracts.MutationKey{}); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"--journal", journalPath, "workspace", "owners", "--path", repository}); code != 0 {
		t.Fatalf("owners exit=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var document struct {
		Result workspaceOwnersDocument `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	result := document.Result
	if result.Exclusive || result.OwnershipSemantics != "nonterminal_execution_launch_provenance" {
		t.Fatalf("ownership semantics overclaim: %+v", result)
	}
	if len(result.Owners) != 1 || result.Owners[0].ExecutionID != active.ID {
		t.Fatalf("owners=%+v want=%s", result.Owners, active.ID)
	}
	if result.UnattributedNonterminalCount != 1 || result.EvidenceComplete {
		t.Fatalf("legacy coverage was hidden: %+v", result)
	}
}

func workspaceTestExecution(now time.Time, workspace *model.WorkspaceIdentity) model.Execution {
	return model.Execution{
		Authority:      model.AuthorityNative,
		Adapter:        "generic-process",
		Mode:           model.ModeDirect,
		Acquisition:    model.AcquisitionLaunched,
		State:          model.StateRunning,
		Liveness:       model.LivenessAlive,
		SourceBindings: []model.SourceBinding{},
		Capabilities: model.CapabilitySnapshot{
			NegotiatedAt:   now,
			AdapterVersion: "test",
			Items:          []model.CapabilityItem{},
		},
		Workspace: workspace,
		Observation: model.Observation{
			Source:     model.ObservationNativeStream,
			Integrity:  model.IntegrityVerified,
			ObservedAt: now,
		},
	}
}

func initWorkspaceRepository(t *testing.T) string {
	t.Helper()
	repository := filepath.Join(testutil.TempDir(t), "repository")
	if err := os.Mkdir(repository, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "init", "--initial-branch=main")
	runGit(t, repository, "config", "user.name", "Agentctl Test")
	runGit(t, repository, "config", "user.email", "agentctl@example.invalid")
	if err := os.WriteFile(filepath.Join(repository, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "add", "README.md")
	runGit(t, repository, "commit", "-m", "fixture")
	resolved, err := filepath.EvalSymlinks(repository)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func runGit(t *testing.T, cwd string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", cwd}, args...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, output)
	}
}

// TestWorkspaceGroupAndSubcommandAgreeInHelp keeps the self-description honest:
// the command surface listed by `agentctl help` must be runnable as listed. The
// bare group is not a command, so the concrete subcommand has to appear the way
// `bootstrap update` and `data cleanup` do.
func TestWorkspaceGroupAndSubcommandAgreeInHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"help", "--all", "--json"}); code != 0 {
		t.Fatalf("help exit=%d output=%s", code, stdout.String())
	}
	var document struct {
		Result struct {
			Commands []map[string]any `json:"commands"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	summaries := map[string]string{}
	for _, command := range document.Result.Commands {
		summaries[command["name"].(string)] = command["summary"].(string)
	}
	owners, listed := summaries["workspace owners"]
	if !listed {
		t.Fatalf("help omitted the runnable workspace subcommand: %v", summaries)
	}
	if group := summaries["workspace"]; group == owners {
		t.Fatalf("the workspace group still claims the owners contract: %q", group)
	}

	stdout.Reset()
	if code := a.run(context.Background(), []string{"--output", "json", "workspace"}); code != 2 {
		t.Fatalf("bare workspace exit=%d output=%s", code, stdout.String())
	}
	var usage struct {
		Error struct {
			Code        string              `json:"code"`
			NextActions []output.NextAction `json:"next_actions"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &usage); err != nil {
		t.Fatal(err)
	}
	if usage.Error.Code != "usage" {
		t.Fatalf("bare workspace error=%s", stdout.String())
	}
	recovered := false
	for _, action := range usage.Error.NextActions {
		if len(action.Argv) >= 3 && action.Argv[1] == "workspace" && action.Argv[2] == "owners" {
			recovered = true
		}
	}
	if !recovered {
		t.Fatalf("bare workspace offered no recovery: %#v", usage.Error.NextActions)
	}

	stdout.Reset()
	if code := a.run(context.Background(), []string{"--output", "json", "help", "workspace", "owners"}); code != 0 {
		t.Fatalf("help workspace owners exit=%d output=%s", code, stdout.String())
	}
	var topic struct {
		Result commandHelp `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &topic); err != nil {
		t.Fatal(err)
	}
	if topic.Result.Name != "workspace owners" {
		t.Fatalf("help topic=%#v", topic.Result)
	}
}

func TestCodexWorktreePlan(t *testing.T) {
	repo := initWorkspaceRepository(t)
	root := testutil.TempDir(t)
	t.Setenv("OMI_GIT_WRAPPER_ENV", filepath.Join(root, "missing-wrapper-env"))
	t.Setenv("OMI_WORKTREES", root)
	linked := filepath.Join(root, "linked dir")
	runGit(t, repo, "worktree", "add", "--detach", linked)
	sub := filepath.Join(linked, "nested")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	f := recoveryFixture(t, "")
	common := filepath.Join(repo, ".git")
	for _, tc := range []struct {
		cwd, access, sandbox, permissions string
		dirs                              []string
	}{
		{repo, "coding", "workspace-write", "constrained", nil},
		{linked, "read_only", "read-only", "read_only", nil},
		{sub, "coding", "workspace-write", "constrained", []string{common}},
	} {
		f.selectRequest(t, `{"family":"sol","settings":{"access":"`+tc.access+`"}}`)
		code, raw := f.command(t, "task", "delegate", "--cwd", tc.cwd, "--request-file", f.request, "--prompt-stdin", "--plan")
		var plan struct {
			Result struct {
				Native struct {
					Argv        []string
					Permissions string
				}
			}
		}
		if err := json.Unmarshal([]byte(raw), &plan); code != 0 || err != nil {
			t.Fatalf("plan %d: %s %v", code, raw, err)
		}
		native := plan.Result.Native
		var dirs []string
		var sandbox string
		for i, arg := range native.Argv {
			switch arg {
			case "--add-dir":
				dirs = append(dirs, native.Argv[i+1])
			case "--sandbox":
				sandbox = native.Argv[i+1]
			}
		}
		if !reflect.DeepEqual(dirs, tc.dirs) || sandbox != tc.sandbox || native.Permissions != tc.permissions {
			t.Fatalf("plan for %+v: %+v", tc, native)
		}
	}
	if _, err := os.Stat(f.journal); !os.IsNotExist(err) {
		t.Fatal("plan created journal")
	}
	// Relocate the per-worktree metadata outside the common directory.
	ws, err := discoverGitWorkspace(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("inherited Git environment", func(t *testing.T) {
		t.Setenv("GIT_WORK_TREE", linked)
		t.Setenv("GIT_DIR", ws.GitDir)
		if got := codexWorktreeFlags(t.Context(), repo); len(got) != 0 {
			t.Fatalf("unrelated checkout granted %q", got)
		}
	})
	external := filepath.Join(root, "metadata")
	if err := os.Rename(ws.GitDir, external); err != nil {
		t.Fatal(err)
	}
	writeFanoutTestFile(t, external, "commondir", common+"\n", 0600)
	writeFanoutTestFile(t, linked, ".git", "gitdir: ../metadata\n", 0600)
	if got := codexWorktreeFlags(t.Context(), sub); !reflect.DeepEqual(got, []string{"--add-dir", common, "--add-dir", external}) {
		t.Fatalf("external gitdir: %q", got)
	}
	writeFanoutTestFile(t, external, "gitdir", filepath.Join(repo, ".git")+"\n", 0600)
	if got := codexWorktreeFlags(t.Context(), sub); len(got) != 0 {
		t.Fatalf("mismatched backlink granted %q", got)
	}
}
