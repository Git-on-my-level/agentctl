package delegation

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxRequestBytes       = 64 << 10
	MaxKeyChars           = 256
	maxJSONDepth          = 8
	maxDiagnosticKeyChars = 64
)

var allowedKeys = map[string]map[string]struct{}{
	"$":                   {"schema_version": {}, "request_key": {}, "selector": {}},
	"$.selector":          {"harness": {}, "family": {}, "version": {}, "model": {}, "host": {}, "pool": {}, "work": {}, "state": {}, "settings": {}},
	"$.selector.settings": {"speed": {}, "effort": {}, "access": {}, "auto_compact_window": {}, "environment": {}, "branch": {}, "repo": {}, "handoff_contract": {}},
}

// DecodeRequest accepts exactly one bounded UTF-8 JSON object. Unknown,
// case-aliased, and duplicate keys, nulls, empty optional strings, control
// characters, invalid UTF-8, and trailing documents are rejected.
func DecodeRequest(body []byte) (Request, error) {
	var req Request
	if len(body) > MaxRequestBytes {
		return Request{}, requestError("size_limit", "delegation request exceeds 64 KiB limit", "$", "$")
	}
	if !utf8.Valid(body) {
		return Request{}, requestError("invalid_utf8", "delegation request must be valid UTF-8", "$", "$")
	}
	check := json.NewDecoder(bytes.NewReader(body))
	check.UseNumber()
	if err := checkValue(check, 0, "$", "$"); err != nil {
		return Request{}, err
	}
	if _, err := check.Token(); err != io.EOF {
		return Request{}, requestError("trailing_document", "delegation request must contain exactly one JSON document", "$", "$")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return Request{}, requestError("invalid_json", "delegation request is not valid JSON", "$", "$")
	}
	if err := validateRequest(req); err != nil {
		return Request{}, err
	}
	return req, nil
}

func checkValue(d *json.Decoder, depth int, path, scope string) error {
	fail := func(violation, diagnostic string) error { return requestError(violation, diagnostic, path, scope) }
	if depth > maxJSONDepth {
		return fail("depth_limit", "delegation request JSON is too deeply nested")
	}
	token, err := d.Token()
	if err != nil {
		return fail("invalid_json", "delegation request is not valid JSON")
	}
	if token == nil {
		return fail("null_value", "delegation request must not contain null values")
	}
	_, objectExpected := allowedKeys[path]
	if value, ok := token.(json.Delim); ok {
		if value == '{' && objectExpected {
			return checkObject(d, depth, path)
		}
		if value == '[' {
			return fail("invalid_type", "delegation request must not contain arrays")
		}
		return fail("invalid_type", "delegation request field has an invalid type")
	}
	if objectExpected {
		return fail("invalid_type", "delegation request field must be an object")
	}
	if path == "$.schema_version" {
		if number, ok := token.(json.Number); !ok || string(number) != "1" {
			return fail("schema_version", "schema_version must be the integer 1")
		}
		return nil
	}
	value, ok := token.(string)
	if !ok {
		return fail("invalid_type", "delegation request field must be a string")
	}
	if strings.TrimSpace(value) == "" {
		return fail("empty_string", "delegation request string fields must not be empty")
	}
	if utf8.RuneCountInString(value) > MaxKeyChars {
		return fail("string_limit", "delegation request string exceeds 256 characters")
	}
	if containsControl(value) {
		return fail("control_character", "delegation request must not contain control characters")
	}
	return nil
}

func checkObject(d *json.Decoder, depth int, path string) error {
	seen := map[string]struct{}{}
	for d.More() {
		keyToken, err := d.Token()
		if err != nil {
			return requestError("invalid_json", "delegation request is not valid JSON", path, path)
		}
		name, ok := keyToken.(string)
		if !ok {
			return requestError("invalid_type", "delegation request object key must be a string", path, path)
		}
		fieldPath := path + "." + diagnosticKey(name)
		if utf8.RuneCountInString(name) > MaxKeyChars {
			return requestError("key_limit", "delegation request object key exceeds 256 characters", fieldPath, path)
		}
		if containsControl(name) {
			return requestError("control_character", "delegation request must not contain control characters", fieldPath, path)
		}
		if name != strings.ToLower(name) {
			return requestError("key_spelling", "delegation request keys must use their exact documented spelling", fieldPath, path)
		}
		if _, ok := allowedKeys[path][name]; !ok {
			if repair, ok := misplacedFieldRepair(path, name); ok {
				return requestErrorWithRepair("unknown_field", "delegation request contains an unknown field", fieldPath, path, repair)
			}
			return requestError("unknown_field", "delegation request contains an unknown field", fieldPath, path)
		}
		if _, dup := seen[name]; dup {
			return requestError("duplicate_key", "delegation request contains a duplicate object key", fieldPath, path)
		}
		seen[name] = struct{}{}
		if err := checkValue(d, depth+1, fieldPath, path); err != nil {
			return err
		}
	}
	if _, err := d.Token(); err != nil {
		return requestError("invalid_json", "delegation request is not valid JSON", path, path)
	}
	return nil
}

// Only short ASCII identifier-shaped unknown keys are diagnostic metadata.
// Arbitrary text, punctuation, Unicode, and long keys are never echoed.
func diagnosticKey(name string) string {
	if len(name) == 0 || len(name) > maxDiagnosticKeyChars {
		return "<unknown>"
	}
	for i, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return "<unknown>"
	}
	return name
}

func requestError(violation, diagnostic, path, scope string) *Error {
	keys := make([]string, 0, len(allowedKeys[scope]))
	for key := range allowedKeys[scope] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return &Error{Code: "delegate_invalid_request", Kind: KindUsage, Diagnostic: diagnostic + " at " + path,
		Violation: violation, FieldPath: path, AllowedKeys: keys, ExampleRequest: &Request{
			SchemaVersion: 1, RequestKey: "<unique-request-key>", Selector: Selector{Model: "<configured-model>"},
		}}
}

// fieldRepair is the deterministic repair for a recognized misplaced field.
// The parser stays strict; only the error text and next action change.
type fieldRepair struct {
	suggestion string
	// target is the documented JSON path, empty when the field is not a
	// request field at all.
	target string
	// flag is the delegate CLI flag spelling for a field that is accepted on
	// the command line instead of in the request.
	flag string
	// flagValue is the placeholder for that flag's value; empty for booleans.
	flagValue string
	example   *Request
}

// delegateFlagFields maps request-shaped keys that are really delegate flags to
// the flag spelling that accepts them. Labels and accounts are repaired
// separately because they are not a simple move to another request path.
var delegateFlagFields = map[string]struct{ flag, value string }{
	"timeout":               {"--timeout", "<duration>"},
	"cwd":                   {"--cwd", "<path>"},
	"authority":             {"--authority", "<auto|native|multica>"},
	"detach":                {"--detach", ""},
	"wait":                  {"--wait", ""},
	"plan":                  {"--plan", ""},
	"content":               {"--content", ""},
	"prompt_file":           {"--prompt-file", "<path>"},
	"prompt_stdin":          {"--prompt-stdin", ""},
	"request_file":          {"--request-file", "<path>"},
	"request_json":          {"--request-json", "<json>"},
	"anx_card":              {"--anx-card", "card:<slug>"},
	"require_result_source": {"--require-result-source", "<source>"},
	"min_result_bytes":      {"--min-result-bytes", "<n>"},
}

// misplacedFieldRepair recognizes fields supplied where they are not accepted:
// settings one level too high, labels that are command flags, accounts that a
// pool chooses, and request-shaped delegate flags. The field itself stays
// rejected; the error carries the exact documented location or flag instead of
// only "unknown field".
func misplacedFieldRepair(path, name string) (fieldRepair, bool) {
	_, settingsField := allowedKeys["$.selector.settings"][name]
	switch {
	case path == "$" && name == "settings":
		return fieldRepair{suggestion: "settings belongs under selector: move it to $.selector.settings", target: "$.selector.settings",
			example: &Request{SchemaVersion: 1, RequestKey: "<unique-request-key>",
				Selector: Selector{Model: "<configured-model>", Settings: &Settings{Access: "coding"}}}}, true
	case (path == "$" || path == "$.selector") && settingsField:
		return fieldRepair{suggestion: name + " belongs under selector.settings: move it to $.selector.settings." + name, target: "$.selector.settings." + name,
			example: &Request{SchemaVersion: 1, RequestKey: "<unique-request-key>",
				Selector: Selector{Model: "<configured-model>", Settings: &Settings{Access: "coding"}}}}, true
	case (path == "$" || path == "$.selector") && (name == "label" || name == "labels"):
		return fieldRepair{suggestion: "labels are not request fields: pass them with --label <value> on the delegate command (repeatable)",
			flag: "--label", flagValue: "<label>"}, true
	case (path == "$" || path == "$.selector") && name == "account":
		return fieldRepair{suggestion: "accounts are not selectable in a request: accounts come from a capacity pool, so use {\"pool\":\"<name>\"} for capacity-balanced selection, or name a model with $.selector.model (a model that exactly one pool runs is capacity-balanced too)",
			target:  "$.selector.pool",
			example: &Request{SchemaVersion: 1, RequestKey: "<unique-request-key>", Selector: Selector{Pool: "<configured-pool>"}}}, true
	case path == "$":
		if flag, ok := delegateFlagFields[name]; ok {
			suggestion := name + " is a delegate flag, not a request field: pass " + flag.flag
			if flag.value != "" {
				suggestion += " " + flag.value
			}
			return fieldRepair{suggestion: suggestion + " on the delegate command line", flag: flag.flag, flagValue: flag.value}, true
		}
	}
	return fieldRepair{}, false
}

func requestErrorWithRepair(violation, diagnostic, path, scope string, repair fieldRepair) *Error {
	issue := requestError(violation, diagnostic, path, scope)
	issue.Suggestion = repair.suggestion
	issue.SuggestedPath = repair.target
	issue.RepairFlag = repair.flag
	issue.RepairFlagValue = repair.flagValue
	issue.Diagnostic = diagnostic + " at " + path + "; " + repair.suggestion
	if repair.example != nil {
		issue.ExampleRequest = repair.example
	}
	return issue
}

func validateRequest(req Request) error {
	if req.SchemaVersion != 1 {
		return requestError("schema_version", "schema_version must be the integer 1", "$.schema_version", "$")
	}
	if strings.TrimSpace(req.RequestKey) == "" {
		return requestError("required_field", "request_key is required", "$.request_key", "$")
	}
	if strings.TrimSpace(req.Selector.Work) != "" {
		if err := validateWorkSelector(req.Selector); err != nil {
			return err
		}
	} else if strings.TrimSpace(req.Selector.State) != "" {
		return requestError("state_requires_work", "selector.state requires selector.work", "$.selector.state", "$.selector")
	} else if strings.TrimSpace(req.Selector.Pool) != "" {
		if err := validatePoolSelector(req.Selector); err != nil {
			return err
		}
	} else if !selectorConstraintPresent(req.Selector) {
		return requestError("required_constraint", "selector requires family, model, pool, or work", "$.selector", "$.selector")
	}
	if req.Selector.Settings != nil {
		switch strings.ToLower(strings.TrimSpace(req.Selector.Settings.Access)) {
		case "", "coding", "read_only":
		default:
			return requestError("invalid_access", "settings.access must be coding or read_only", "$.selector.settings.access", "$.selector.settings")
		}
		switch req.Selector.Settings.HandoffContract {
		case "", HandoffContractDefault, HandoffContractNone:
		default:
			return requestError("invalid_handoff_contract", "settings.handoff_contract must be default or none", "$.selector.settings.handoff_contract", "$.selector.settings")
		}
	}
	return nil
}

// validateWorkSelector refuses constraints that routing_policy decides.
func validateWorkSelector(sel Selector) error {
	for _, field := range []struct{ name, value string }{
		{"pool", sel.Pool},
		{"harness", sel.Harness},
		{"family", sel.Family},
		{"version", sel.Version},
		{"model", sel.Model},
	} {
		if strings.TrimSpace(field.value) != "" {
			return requestError("work_conflict", "work cannot be combined with "+field.name, "$.selector."+field.name, "$.selector")
		}
	}
	if sel.Settings != nil {
		if strings.TrimSpace(sel.Settings.Speed) != "" {
			return requestError("work_conflict", "work cannot be combined with speed", "$.selector.settings.speed", "$.selector.settings")
		}
		if strings.TrimSpace(sel.Settings.Effort) != "" {
			return requestError("work_conflict", "work cannot be combined with effort", "$.selector.settings.effort", "$.selector.settings")
		}
	}
	return nil
}

// validatePoolSelector refuses constraints a pool candidate decides, so a request
// never looks pinned to a model it might not get.
func validatePoolSelector(sel Selector) error {
	for _, field := range []struct{ name, value string }{{"harness", sel.Harness}, {"family", sel.Family}, {"version", sel.Version}, {"model", sel.Model}} {
		if strings.TrimSpace(field.value) != "" {
			if field.name == "model" {
				return requestError("pool_conflict", "selector.pool chooses the model. Omit selector.model or choose a pool configured for the desired model and name only that pool", "$.selector.model", "$.selector")
			}
			return requestError("pool_conflict", "pool cannot be combined with "+field.name, "$.selector."+field.name, "$.selector")
		}
	}
	if sel.Settings != nil {
		if strings.TrimSpace(sel.Settings.Speed) != "" {
			return requestError("pool_conflict", "pool cannot be combined with speed", "$.selector.settings.speed", "$.selector.settings")
		}
		if strings.TrimSpace(sel.Settings.Effort) != "" {
			return requestError("pool_conflict", "pool cannot be combined with effort", "$.selector.settings.effort", "$.selector.settings")
		}
	}
	return nil
}

func selectorConstraintPresent(sel Selector) bool {
	return strings.TrimSpace(sel.Family) != "" || strings.TrimSpace(sel.Model) != ""
}

func containsControl(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
