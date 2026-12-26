package cloudauth

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCursorCloudProbe(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		body, status, reason, method string
	}{
		{`[ "$1 $2" = "--agentctl-cursor-cloud auth-status" ] || exit 9; [ -n "$CURSOR_ACCOUNT_REAL" ] || exit 9; echo '{"type":"auth.status","status":"ok","key_kind":"user"}'`, StatusOK, "", "api_key_user"},
		{`echo '{"type":"auth.status","status":"auth_required","reason":"invalid_api_key"}'; exit 78`, StatusAuthRequired, ReasonInvalidAPIKey, ""},
		{`echo '{"type":"auth.status","status":"auth_required","reason":"missing_api_key"}'; exit 78`, StatusAuthRequired, ReasonMissingAPIKey, ""},
		{`echo 'cursor-2: no API key' >&2; exit 78`, StatusAuthRequired, ReasonMissingAPIKey, ""},
		{`echo '{"type":"auth.status","status":"unverified","reason":"probe_failed"}'; exit 1`, StatusUnverified, ReasonProbeFailed, ""},
		{`echo 'error: unknown option'; exit 1`, StatusUnverified, ReasonProbeFailed, ""},
		{`printf '{"type":"auth.status","status":"ok","key_kind":"user"}\n{"type":"notice","status":"ignored"}\n'`, StatusOK, "", "api_key_user"},
	} {
		check := Probe(context.Background(), CursorCloud, write("cursor-2", tc.body), time.Now())
		if check.Status != tc.status || check.Reason != tc.reason || check.AuthMethod != tc.method {
			t.Errorf("%s: %+v", tc.body, check)
		}
	}
}

func TestCursorCloudGuidance(t *testing.T) {
	g := RefreshGuidance(CursorCloud, "/home/u/.local/bin/cursor-2")
	if !reflect.DeepEqual(g.Argv, []string{"hostctl", "secrets", "set", "--ref", "cursor-2-api-key", "--overwrite", "--attended"}) || g.IsolatedTarget != "hostctl secret cursor-2-api-key" || !strings.Contains(g.Guardrail, "cursor-agent login") {
		t.Fatalf("launcher guidance %+v", g)
	}
	for _, exe := range []string{"", "agentctl", "/usr/local/bin/agentctl", "/x/cursor-agent"} {
		if g := RefreshGuidance(CursorCloud, exe); len(g.Argv) != 0 || g.Command != "export CURSOR_API_KEY=<new key>" {
			t.Errorf("%q: %+v", exe, g)
		}
	}
	for exe, account := range map[string]string{"/x/cursor-2": "2", "cursor-work": "work", "/x/cursor-agent": "", "cursor-account": "", "agentctl": ""} {
		if got := Account(CursorCloud, exe); got != account {
			t.Errorf("Account(%q) = %q", exe, got)
		}
	}
	if !Supported(CursorCloud) {
		t.Fatal("cursor-cloud unsupported")
	}
}
