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

	"github.com/Git-on-my-level/agentctl/internal/config"
	"github.com/Git-on-my-level/agentctl/internal/skillpack"
)

type pruneCLI struct {
	t          *testing.T
	app        *app
	stdout     *bytes.Buffer
	configPath string
	home       string
}

func (c pruneCLI) run(want int, args ...string) string {
	c.t.Helper()
	c.stdout.Reset()
	if code := c.app.run(context.Background(), append([]string{"--config", c.configPath, "skills"}, append(args, "--home", c.home)...)); code != want {
		c.t.Fatalf("skills %v exit=%d want=%d output=%s", args, code, want, c.stdout.String())
	}
	return c.stdout.String()
}

// retiredSkillCLI installs test-skill and then publishes its retirement.
func retiredSkillCLI(t *testing.T, policy string) pruneCLI {
	t.Helper()
	configPath, home := configuredSkillSource(t)
	t.Setenv("HOME", home)
	var stdout, stderr bytes.Buffer
	cli := pruneCLI{t: t, app: testApp(&stdout, &stderr), stdout: &stdout, configPath: configPath, home: home}
	cli.run(0, "reconcile")
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	hub := cfg.Skills.Source.Remote
	if policy != cfg.Skills.UpdatePolicy {
		cfg.Skills.UpdatePolicy = policy
		if err := config.Save(configPath, cfg, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hub, "manifests", "fleet-core.json"), []byte(`{"schema_version":1,"skills":[],"retired":[{"name":"test-skill","since":"2026-11-19","reason":"replaced"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, hub, "-c", "user.name=Agentctl Test", "-c", "user.email=agentctl@example.test", "commit", "--quiet", "-am", "retire")
	return cli
}

func TestSkillsPrunePlanApplyAndDoctorFinding(t *testing.T) {
	cli := retiredSkillCLI(t, "manual")
	installed := filepath.Join(cli.home, ".agents", "skills", "test-skill")
	// The manual policy reports the retired copy but never moves it.
	if out := cli.run(0, "update"); strings.Contains(out, `"pruned"`) {
		t.Fatalf("manual policy pruned: %s", out)
	}
	if out := cli.run(0, "doctor"); !strings.Contains(out, `"retired_installed"`) || !strings.Contains(out, `"healthy":false`) || !strings.Contains(out, `"prune","--plan"`) {
		t.Fatalf("doctor omitted the finding: %s", out)
	}
	var plan struct {
		Result      skillpack.PruneReport `json:"result"`
		NextActions []struct {
			Argv []string `json:"argv"`
		} `json:"next_actions"`
	}
	if err := json.Unmarshal([]byte(cli.run(0, "prune")), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Result.Clean != 1 || plan.Result.Applied || len(plan.NextActions) != 1 {
		t.Fatalf("plan: %+v", plan)
	}
	if _, err := os.Stat(installed); err != nil {
		t.Fatal(err)
	}

	cli.run(2, "prune", "--apply")
	cli.run(2, "prune", "--plan", "--apply", "--expected-digest", plan.Result.Digest)
	cli.run(2, "prune", "--expected-digest", plan.Result.Digest)
	cli.run(2, "prune", "--harness", "multica")
	if out := cli.run(8, "prune", "--apply", "--expected-digest", "sha256:stale"); !strings.Contains(out, `"reason":"digest_mismatch"`) || !strings.Contains(out, plan.Result.Digest) {
		t.Fatalf("mismatch detail: %s", out)
	}

	// The suggested command must work exactly as printed.
	cli.stdout.Reset()
	if code := cli.app.run(context.Background(), append([]string{"--config", cli.configPath}, plan.NextActions[0].Argv[1:]...)); code != 0 || !strings.Contains(cli.stdout.String(), `"reason":"pruned"`) {
		t.Fatalf("apply exit=%d output=%s", code, cli.stdout.String())
	}
	if _, err := os.Stat(installed); !os.IsNotExist(err) {
		t.Fatalf("clean copy still installed: %v", err)
	}
	if out := cli.run(0, "prune", "--apply", "--expected-digest", plan.Result.Digest); !strings.Contains(out, `"reason":"already_applied"`) {
		t.Fatalf("retry: %s", out)
	}
	if out := cli.run(0, "doctor"); strings.Contains(out, `"retired_installed"`) || !strings.Contains(out, `"healthy":true`) {
		t.Fatalf("doctor still reports a pruned skill: %s", out)
	}
}

func TestSkillsAutoCleanRecordsPrunedRetiredSkill(t *testing.T) {
	for name, worker := range map[string]bool{"worker": true, "explicit": false} {
		t.Run(name, func(t *testing.T) {
			cli := retiredSkillCLI(t, "auto-clean")
			if worker {
				tomorrow := time.Now().Add(24 * time.Hour)
				cli.app.now = func() time.Time { return tomorrow }
				if _, err := cli.app.updateSkillsAutoClean(context.Background(), common{configPath: cli.configPath}, false); err != nil {
					t.Fatal(err)
				}
			} else if out := cli.run(0, "update"); !strings.Contains(out, `"pruned":[{"skill":"test-skill"`) {
				t.Fatalf("update omitted the prune: %s", out)
			}
			attempt, err := skillpack.ReadUpdateAttempt(cli.home)
			if err != nil || attempt == nil || !attempt.Succeeded || len(attempt.Pruned) != 1 || attempt.Pruned[0].Skill != "test-skill" {
				t.Fatalf("record: %+v %v", attempt, err)
			}
			if _, err := os.Stat(filepath.Join(attempt.Pruned[0].BackupPath, "SKILL.md")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSkillsPrunePreservesDriftWithWorkingReviewAction(t *testing.T) {
	cli := retiredSkillCLI(t, "auto-clean")
	skillFile := filepath.Join(cli.home, ".agents", "skills", "test-skill", "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli.run(0, "update")
	if data, _ := os.ReadFile(skillFile); string(data) != "local\n" {
		t.Fatalf("drifted copy changed: %q", data)
	}
	if out := cli.run(0, "prune", "--plan"); !strings.Contains(out, `["agentctl","skills","diff","test-skill","--harness","codex"]`) || strings.Contains(out, `"--apply"`) {
		t.Fatalf("drift actions: %s", out)
	}
	if out := cli.run(0, "diff", "test-skill", "--harness", "codex"); !strings.Contains(out, `"state":"modified"`) {
		t.Fatalf("diff: %s", out)
	}
}
