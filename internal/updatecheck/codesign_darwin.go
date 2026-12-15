//go:build darwin

package updatecheck

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	expectedDarwinIdentifier = "io.agentctl.agentctl"
	developerIDRequirement   = "anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists"
	codesignTimeout          = 15 * time.Second
)

var (
	teamIDPattern       = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	runtimeFlagsPattern = regexp.MustCompile(`flags=0x[0-9a-f]+\(([^)]*,)?runtime(,|\))`)
)

type darwinSignature struct {
	Identifier     string
	TeamIdentifier string
}

func verifyReleaseSignature(ctx context.Context, installedPath, candidatePath string) error {
	candidate, err := inspectDarwinDeveloperID(ctx, candidatePath)
	if err != nil {
		return fmt.Errorf("candidate release binary failed Developer ID verification: %w", err)
	}
	if candidate.Identifier != expectedDarwinIdentifier {
		return fmt.Errorf("candidate release binary has code identifier %q, want %q", candidate.Identifier, expectedDarwinIdentifier)
	}
	if installedPath != "" {
		if installed, installedErr := inspectDarwinDeveloperID(ctx, installedPath); installedErr == nil {
			if candidate.Identifier != installed.Identifier || candidate.TeamIdentifier != installed.TeamIdentifier {
				return fmt.Errorf(
					"candidate signature (%s, team %s) does not match installed Developer ID (%s, team %s)",
					candidate.Identifier, candidate.TeamIdentifier,
					installed.Identifier, installed.TeamIdentifier,
				)
			}
		}
	}
	return nil
}

func inspectDarwinDeveloperID(ctx context.Context, path string) (darwinSignature, error) {
	if _, err := runCodesign(ctx, "--verify", "--strict", "-R="+developerIDRequirement, path); err != nil {
		return darwinSignature{}, err
	}
	meta, err := runCodesign(ctx, "--display", "--verbose=2", path)
	if err != nil {
		return darwinSignature{}, err
	}
	requirements, err := runCodesign(ctx, "--display", "-r", "-", path)
	if err != nil {
		return darwinSignature{}, err
	}
	return parseDarwinDeveloperID(meta, requirements)
}

func parseDarwinDeveloperID(metadata, requirements string) (darwinSignature, error) {
	fields := make(map[string]string)
	for _, line := range strings.Split(metadata, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			fields[key] = strings.TrimSpace(value)
		}
	}
	id := fields["Identifier"]
	if id == "" {
		return darwinSignature{}, errors.New("signature is missing Identifier")
	}
	team := fields["TeamIdentifier"]
	if !teamIDPattern.MatchString(team) {
		return darwinSignature{}, errors.New("Developer ID signature is missing a valid TeamIdentifier")
	}
	timestamp := fields["Timestamp"]
	if timestamp == "" || strings.EqualFold(timestamp, "none") || !runtimeFlagsPattern.MatchString(metadata) {
		return darwinSignature{}, errors.New("Developer ID signature requires the hardened runtime and a secure timestamp")
	}
	if err := validateDesignatedRequirement(requirements, id, team); err != nil {
		return darwinSignature{}, err
	}
	return darwinSignature{Identifier: id, TeamIdentifier: team}, nil
}

func validateDesignatedRequirement(requirements, identifier, team string) error {
	designated := ""
	for _, line := range strings.Split(requirements, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "designated =>") {
			designated = trimmed
			break
		}
	}
	if designated == "" {
		return errors.New("Developer ID signature is missing a designated requirement")
	}
	if !strings.Contains(designated, fmt.Sprintf("identifier %q", identifier)) {
		return errors.New("designated requirement does not bind code identifier")
	}
	if !strings.Contains(designated, "certificate leaf[subject.OU] = "+team) {
		return errors.New("designated requirement does not bind TeamIdentifier")
	}
	if strings.Contains(strings.ToLower(designated), "cdhash") {
		return errors.New("designated requirement must not pin a per-build cdhash")
	}
	return nil
}

func runCodesign(ctx context.Context, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, codesignTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "/usr/bin/codesign", args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("codesign %s: %w", strings.Join(args[:1], " "), err)
	}
	return string(out), nil
}
