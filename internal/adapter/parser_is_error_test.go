package adapter

import "testing"

// Claude reports some API failures as subtype "success" with is_error true.
// The success word does not override the error flag.
func TestStructuredErrorFlagBeatsSuccessSubtype(t *testing.T) {
	for _, line := range []string{
		`{"type":"result","subtype":"success","is_error":true,"result":"API Error: rate limit"}`,
		`{"type":"result","subtype":"success","error":"overloaded","result":"partial"}`,
	} {
		obs := claudeParser{}.Parse([]byte(line), false)
		if !obs.Terminal || obs.Success || obs.State != StateFailed {
			t.Errorf("%s: terminal=%v success=%v state=%s", line, obs.Terminal, obs.Success, obs.State)
		}
	}
	ok := claudeParser{}.Parse([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"done"}`), false)
	if !ok.Success || ok.State != StateCompleted {
		t.Fatalf("success result: %+v", ok)
	}
}
