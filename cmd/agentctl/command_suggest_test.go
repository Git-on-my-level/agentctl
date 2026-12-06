package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestSuggestCommand(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"delgate", "delegate", true},
		{"Delegate", "delegate", true},
		{"reconile", "reconcile", true},
		{"awaitany", "await-any", true},
		{"qqqqqq", "", false},
		{"", "", false},
	}
	for _, test := range cases {
		got, ok := suggestCommand(test.in)
		if ok != test.ok || got != test.want {
			t.Fatalf("suggest(%q) = %q %v, want %q %v", test.in, got, ok, test.want, test.ok)
		}
	}
}

func TestUnknownCommandNamesClosestHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := testApp(&stdout, &stderr).run(context.Background(), []string{"delgate"})
	if code != 2 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var doc struct {
		Error struct {
			Details     map[string]any `json:"details"`
			NextActions []struct {
				Argv []string `json:"argv"`
			} `json:"next_actions"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &doc); err != nil {
		t.Fatal(err, stdout.String())
	}
	if doc.Error.Details["suggestion"] != "delegate" || doc.Error.Details["command"] != "delgate" {
		t.Fatalf("details=%v", doc.Error.Details)
	}
	if len(doc.Error.NextActions) != 1 || strings.Join(doc.Error.NextActions[0].Argv, " ") != "agentctl help delegate" {
		t.Fatalf("next=%v", doc.Error.NextActions)
	}
}

func TestUnknownCommandPreservesLegacyAliases(t *testing.T) {
	for _, tc := range []struct {
		cmd      string
		wantArgv string
	}{
		{cmd: "ps", wantArgv: "agentctl help recent"},
		{cmd: "agents", wantArgv: "agentctl help delegate"},
	} {
		var stdout, stderr bytes.Buffer
		code := testApp(&stdout, &stderr).run(context.Background(), []string{tc.cmd})
		if code != 2 {
			t.Fatalf("%s: exit=%d stdout=%s stderr=%s", tc.cmd, code, stdout.String(), stderr.String())
		}
		var doc struct {
			Error struct {
				Details     map[string]any `json:"details"`
				NextActions []struct {
					Argv []string `json:"argv"`
				} `json:"next_actions"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("%s: %v %s", tc.cmd, err, stdout.String())
		}
		if _, hasSuggestion := doc.Error.Details["suggestion"]; hasSuggestion {
			t.Fatalf("%s: unexpected suggestion in details=%v", tc.cmd, doc.Error.Details)
		}
		if len(doc.Error.NextActions) != 1 || strings.Join(doc.Error.NextActions[0].Argv, " ") != tc.wantArgv {
			t.Fatalf("%s: next=%v want %q", tc.cmd, doc.Error.NextActions, tc.wantArgv)
		}
	}
}
