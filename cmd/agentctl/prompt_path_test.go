package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/output"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestPromptPathsResolveRootAliasesAndRejectEscapes(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "cwd-alias")
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "task.md"), []byte("private prompt"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "task.md"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(realRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(realRoot, "task.md"), filepath.Join(realRoot, "linked.md")); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"run", "delegate", "continue", "steer", "dispatch", "fanout"} {
		for _, test := range []struct {
			name, cwd, path string
			allowed         bool
		}{
			{"canonical_cwd_alias_prompt", realRoot, filepath.Join(alias, "task.md"), true},
			{"alias_cwd_canonical_prompt", alias, filepath.Join(realRoot, "task.md"), true},
			{"alias_cwd_absolute_prompt", alias, filepath.Join(alias, "task.md"), true},
			{"alias_cwd_relative_prompt", alias, "task.md", true},
			{"escaping_directory_link", alias, filepath.Join(alias, "escape", "task.md"), false},
			{"escaping_relative_directory_link", realRoot, filepath.Join("escape", "task.md"), false},
			{"symlink_leaf", realRoot, "linked.md", false},
		} {
			t.Run(command+"/"+test.name, func(t *testing.T) {
				a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
				payload, problem := a.loadPromptForCommand(command, runOptions{cwd: test.cwd, promptFile: test.path, promptDelivery: "argv"})
				if test.allowed {
					if problem != nil || payload == nil || string(payload.Bytes) != "private prompt" || payload.Path != filepath.Join(realRoot, "task.md") {
						t.Fatalf("payload=%+v problem=%v", payload, problem)
					}
				} else if problem == nil || problem.Code != output.CodeAuthorizationDenied || payload != nil {
					t.Fatalf("payload=%+v problem=%v", payload, problem)
				}
			})
		}
	}
}

func TestFanoutPromptCacheUsesCanonicalRootAliases(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "cwd-alias")
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(root, "task.md"), []byte("private prompt"), 0600); err != nil {
		t.Fatal(err)
	}
	a := testApp(&bytes.Buffer{}, &bytes.Buffer{})
	manifest := fanoutManifest{SchemaVersion: 1, PromptFile: filepath.Join(alias, "task.md"), Children: []fanoutChild{{PromptFile: filepath.Join(realRoot, "task.md")}}}
	prompts, shared, problem := a.loadFanoutPrompts(manifest, realRoot)
	if problem != nil {
		t.Fatal(problem)
	}
	if &prompts[0].Bytes[0] != &shared.Bytes[0] {
		t.Fatal("root aliases duplicated prompt storage")
	}
	if err := os.Symlink("task.md", filepath.Join(root, "linked.md")); err != nil {
		t.Fatal(err)
	}
	manifest.Children[0].PromptFile = filepath.Join(alias, "linked.md")
	if _, _, problem := a.loadFanoutPrompts(manifest, realRoot); problem == nil || problem.Code != output.CodeAuthorizationDenied {
		t.Fatalf("cached prompt bypassed symlink check: %v", problem)
	}
}

func TestDelegateAndContinuePromptFilesUnderAliasedCWD(t *testing.T) {
	f := newDelegateFixture(t, continueAgent)
	realRoot, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "cwd-alias")
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Skip(err)
	}
	for _, name := range []string{"task.md", "feedback.md"} {
		if err := os.WriteFile(filepath.Join(realRoot, name), []byte("private instruction"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, out := f.command(t, "", "delegate", "--cwd", alias, "--request-file", f.request, "--prompt-file", filepath.Join(alias, "task.md"), "--wait")
	if code != 0 {
		t.Fatalf("delegate: %d %s", code, out)
	}
	first := resultID(t, out)
	t.Chdir(alias)
	code, out = f.command(t, "", "continue", first, "--request-key", "aliased-follow-up", "--prompt-file", filepath.Join(alias, "feedback.md"), "--wait")
	if code != 0 {
		t.Fatalf("continue: %d %s", code, out)
	}
	second := resultID(t, out)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside.md"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "outside.md"), filepath.Join(alias, "escape.md")); err != nil {
		t.Fatal(err)
	}
	code, out = f.command(t, "", "continue", second, "--request-key", "escaping-follow-up", "--prompt-file", filepath.Join(alias, "escape.md"), "--wait")
	if code != 7 || f.launches(t) != 2 {
		t.Fatalf("escape: %d %s", code, out)
	}
}

func TestDelegateReadsPromptFileOutsideWorkingRoot(t *testing.T) {
	f := newDelegateFixture(t, delegateSuccessScript)
	scratch := testutil.TempDir(t)
	prompt := filepath.Join(scratch, "task.md")
	if err := os.WriteFile(prompt, []byte("external prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(f.root, "work")
	for _, dir := range []string{work, filepath.Join(scratch, "sub")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		filepath.Join(scratch, "linked.md"): prompt,
		filepath.Join(scratch, "alias"):     scratch,
		filepath.Join(work, "escape"):       scratch,
		filepath.Join(scratch, "through"):   work,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	relative, err := filepath.Rel(work, prompt)
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(extra ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		a := testApp(&stdout, &stderr)
		a.stdin = strings.NewReader("external prompt")
		code := a.run(context.Background(), append([]string{"--config", f.config, "--journal", f.journal, "delegate", "--cwd", work, "--request-file", f.request}, extra...))
		return code, stdout.String()
	}
	for _, tt := range []struct {
		name, path string
		code       int
	}{
		{"absolute", prompt, 0},
		{"relative", relative, 0},
		{"external_directory_alias", filepath.Join(scratch, "alias", "task.md"), 0},
		{"symlink_file", filepath.Join(scratch, "linked.md"), 7},
		{"directory", filepath.Join(scratch, "sub"), 7},
		{"link_out_of_root", filepath.Join(work, "escape", "task.md"), 7},
		{"link_into_and_out_of_root", filepath.Join(scratch, "through", "escape", "task.md"), 7},
		{"missing", filepath.Join(scratch, "missing.md"), 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if code, out := invoke("--prompt-file", tt.path, "--plan"); code != tt.code {
				t.Fatalf("code=%d want %d: %s", code, tt.code, out)
			}
		})
	}
	if code, out := invoke("--prompt-file", prompt, "--wait", "--content"); code != 0 || !strings.Contains(out, "verified answer") {
		t.Fatalf("launch: code=%d %s", code, out)
	}
	// The prompt source is not part of replay identity.
	if code, out := invoke("--prompt-stdin", "--wait"); code != 0 || !strings.Contains(out, `"reused":true`) {
		t.Fatalf("stdin replay: code=%d %s", code, out)
	}
	launches, err := os.ReadFile(f.count)
	if err != nil || strings.Count(string(launches), "launch") != 1 {
		t.Fatalf("launches=%q err=%v", launches, err)
	}
}
