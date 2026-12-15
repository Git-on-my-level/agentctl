package launchrecipe

import (
	"reflect"
	"testing"
)

func TestGrokPermissions(t *testing.T) {
	for _, tc := range []struct {
		access      string
		grant       bool
		permissions string
		flags       []string
	}{
		{"", false, PermissionsConstrained, nil},
		{AccessCoding, true, PermissionsFull, []string{"--permission-mode", "bypassPermissions"}},
		{AccessReadOnly, false, PermissionsReadOnly, []string{"--permission-mode", "plan", "--tools", "read_file,grep,list_dir", "--disallowed-tools", "CallMcpTool,GetMcpTools,FetchMcpResource,ListMcpResources"}},
		{AccessReadOnly, true, PermissionsReadOnly, []string{"--permission-mode", "plan", "--tools", "read_file,grep,list_dir", "--disallowed-tools", "CallMcpTool,GetMcpTools,FetchMcpResource,ListMcpResources"}},
	} {
		r, err := Build(Input{Harness: "grok", Model: "grok-4.7-build-fast", Cwd: "/dir with spaces", Effort: "high", Access: tc.access, UnattendedCodingPermissions: tc.grant})
		want := []string{"grok", "-m", "grok-4.7-build-fast", "--output-format", "json", "--no-memory", "--no-subagents", "--cwd", "/dir with spaces", "--reasoning-effort", "high"}
		want = append(append(want, tc.flags...), "-p")
		if err != nil || r.Permissions != tc.permissions || r.PromptDelivery != PromptDeliveryArgv || !reflect.DeepEqual(r.Argv, want) {
			t.Fatalf("access=%q grant=%v got %+v, %v", tc.access, tc.grant, r, err)
		}
	}
	for _, in := range []Input{{Harness: "grok", Model: "grok-4.6", Speed: "fast"}, {Harness: "grok", Model: "grok-4.6", Effort: "ultra"}, {Harness: "grok", Model: "--always-approve"}} {
		if _, err := Build(in); err == nil {
			t.Fatalf("accepted %+v", in)
		}
	}
}
