package skillpack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
)

const backupStampLayout = "20060102T150405Z"

// skillBackupRoot is shared by restore and prune.
func skillBackupRoot(home string) string {
	return filepath.Join(home, ".local", "share", "agentctl", "skill-backups")
}

type DriftFile struct {
	Path        string `json:"path"`
	State       string `json:"state"`
	HubSHA256   string `json:"hub_sha256,omitempty"`
	LocalSHA256 string `json:"local_sha256,omitempty"`
	HubBytes    int    `json:"hub_bytes,omitempty"`
	LocalBytes  int    `json:"local_bytes,omitempty"`
}

type DriftReview struct {
	Skill       string      `json:"skill"`
	Harnesses   []string    `json:"harnesses"`
	Destination string      `json:"destination"`
	State       string      `json:"state"`
	Reason      string      `json:"reason"`
	Files       []DriftFile `json:"files"`
}

type DriftRestore struct {
	Review     DriftReview `json:"review"`
	BackupPath string      `json:"backup_path,omitempty"`
	Applied    bool        `json:"applied"`
}

type DriftProposal struct {
	Review       DriftReview `json:"review"`
	WorktreePath string      `json:"worktree_path,omitempty"`
	Branch       string      `json:"branch,omitempty"`
	Applied      bool        `json:"applied"`
}

func ReviewDrift(options Options, name, harness string) (DriftReview, error) {
	target, err := resolveDrift(context.Background(), options, name, harness)
	if err != nil {
		return DriftReview{}, err
	}
	action, skill := target.action, target.skill
	local, _, err := readInstalledTree(action.Destination)
	if err != nil {
		return DriftReview{}, err
	}
	return DriftReview{Skill: name, Harnesses: action.Harnesses, Destination: action.Destination, State: action.State, Reason: action.Reason, Files: compareAssets(skill.Assets, local)}, nil
}

func RestoreDrift(options Options, name, harness string, apply bool, now time.Time) (DriftRestore, error) {
	target, err := resolveDrift(context.Background(), options, name, harness)
	if err != nil {
		return DriftRestore{}, err
	}
	action, skill := target.action, target.skill
	local, _, err := readInstalledTree(action.Destination)
	if err != nil {
		return DriftRestore{}, err
	}
	review := DriftReview{Skill: name, Harnesses: action.Harnesses, Destination: action.Destination, State: action.State, Reason: action.Reason, Files: compareAssets(skill.Assets, local)}
	result := DriftRestore{Review: review}
	if !apply {
		return result, nil
	}
	lock, err := acquireLock(options.Home)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	// Re-resolve under the mutation lock so a concurrent local edit cannot be
	// overwritten based on stale review evidence.
	target, err = resolveDrift(context.Background(), options, name, harness)
	if err != nil {
		return result, err
	}
	action, skill = target.action, target.skill
	backupRoot := filepath.Join(skillBackupRoot(options.Home), now.UTC().Format(backupStampLayout), strings.Join(action.Harnesses, "+"), name)
	if _, err := os.Lstat(backupRoot); err == nil {
		return result, fmt.Errorf("%w: backup destination already exists", ErrConflict)
	} else if !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if err := copyInstalledTree(action.Destination, backupRoot); err != nil {
		return result, err
	}
	if err := writeSkill(action.Destination, skill, target.markerHarnesses, target.source, target.manifestDigest); err != nil {
		return result, err
	}
	result.BackupPath, result.Applied = backupRoot, true
	return result, nil
}

func ProposeDrift(ctx context.Context, git config.SourceGit, options Options, name, harness string, apply bool, now time.Time) (DriftProposal, error) {
	if options.Git == nil {
		options.Git = git
	}
	target, err := resolveDrift(ctx, options, name, harness)
	if err != nil {
		return DriftProposal{}, err
	}
	action, skill := target.action, target.skill
	local, _, err := readInstalledTree(action.Destination)
	if err != nil {
		return DriftProposal{}, err
	}
	review := DriftReview{Skill: name, Harnesses: action.Harnesses, Destination: action.Destination, State: action.State, Reason: action.Reason, Files: compareAssets(skill.Assets, local)}
	result := DriftProposal{Review: review}
	if !apply {
		return result, nil
	}
	lock, err := acquireLock(options.Home)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if git == nil {
		git = config.NativeSourceGit{}
	}
	stamp := now.UTC().Format("20060102-150405")
	branch := "agentctl/skill-" + name + "-" + stamp
	proposalBase := strings.TrimSpace(options.ProposalRoot)
	if proposalBase == "" {
		proposalBase = filepath.Join(options.Home, ".local", "share", "agentctl", "skill-proposals")
	}
	if !filepath.IsAbs(proposalBase) {
		return result, fmt.Errorf("%w: proposal root must be absolute", ErrInvalidInput)
	}
	proposalRoot := filepath.Join(filepath.Clean(proposalBase), name+"-"+stamp)
	if err := os.MkdirAll(filepath.Dir(proposalRoot), 0o700); err != nil {
		return result, err
	}
	if _, err := git.Run(ctx, options.Source.RepositoryRoot, "worktree", "add", "-b", branch, proposalRoot, options.Source.Commit); err != nil {
		return result, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_, _ = git.Run(context.Background(), options.Source.RepositoryRoot, "worktree", "remove", "--force", proposalRoot)
			_, _ = git.Run(context.Background(), options.Source.RepositoryRoot, "branch", "-D", branch)
		}
	}()
	proposed := filepath.Join(proposalRoot, filepath.FromSlash(skill.Path))
	if err := os.RemoveAll(proposed); err != nil {
		return result, err
	}
	if err := copyInstalledTree(action.Destination, proposed); err != nil {
		return result, err
	}
	if _, _, _, _, err := load(Source{RepositoryRoot: proposalRoot, Remote: options.Source.Remote, Commit: options.Source.Commit, ManifestPath: options.Source.ManifestPath}); err != nil {
		return result, fmt.Errorf("validate proposal: %w", err)
	}
	cleanup = false
	result.WorktreePath, result.Branch, result.Applied = proposalRoot, branch, true
	return result, nil
}

// driftTarget is one drifted copy with the reviewed content and provenance it
// is compared with and restored to.
type driftTarget struct {
	action          Action
	skill           preparedSkill
	source          Source
	manifestDigest  string
	markerHarnesses []string
}

func resolveDrift(ctx context.Context, options Options, name, harness string) (driftTarget, error) {
	if !skillNamePattern.MatchString(name) {
		return driftTarget{}, fmt.Errorf("%w: invalid skill name", ErrInvalidInput)
	}
	report, err := Plan(options)
	if err != nil {
		return driftTarget{}, err
	}
	var matches []Action
	for _, action := range report.Actions {
		if action.Skill != name || action.State != "drifted" {
			continue
		}
		if harness != "" && !containsString(action.Harnesses, harness) {
			continue
		}
		matches = append(matches, action)
	}
	if len(matches) == 0 {
		return resolveUnselectedDrift(ctx, options, name, harness)
	}
	if len(matches) != 1 {
		return driftTarget{}, fmt.Errorf("%w: skill %q is drifted in multiple roots; select --harness", ErrConflict, name)
	}
	_, _, _, prepared, err := load(options.Source)
	if err != nil {
		return driftTarget{}, err
	}
	for _, skill := range prepared {
		if skill.Name == name {
			return driftTarget{action: matches[0], skill: skill, source: options.Source, manifestDigest: report.ManifestSHA256, markerHarnesses: matches[0].Harnesses}, nil
		}
	}
	return driftTarget{}, errors.New("skill missing from prepared pack")
}

// resolveUnselectedDrift handles a drifted copy whose skill was retired or left
// the selection. The pinned tree no longer has to contain it, so the baseline
// is the revision its marker records. Restoring that baseline makes the copy
// clean, and the next prune plan can then move it.
func resolveUnselectedDrift(ctx context.Context, options Options, name, harness string) (driftTarget, error) {
	options.PruneHarnesses = nil
	report, err := planPrune(options)
	if err != nil {
		return driftTarget{}, err
	}
	var matches []PruneEntry
	for _, entry := range report.Entries {
		if entry.Skill == name && entry.State == PruneDrifted && (harness == "" || containsString(entry.Harnesses, harness)) {
			matches = append(matches, entry)
		}
	}
	if len(matches) == 0 {
		return driftTarget{}, fmt.Errorf("%w: skill %q has no matching managed drift", ErrConflict, name)
	}
	if len(matches) != 1 {
		paths := make([]string, 0, len(matches))
		for _, entry := range matches {
			paths = append(paths, entry.Destination)
		}
		return driftTarget{}, fmt.Errorf("%w: skill %q is drifted in multiple places (%s); select --harness", ErrConflict, name, strings.Join(paths, ", "))
	}
	entry := matches[0]
	skill, err := loadRecordedSkill(ctx, options, entry.marker)
	if err != nil {
		return driftTarget{}, err
	}
	return driftTarget{
		action: Action{Skill: name, Harnesses: entry.Harnesses, Destination: entry.Destination, State: entry.State, Reason: entry.Reason, Digest: skill.Digest},
		skill:  skill, source: Source{Remote: entry.marker.SourceRemote, Commit: entry.marker.SourceCommit},
		manifestDigest: entry.marker.ManifestSHA256, markerHarnesses: entry.marker.Harnesses,
	}, nil
}

// loadRecordedSkill reads the marker's revision from the pinned checkout's
// local object store, without network access. Only a tree whose digest equals
// the marker's is accepted, so the directory name is a hint and not a proof.
func loadRecordedSkill(ctx context.Context, options Options, recorded marker) (preparedSkill, error) {
	unavailable := func(cause string) (preparedSkill, error) {
		return preparedSkill{}, fmt.Errorf("%w: reviewed content of skill %q at commit %q is not available in the Skill Hub checkout: %s", ErrConflict, recorded.Skill, recorded.SourceCommit, cause)
	}
	if !commitPattern.MatchString(recorded.SourceCommit) {
		return unavailable("marker records no full commit")
	}
	git := options.Git
	if git == nil {
		git = config.NativeSourceGit{}
	}
	root := options.Source.RepositoryRoot
	listing, err := git.Run(ctx, root, "ls-tree", "-r", "-z", "--full-tree", recorded.SourceCommit)
	if err != nil {
		return unavailable(err.Error())
	}
	type blob struct{ mode, object, path string }
	var blobs []blob
	for _, line := range strings.Split(string(listing), "\x00") {
		header, path, found := strings.Cut(line, "\t")
		fields := strings.Fields(header)
		if found && len(fields) == 3 {
			blobs = append(blobs, blob{mode: fields[0], object: fields[2], path: path})
		}
	}
	for _, candidate := range blobs {
		if !strings.HasSuffix("/"+candidate.path, "/"+recorded.Skill+"/SKILL.md") {
			continue
		}
		directory := strings.TrimSuffix(candidate.path, "/SKILL.md")
		assets, total, valid := []fileAsset{}, 0, true
		for _, file := range blobs {
			relative, inside := strings.CutPrefix(file.path, directory+"/")
			if !inside {
				continue
			}
			if (file.mode != "100644" && file.mode != "100755") || len(assets) >= maxSkillFiles {
				valid = false
				break
			}
			data, err := git.Run(ctx, root, "cat-file", "blob", file.object)
			if err != nil {
				return unavailable(err.Error())
			}
			if total += len(data); total > maxSkillBytes {
				valid = false
				break
			}
			mode := fs.FileMode(0o600)
			if file.mode == "100755" {
				mode = 0o700
			}
			assets = append(assets, fileAsset{Path: relative, Mode: mode, Data: data})
		}
		sort.Slice(assets, func(i, j int) bool { return assets[i].Path < assets[j].Path })
		if valid && digestAssets(assets) == recorded.ContentSHA256 {
			return preparedSkill{Skill: Skill{Name: recorded.Skill, Path: directory}, Assets: assets, Digest: recorded.ContentSHA256}, nil
		}
	}
	return unavailable("no tree matches the marker's content digest")
}

func compareAssets(hub, local []fileAsset) []DriftFile {
	hubMap, localMap := map[string]fileAsset{}, map[string]fileAsset{}
	for _, asset := range hub {
		hubMap[asset.Path] = asset
	}
	for _, asset := range local {
		localMap[asset.Path] = asset
	}
	paths := map[string]bool{}
	for path := range hubMap {
		paths[path] = true
	}
	for path := range localMap {
		paths[path] = true
	}
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	result := make([]DriftFile, 0, len(ordered))
	for _, path := range ordered {
		h, hasHub := hubMap[path]
		l, hasLocal := localMap[path]
		entry := DriftFile{Path: path}
		switch {
		case !hasHub:
			entry.State = "local_only"
		case !hasLocal:
			entry.State = "hub_only"
		case string(h.Data) == string(l.Data) && normalizedMode(h.Mode) == normalizedMode(l.Mode):
			continue
		default:
			entry.State = "modified"
		}
		if hasHub {
			entry.HubSHA256, entry.HubBytes = assetSHA(h.Data), len(h.Data)
		}
		if hasLocal {
			entry.LocalSHA256, entry.LocalBytes = assetSHA(l.Data), len(l.Data)
		}
		result = append(result, entry)
	}
	return result
}

func assetSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func copyInstalledTree(source, destination string) error {
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == source {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!entry.IsDir() && !info.Mode().IsRegular()) {
			return errors.New("drifted skill contains an unsupported file")
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if filepath.ToSlash(rel) == MarkerName {
			return nil
		}
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o600)
		if info.Mode()&0o100 != 0 {
			mode = 0o700
		}
		return os.WriteFile(target, data, mode)
	})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
