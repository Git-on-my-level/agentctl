package skillpack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	pruneSchemaVersion = 1
	pruneReceiptName   = "prune-receipt.json"
	// maxPruneDepth covers flat roots and harnesses that group skills in
	// category directories (root/category/subcategory/skill).
	maxPruneDepth = 3

	PruneClean    = "clean"
	PruneDrifted  = "drifted"
	PruneUnmarked = "unmarked"

	SelectionRetired    = "retired"
	SelectionUnselected = "unselected"
)

// renameTree is replaced by tests to exercise cross-filesystem moves.
var renameTree = os.Rename

// pruneRoots lists each canonical native root once with every harness that
// reads it. Retired copies can outlive the harness that received them, so the
// scan covers roots of harnesses that are no longer detected.
var pruneRoots = [][]string{{"antigravity"}, {"claude"}, {"codex", "omp"}, {"cursor"}, {"hermes"}}

// PruneEntry is one installed copy that the selected manifest retired or no
// longer selects.
type PruneEntry struct {
	Skill           string   `json:"skill"`
	Selection       string   `json:"selection"`
	State           string   `json:"state"`
	Reason          string   `json:"reason,omitempty"`
	Harnesses       []string `json:"harnesses"`
	Destination     string   `json:"destination"`
	MarkerSHA256    string   `json:"marker_content_sha256,omitempty"`
	InstalledSHA256 string   `json:"installed_content_sha256,omitempty"`
	SourceRemote    string   `json:"source_remote,omitempty"`
	SourceCommit    string   `json:"source_commit,omitempty"`
	Retired         *Retired `json:"retired,omitempty"`

	relative string
	marker   marker
}

// PruneSkipped is a path the scan could not read safely. Nothing below it is
// classified or touched.
type PruneSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// PrunedCopy is one clean copy and the backup location it moves to.
type PrunedCopy struct {
	Skill         string   `json:"skill"`
	Selection     string   `json:"selection"`
	Harnesses     []string `json:"harnesses"`
	Destination   string   `json:"destination"`
	BackupPath    string   `json:"backup_path"`
	ContentSHA256 string   `json:"content_sha256"`
}

// PruneReport is the plan, and after an apply also its outcome. Entries always
// describe the state that was evaluated before any move.
type PruneReport struct {
	SchemaVersion  int            `json:"schema_version"`
	Operation      string         `json:"operation"`
	Source         Source         `json:"source"`
	ManifestSHA256 string         `json:"manifest_sha256"`
	Harnesses      []string       `json:"harnesses"`
	Entries        []PruneEntry   `json:"entries"`
	Skipped        []PruneSkipped `json:"skipped"`
	Clean          int            `json:"clean"`
	Drifted        int            `json:"drifted"`
	Unmarked       int            `json:"unmarked"`
	Digest         string         `json:"digest"`
	Applied        bool           `json:"applied"`
	Reason         string         `json:"reason"`
	AppliedDigest  string         `json:"applied_digest,omitempty"`
	Pruned         []PrunedCopy   `json:"pruned"`
	ReceiptPath    string         `json:"receipt_path,omitempty"`
}

// PruneReceipt is written before the first move and finalized after the last,
// so an interrupted prune still names every intended backup location.
type PruneReceipt struct {
	SchemaVersion  int          `json:"schema_version"`
	Operation      string       `json:"operation"`
	Trigger        string       `json:"trigger"`
	State          string       `json:"state"`
	CreatedAt      time.Time    `json:"created_at"`
	PlanDigest     string       `json:"plan_digest,omitempty"`
	Source         Source       `json:"source"`
	ManifestSHA256 string       `json:"manifest_sha256"`
	Planned        []PrunedCopy `json:"planned"`
	Pruned         []PrunedCopy `json:"pruned"`
	Error          string       `json:"error,omitempty"`
}

// PruneConflict is a refused apply. It unwraps to ErrConflict.
type PruneConflict struct {
	Reason  string
	Message string
	Digest  string
}

func (c *PruneConflict) Error() string { return c.Reason + ": " + c.Message }
func (c *PruneConflict) Unwrap() error { return ErrConflict }

// PlanPrune performs no writes and no network access. An empty
// options.PruneHarnesses scans every canonical native root.
func PlanPrune(options Options) (PruneReport, error) {
	for _, harness := range options.PruneHarnesses {
		if harnessRoot("/", harness) == "" {
			return PruneReport{}, fmt.Errorf("%w: harness %q has no local skill root to prune", ErrInvalidInput, harness)
		}
	}
	return planPrune(options)
}

func planPrune(options Options) (PruneReport, error) {
	source, manifest, manifestDigest, _, err := load(options.Source)
	if err != nil {
		return PruneReport{}, err
	}
	home, err := cleanExistingDirectory(options.Home, "home")
	if err != nil {
		return PruneReport{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	report := PruneReport{
		SchemaVersion: pruneSchemaVersion, Operation: "prune", Source: source, ManifestSHA256: manifestDigest,
		Harnesses: []string{}, Entries: []PruneEntry{}, Skipped: []PruneSkipped{}, Pruned: []PrunedCopy{}, Reason: "planned",
	}
	scan := pruneScan{selected: map[string]bool{}, retired: map[string]Retired{}, report: &report}
	for _, skill := range manifest.Skills {
		scan.selected[skill.Name] = true
	}
	for _, retired := range manifest.Retired {
		scan.retired[retired.Name] = retired
	}
	requested := stringSet(options.PruneHarnesses)
	for _, harnesses := range pruneRoots {
		if len(options.PruneHarnesses) != 0 && !slices.ContainsFunc(harnesses, func(name string) bool { return requested[name] }) {
			continue
		}
		report.Harnesses = append(report.Harnesses, harnesses...)
		root := harnessRoot(home, harnesses[0])
		if err := validateNoSymlinkComponents(root); err != nil {
			scan.skip(root, err)
			continue
		}
		scan.directory(root, "", harnesses, 1)
	}
	sort.Slice(report.Entries, func(i, j int) bool {
		if report.Entries[i].Skill != report.Entries[j].Skill {
			return report.Entries[i].Skill < report.Entries[j].Skill
		}
		return report.Entries[i].Destination < report.Entries[j].Destination
	})
	for _, entry := range report.Entries {
		switch entry.State {
		case PruneClean:
			report.Clean++
		case PruneDrifted:
			report.Drifted++
		default:
			report.Unmarked++
		}
	}
	report.Digest, err = pruneDigest(report)
	return report, err
}

type pruneScan struct {
	selected map[string]bool
	retired  map[string]Retired
	report   *PruneReport
}

func (s *pruneScan) skip(path string, err error) {
	s.report.Skipped = append(s.report.Skipped, PruneSkipped{Path: path, Reason: err.Error()})
}

func (s *pruneScan) directory(root, relative string, harnesses []string, depth int) {
	directory := filepath.Join(root, relative)
	children, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.skip(directory, err)
		return
	}
	for _, child := range children {
		name := child.Name()
		// Hidden directories hold staging trees and harness-private state.
		if strings.HasPrefix(name, ".") {
			continue
		}
		childRelative := filepath.Join(relative, name)
		path := filepath.Join(root, childRelative)
		entry := PruneEntry{Skill: name, State: PruneUnmarked, Harnesses: slices.Clone(harnesses), Destination: path, relative: childRelative}
		if child.Type()&os.ModeSymlink != 0 {
			if _, retired := s.retired[name]; retired {
				entry.Reason = "symlink is not an agentctl-managed copy"
				s.add(entry)
			}
			continue
		}
		if !child.IsDir() {
			continue
		}
		markerPath := filepath.Join(path, MarkerName)
		if _, err := os.Lstat(markerPath); err == nil {
			s.marked(entry, markerPath)
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			s.skip(path, err)
			continue
		}
		if _, err := os.Lstat(filepath.Join(path, "SKILL.md")); err == nil {
			if _, retired := s.retired[name]; retired {
				entry.Reason = "no agentctl managed marker"
				s.add(entry)
			}
			continue
		}
		if depth < maxPruneDepth {
			s.directory(root, childRelative, harnesses, depth+1)
		}
	}
}

func (s *pruneScan) marked(entry PruneEntry, markerPath string) {
	value, err := loadMarker(markerPath)
	if err != nil || !skillNamePattern.MatchString(value.Skill) {
		// The marker cannot name a skill, so only the directory name is left.
		// A selected name is an ordinary conflict that skills plan reports.
		if skillNamePattern.MatchString(entry.Skill) && !s.selected[entry.Skill] {
			entry.Reason = "agentctl managed marker is invalid"
			s.add(entry)
		}
		return
	}
	directoryName := entry.Skill
	if !s.selected[value.Skill] {
		entry.Skill = value.Skill
	} else if _, retired := s.retired[directoryName]; !retired {
		return
	}
	entry.MarkerSHA256, entry.SourceRemote, entry.SourceCommit, entry.marker = value.ContentSHA256, value.SourceRemote, value.SourceCommit, value
	if value.Skill != directoryName {
		// agentctl always installs a skill under its own name. Someone moved or
		// copied this tree, so its marker no longer proves ownership.
		entry.Reason = fmt.Sprintf("marker names %q but the directory is %q", value.Skill, directoryName)
		s.add(entry)
		return
	}
	_, digest, err := readInstalledTree(entry.Destination)
	switch {
	case err != nil:
		entry.State, entry.Reason = PruneDrifted, err.Error()
	case digest != value.ContentSHA256:
		entry.State, entry.Reason, entry.InstalledSHA256 = PruneDrifted, "installed skill content differs from its managed marker", digest
	default:
		entry.State, entry.InstalledSHA256 = PruneClean, digest
	}
	s.add(entry)
}

func (s *pruneScan) add(entry PruneEntry) {
	entry.Selection = SelectionUnselected
	if retired, ok := s.retired[entry.Skill]; ok {
		entry.Selection, entry.Retired = SelectionRetired, &retired
	}
	s.report.Entries = append(s.report.Entries, entry)
}

// pruneDigest binds the manifest content, the scanned scope, and every entry's
// classification and content. The Hub commit is left out: a commit that leaves
// the manifest and the installed copies alone does not change the plan.
func pruneDigest(report PruneReport) (string, error) {
	encoded, err := json.Marshal(struct {
		Operation      string         `json:"operation"`
		Remote         string         `json:"remote"`
		ManifestPath   string         `json:"manifest_path"`
		ManifestSHA256 string         `json:"manifest_sha256"`
		Harnesses      []string       `json:"harnesses"`
		Entries        []PruneEntry   `json:"entries"`
		Skipped        []PruneSkipped `json:"skipped"`
	}{report.Operation, report.Source.Remote, report.Source.ManifestPath, report.ManifestSHA256, report.Harnesses, report.Entries, report.Skipped})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ApplyPrune moves the clean copies of the reviewed plan into the skill backup
// directory. It never deletes, and never touches drifted or unmarked copies.
// Retrying an applied digest is already_applied while its copies stay gone.
func ApplyPrune(options Options, expectedDigest string, now time.Time) (PruneReport, error) {
	if strings.TrimSpace(expectedDigest) == "" {
		return PruneReport{}, fmt.Errorf("%w: prune apply requires a digest", ErrInvalidInput)
	}
	lock, err := acquireLock(options.Home)
	if err != nil {
		return PruneReport{}, err
	}
	defer lock.Close()
	report, err := PlanPrune(options)
	if err != nil {
		return PruneReport{}, err
	}
	if report.Digest != expectedDigest {
		receipt, path, err := findAppliedPrune(options.Home, expectedDigest)
		if err != nil {
			return PruneReport{}, err
		}
		if receipt == nil {
			return PruneReport{}, &PruneConflict{Reason: "digest_mismatch", Message: "prune digest does not match the current plan", Digest: report.Digest}
		}
		report.Reason, report.AppliedDigest, report.Pruned, report.ReceiptPath = "already_applied", expectedDigest, receipt.Planned, path
		return report, nil
	}
	if report.Clean == 0 {
		report.Reason = "nothing_to_prune"
		return report, nil
	}
	report.Pruned, report.ReceiptPath, err = pruneClean(options.Home, report, "explicit", now, func(entry PruneEntry) bool { return true })
	if err != nil {
		return report, err
	}
	report.Applied, report.Reason, report.AppliedDigest = true, "pruned", expectedDigest
	return report, nil
}

// pruneRetiredClean is the auto-clean path. It moves only clean copies whose
// name the manifest explicitly retired: a name that merely left the selection
// may be a manifest edit or a host group change. The caller holds the lock.
func pruneRetiredClean(options Options, now time.Time) ([]PrunedCopy, error) {
	report, err := planPrune(options)
	if err != nil {
		return nil, err
	}
	pruned, _, err := pruneClean(options.Home, report, "auto", now, func(entry PruneEntry) bool { return entry.Selection == SelectionRetired })
	return pruned, err
}

func pruneClean(home string, report PruneReport, trigger string, now time.Time, include func(PruneEntry) bool) ([]PrunedCopy, string, error) {
	home, err := cleanExistingDirectory(home, "home")
	if err != nil {
		return []PrunedCopy{}, "", fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	directory := filepath.Join(skillBackupRoot(home), now.UTC().Format(backupStampLayout))
	receiptPath := filepath.Join(directory, pruneReceiptName)
	planned := []PrunedCopy{}
	for _, entry := range report.Entries {
		if entry.State != PruneClean || !include(entry) {
			continue
		}
		planned = append(planned, PrunedCopy{
			Skill: entry.Skill, Selection: entry.Selection, Harnesses: entry.Harnesses, Destination: entry.Destination,
			BackupPath:    filepath.Join(directory, strings.Join(entry.Harnesses, "+"), entry.relative),
			ContentSHA256: entry.InstalledSHA256,
		})
	}
	if len(planned) == 0 {
		return []PrunedCopy{}, "", nil
	}
	// Refuse before the first move if any backup location is taken.
	if err := validateNoSymlinkComponents(directory); err != nil {
		return []PrunedCopy{}, "", err
	}
	for _, path := range append([]string{receiptPath}, backupPaths(planned)...) {
		if _, err := os.Lstat(path); err == nil {
			return []PrunedCopy{}, "", &PruneConflict{Reason: "backup_exists", Message: "backup destination already exists: " + path, Digest: report.Digest}
		} else if !errors.Is(err, os.ErrNotExist) {
			return []PrunedCopy{}, "", err
		}
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return []PrunedCopy{}, "", err
	}
	receipt := PruneReceipt{
		SchemaVersion: pruneSchemaVersion, Operation: "prune", Trigger: trigger, State: "in_progress", CreatedAt: now.UTC(),
		Source: report.Source, ManifestSHA256: report.ManifestSHA256, Planned: planned, Pruned: []PrunedCopy{},
	}
	// An automatic prune applies a subset of the plan, so it must not satisfy
	// a later retry of that plan's digest.
	if trigger == "explicit" {
		receipt.PlanDigest = report.Digest
	}
	if err := savePruneReceipt(receiptPath, receipt); err != nil {
		return []PrunedCopy{}, "", err
	}
	var moveErr error
	for _, copied := range planned {
		if err := moveToBackup(copied.Destination, copied.BackupPath, copied.ContentSHA256); err != nil {
			moveErr = fmt.Errorf("prune skill %q: %w", copied.Skill, err)
			break
		}
		receipt.Pruned = append(receipt.Pruned, copied)
	}
	receipt.State = "complete"
	if moveErr != nil {
		receipt.State, receipt.Error = "partial", boundAttemptError(moveErr.Error())
	}
	return receipt.Pruned, receiptPath, errors.Join(moveErr, savePruneReceipt(receiptPath, receipt))
}

func backupPaths(copies []PrunedCopy) []string {
	paths := make([]string, 0, len(copies))
	for _, copied := range copies {
		paths = append(paths, copied.BackupPath)
	}
	return paths
}

// moveToBackup renames the tree, marker included, and then proves the moved
// content is what was planned. An edit that raced the plan is moved back.
func moveToBackup(destination, backup, want string) error {
	if err := validateNoSymlinkComponents(filepath.Dir(backup)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		return err
	}
	err := renameTree(destination, backup)
	if errors.Is(err, unix.EXDEV) {
		return moveAcrossFilesystems(destination, backup, want)
	}
	if err != nil {
		return err
	}
	if err := verifyTree(backup, want); err != nil {
		return errors.Join(err, os.Rename(backup, destination))
	}
	return nil
}

// moveAcrossFilesystems removes the original only after the backup copy and
// the original, already renamed out of the harness's view, both verify.
func moveAcrossFilesystems(destination, backup, want string) error {
	holder, err := os.MkdirTemp(filepath.Dir(destination), ".agentctl-skill-prune-")
	if err != nil {
		return err
	}
	aside := filepath.Join(holder, filepath.Base(destination))
	if err := os.Rename(destination, aside); err != nil {
		return errors.Join(err, os.Remove(holder))
	}
	err = copyInstalledTree(aside, backup)
	if err == nil {
		var data []byte
		if data, err = readRegularBounded(filepath.Join(aside, MarkerName), maxManifestBytes); err == nil {
			err = os.WriteFile(filepath.Join(backup, MarkerName), data, 0o600)
		}
	}
	if err == nil {
		err = errors.Join(verifyTree(backup, want), verifyTree(aside, want))
	}
	if err != nil {
		// The backup path did not exist before this call, so only this call's
		// own partial copy is removed.
		return errors.Join(err, os.Rename(aside, destination), os.Remove(holder), os.RemoveAll(backup))
	}
	return os.RemoveAll(holder)
}

func verifyTree(path, want string) error {
	_, digest, err := readInstalledTree(path)
	if err != nil {
		return err
	}
	if digest != want {
		return &PruneConflict{Reason: "content_changed", Message: "installed skill changed after the prune plan was evaluated"}
	}
	return nil
}

func savePruneReceipt(path string, receipt PruneReceipt) error {
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(path, ".prune-receipt-", append(data, '\n'))
}

// findAppliedPrune returns the receipt that fully applied digest, if its copies
// are still gone. An unfinished receipt counts only when every planned backup
// exists, which is a crash between the last move and the final write.
func findAppliedPrune(home, digest string) (*PruneReceipt, string, error) {
	home, err := cleanExistingDirectory(home, "home")
	if err != nil {
		return nil, "", err
	}
	root := skillBackupRoot(home)
	stamps, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	for _, stamp := range slices.Backward(stamps) {
		if !stamp.IsDir() {
			continue
		}
		path := filepath.Join(root, stamp.Name(), pruneReceiptName)
		receipt, err := loadPruneReceipt(path)
		// An unreadable receipt proves nothing; the digest then mismatches.
		if err != nil || receipt.PlanDigest != digest {
			continue
		}
		satisfied := len(receipt.Planned) != 0
		for _, copied := range receipt.Planned {
			if _, err := os.Lstat(copied.Destination); !errors.Is(err, fs.ErrNotExist) {
				satisfied = false
			}
			if receipt.State != "complete" {
				if _, err := os.Lstat(copied.BackupPath); err != nil {
					satisfied = false
				}
			}
		}
		if satisfied {
			return &receipt, path, nil
		}
	}
	return nil, "", nil
}

func loadPruneReceipt(path string) (PruneReceipt, error) {
	data, err := readRegularBounded(path, maxSkillBytes)
	if err != nil {
		return PruneReceipt{}, err
	}
	var receipt PruneReceipt
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&receipt); err != nil {
		return PruneReceipt{}, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return PruneReceipt{}, errors.New("prune receipt has trailing content")
	}
	if receipt.SchemaVersion != pruneSchemaVersion || receipt.Operation != "prune" {
		return PruneReceipt{}, errors.New("unsupported prune receipt")
	}
	return receipt, nil
}
