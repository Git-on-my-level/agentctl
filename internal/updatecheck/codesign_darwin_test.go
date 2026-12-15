//go:build darwin

package updatecheck

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func TestParseDarwinDeveloperID(t *testing.T) {
	validMeta := "Identifier=io.agentctl.agentctl\nTeamIdentifier=JVMXE5G542\nCodeDirectory flags=0x10000(runtime)\nTimestamp=Dec 14, 2026 at 9:00:00 PM\n"
	validDR := `designated => identifier "io.agentctl.agentctl" and anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] /* exists */ and certificate leaf[field.1.2.840.113635.100.6.1.13] /* exists */ and certificate leaf[subject.OU] = JVMXE5G542`

	sig, err := parseDarwinDeveloperID(validMeta, validDR)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sig.Identifier != "io.agentctl.agentctl" || sig.TeamIdentifier != "JVMXE5G542" {
		t.Fatalf("sig=%+v", sig)
	}

	cases := []struct {
		name string
		meta string
		dr   string
		want string
	}{
		{"adhoc", "Identifier=a.out\nSignature=adhoc\nTeamIdentifier=not set\n", validDR, "TeamIdentifier"},
		{"no runtime", strings.ReplaceAll(validMeta, "(runtime)", "(adhoc)"), validDR, "hardened runtime"},
		{"no timestamp", strings.ReplaceAll(validMeta, "Timestamp=", "Other="), validDR, "secure timestamp"},
		{"missing dr", validMeta, "", "designated requirement"},
		{"wrong dr id", validMeta, strings.ReplaceAll(validDR, "io.agentctl.agentctl", "other.id"), "code identifier"},
		{"wrong dr team", validMeta, strings.ReplaceAll(validDR, "JVMXE5G542", "OTHERTEAM1"), "TeamIdentifier"},
		{"cdhash pinned", validMeta, validDR + ` and cdhash H"deadbeef"`, "cdhash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDarwinDeveloperID(tc.meta, tc.dr); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestVerifyReleaseSignatureRejectsAdHocMachO(t *testing.T) {
	dir := testutil.TempDir(t)
	candidate := filepath.Join(dir, "agentctl")
	data, err := os.ReadFile("/usr/bin/true")
	if err != nil {
		t.Fatalf("read /usr/bin/true: %v", err)
	}
	if err := os.WriteFile(candidate, data, 0o755); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	if out, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", "--identifier", expectedDarwinIdentifier, candidate).CombinedOutput(); err != nil {
		t.Fatalf("ad-hoc codesign failed: %v (%s)", err, out)
	}
	if err := verifyReleaseSignature(context.Background(), "", candidate); err == nil {
		t.Fatal("verifyReleaseSignature accepted an ad-hoc signed Mach-O binary")
	}
}
