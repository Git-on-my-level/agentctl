package adapter

import (
	"context"
	"regexp"
	"strings"
)

var (
	codexCloudURL = regexp.MustCompile(`https://chatgpt\.com/(?:codex/(?:cloud/)?tasks/|remote/)(task_[A-Za-z0-9_-]{1,200})(?:$|[[:space:]?#)"'])`)
	codexCloudID  = regexp.MustCompile(`^task_[A-Za-z0-9_-]{1,200}$`)
)

func NewCodexCloud() Adapter {
	return newCloudAdapter("codex-cloud", "codex", codexCloudURL, codexCloudID)
}

func newCloudAdapter(name, binary string, link, id *regexp.Regexp) Adapter {
	m := baseManifest(name, "0.1.0", name+"_session", "cloud-receipt", []CapabilityDeclaration{
		capDecl(CapabilityLaunch, CapabilitySupported), sameProcessDecl(CapabilitySnapshot, CapabilityDegraded),
		sameProcessDecl(CapabilityEvents, CapabilitySupported), sameProcessDecl(CapabilityResult, CapabilitySupported),
	})
	m.Placement = PlacementCloud
	m.ExecutableDiscovery[0].Value = binary
	m.ProbeActions = []ProbeAction{} // Executable discovery suffices. Plans never start the cloud CLI.
	m.StructuredOutput.DiscoveryKeys = []string{"session_id", "session_url"}
	m.StructuredOutput.TerminalKeys = []string{"cloud_submission"}
	return &cloudAdapter{NativeAdapter: newNativeAdapter(nativeConfig{
		Manifest: m, Binary: binary, LaunchKind: name + "_session",
		Parser: cloudReceiptParser{link: link, id: id}, WholeStdout: true,
	})}
}

type cloudAdapter struct{ *NativeAdapter }

func (a *cloudAdapter) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	if a.Name() == "codex-cloud" && (len(req.Argv) < 3 || req.Argv[1] != "cloud" || req.Argv[2] != "exec") {
		return LaunchResult{}, invalidRequest("codex-cloud requires cloud exec")
	}
	return a.NativeAdapter.Launch(ctx, req)
}

type cloudReceiptParser struct{ link, id *regexp.Regexp }

func (p cloudReceiptParser) Name() string { return "cloud-receipt" }

func (p cloudReceiptParser) Parse(line []byte, stderr bool) parsedObservation {
	if stderr {
		return parsedObservation{}
	}
	text := string(line)
	data := map[string]any{"terminal_source_state": "cloud_submission"}
	id := ""
	for line := range strings.SplitSeq(text, "\n") {
		field := strings.TrimSpace(line)
		for _, prefix := range []string{"Task ID:", "Session ID:", "Submitted as ", "Created task "} {
			field = strings.TrimSpace(strings.TrimPrefix(field, prefix))
		}
		if value := p.id.FindString(field); value != "" && value == field {
			id = value
			break
		}
	}
	if match := p.link.FindStringSubmatch(text); match != nil {
		data["session_url"] = strings.TrimRight(match[0], " \t\r\n?#)\"'")
		id = match[1]
	}
	if id == "" {
		data["diagnostic_code"] = "cloud_receipt_missing"
		return parsedObservation{Kind: "result", Terminal: true, State: StateFailed, Error: "cloud launcher returned no recognized submission receipt", Data: data}
	}
	data["session_id"] = id
	return parsedObservation{Kind: "result", Terminal: true, Success: true, State: StateCompleted, Data: data}
}
