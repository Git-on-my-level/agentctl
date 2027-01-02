package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Git-on-my-level/agentctl/internal/output"
)

func schemaRepositoryRoot(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for candidate := workingDirectory; ; candidate = filepath.Dir(candidate) {
		if _, err := os.Stat(filepath.Join(candidate, "go.mod")); err == nil {
			return candidate
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			t.Fatalf("could not locate repository root from %q", workingDirectory)
		}
	}
}

func TestSchemaListPublishesEverySchemaArtifact(t *testing.T) {
	var stdout bytes.Buffer
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := (&app{}).schemaCommand(renderer, []string{"list"}); problem != nil {
		t.Fatal(problem)
	}
	var document struct {
		OK     bool `json:"ok"`
		Result struct {
			Schemas []struct {
				Name    string `json:"name"`
				Version int    `json:"version"`
				File    string `json:"file"`
			} `json:"schemas"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if !document.OK {
		t.Fatalf("schema list failed: %s", stdout.String())
	}
	want := map[string]string{
		"anx-registration":          "schemas/anx-registration.schema.json",
		"anx-requeue-result":        "schemas/anx-requeue-result.schema.json",
		"admission-result":          "schemas/admission-result.schema.json",
		"adapter-manifest":          "schemas/adapter-manifest.schema.json",
		"await-any-result":          "schemas/await-any-result.schema.json",
		"await-watch-remote-result": "schemas/await-watch-remote-result.schema.json",
		"callback-envelope":         "schemas/callback-envelope.schema.json",
		"config-bundle":             "schemas/config-bundle.schema.json",
		"context-result":            "schemas/context-result.schema.json",
		"continue-result":           "schemas/continue-result.schema.json",
		"capacity-facts":            "schemas/capacity-facts.schema.json",
		"carry-forward-prompt":      "schemas/carry-forward-prompt.schema.json",
		"data-cleanup-plan":         "schemas/data-cleanup-plan.schema.json",
		"data-compact-result":       "schemas/data-compact-result.schema.json",
		"journal-policy":            "schemas/journal-policy.schema.json",
		"data-inventory":            "schemas/data-inventory.schema.json",
		"delegate-request":          "schemas/delegate-request.schema.json",
		"delegate-result":           "schemas/delegate-result.schema.json",
		"error":                     "schemas/error.schema.json",
		"error-line":                "schemas/error-line.schema.json",
		"event":                     "schemas/event.schema.json",
		"event-page":                "schemas/event-page.schema.json",
		"execution":                 "schemas/execution.schema.json",
		"fanout-manifest":           "schemas/fanout-manifest.schema.json",
		"children-result":           "schemas/children-result.schema.json",
		"identity-report":           "schemas/identity-report.schema.json",
		"recent-result":             "schemas/recent-result.schema.json",
		"reconcile-plan":            "schemas/reconcile-plan.schema.json",
		"launch-recipe-report":      "schemas/launch-recipe-report.schema.json",
		"live-catalog-report":       "schemas/live-catalog-report.schema.json",
		"cloud-auth-report":         "schemas/cloud-auth-report.schema.json",
		"inbox-result":              "schemas/inbox-result.schema.json",
		"knowledge-source":          "schemas/knowledge-source.schema.json",
		"outcome":                   "schemas/outcome.schema.json",
		"skill-pack":                "schemas/skill-pack.schema.json",
		"skill-pack-report":         "schemas/skill-pack-report.schema.json",
		"skill-prune-report":        "schemas/skill-prune-report.schema.json",
		"steer-result":              "schemas/steer-result.schema.json",
		"subscription":              "schemas/subscription.schema.json",
		"task-contract-input":       "schemas/task-contract-input.schema.json",
		"workspace-owners":          "schemas/workspace-owners.schema.json",
	}
	if len(document.Result.Schemas) != len(want) {
		t.Fatalf("schema count=%d want=%d: %#v", len(document.Result.Schemas), len(want), document.Result.Schemas)
	}
	root := schemaRepositoryRoot(t)
	for _, item := range document.Result.Schemas {
		expectedVersion := 1
		if item.Name == "anx-registration" {
			expectedVersion = 5
		}
		if item.Version != expectedVersion || want[item.Name] != item.File {
			t.Fatalf("unexpected schema listing item: %#v", item)
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(item.File))); err != nil {
			t.Fatalf("listed schema %q is not present: %v", item.File, err)
		}
		delete(want, item.Name)
	}
	if len(want) != 0 {
		t.Fatalf("schemas missing from listing: %#v", want)
	}
}

func TestNewSchemaDocumentsDeclareDraftAndRequiredShape(t *testing.T) {
	root := schemaRepositoryRoot(t)
	expected := map[string][]string{
		"identity-report.schema.json":    {"schema_version", "provider", "native_session", "execution", "environment", "capabilities", "harnesses"},
		"await-any-result.schema.json":   {"execution_id", "state", "adapter", "matched_kind", "trigger_at", "pending_matches", "watched", "selector", "acknowledged"},
		"callback-envelope.schema.json":  {"schema_version", "delivery_id", "subscription_id", "event_id", "event_dedupe_key", "attempt", "sent_at", "expires_at", "nonce", "event"},
		"context-result.schema.json":     {"bundle_revision", "matches"},
		"continue-result.schema.json":    {"continues", "resolved", "request_sha256", "reused", "continuation"},
		"steer-result.schema.json":       {"id", "adapter", "state"},
		"event-page.schema.json":         {"events", "scanned", "filtered", "page_limit"},
		"fanout-manifest.schema.json":    {"schema_version", "children"},
		"inbox-result.schema.json":       {"executions", "count", "total", "has_more", "host_local", "as_of", "stale_after_seconds"},
		"reconcile-plan.schema.json":     {"schema_version", "mode", "applied", "as_of", "plan_digest", "journal_host_match", "stale_after_seconds", "collect_older_than_seconds", "include_failures", "include_legacy_unproven", "legacy_stale_after_seconds", "adapter", "labels", "orphan", "legacy_orphan", "collect", "multica", "unchanged", "unproven"},
		"outcome.schema.json":            {"schema_version", "execution_id", "revision", "state", "availability", "recorded_at", "source", "result_ref"},
		"skill-pack.schema.json":         {"schema_version", "skills"},
		"skill-pack-report.schema.json":  {"schema_version", "healthy", "source", "manifest_sha256", "actions", "changed", "applied", "unsupported", "conflicts"},
		"skill-prune-report.schema.json": {"schema_version", "operation", "source", "manifest_sha256", "harnesses", "entries", "skipped", "clean", "drifted", "unmarked", "digest", "applied", "reason", "pruned"},
		"subscription.schema.json":       {"id", "origin_host_id", "filter", "destination", "expires_at", "cursor", "state", "auto_expire_on_terminal"},
		"workspace-owners.schema.json":   {"schema_version", "authority", "ownership_semantics", "exclusive", "host_local", "owners", "unattributed_nonterminal_count", "evidence_complete"},
	}
	for filename, required := range expected {
		data, err := os.ReadFile(filepath.Join(root, "schemas", filename))
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Schema string   `json:"$schema"`
			ID     string   `json:"$id"`
			Req    []string `json:"required"`
		}
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatalf("%s: %v", filename, err)
		}
		if schema.Schema != "https://json-schema.org/draft/2020-12/schema" || schema.ID == "" {
			t.Fatalf("%s missing draft/id: %#v", filename, schema)
		}
		seen := map[string]bool{}
		for _, field := range schema.Req {
			seen[field] = true
		}
		for _, field := range required {
			if !seen[field] {
				t.Errorf("%s missing required field %q", filename, field)
			}
		}
	}
}

func TestAcknowledgementFieldsAreDeclaredOnStatusAndRecentSchemas(t *testing.T) {
	root := schemaRepositoryRoot(t)
	execution := schemaProperties(t, filepath.Join(root, "schemas", "execution.schema.json"))
	assertAcknowledgementProperties(t, "execution.schema.json", execution)
	recent := schemaProperties(t, filepath.Join(root, "schemas", "recent-result.schema.json"))
	raw, ok := recent["executions"]
	if !ok {
		t.Fatal("recent-result schema has no executions")
	}
	var executions struct {
		Items struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &executions); err != nil {
		t.Fatal(err)
	}
	assertAcknowledgementProperties(t, "recent-result.schema.json executions.items", executions.Items.Properties)
}

func schemaProperties(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	return document.Properties
}

func assertAcknowledgementProperties(t *testing.T, where string, properties map[string]json.RawMessage) {
	t.Helper()
	for _, name := range []string{"acknowledgement_source", "acknowledged_at"} {
		if _, ok := properties[name]; !ok {
			t.Errorf("%s does not declare %s", where, name)
		}
	}
	var source struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(properties["acknowledgement_source"], &source); err != nil {
		t.Fatal(err)
	}
	want := []string{"result", "await", "bulk_reconciled"}
	if len(source.Enum) != len(want) {
		t.Fatalf("%s acknowledgement_source enum=%v", where, source.Enum)
	}
	for i := range want {
		if source.Enum[i] != want[i] {
			t.Fatalf("%s acknowledgement_source enum=%v", where, source.Enum)
		}
	}
}

// assertResultMatchesSchemaShape keeps a command's result builder and its
// normative schema from drifting: every emitted member, at the top level and
// in the named nested objects, must be declared, and every required member
// must be present.
func assertResultMatchesSchemaShape(t *testing.T, out, filename string, nested ...string) {
	t.Helper()
	var envelope struct {
		OK     bool           `json:"ok"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil || !envelope.OK {
		t.Fatalf("not a success envelope (%v): %s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(schemaRepositoryRoot(t), "schemas", filename))
	if err != nil {
		t.Fatal(err)
	}
	type object struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	check := func(where string, schema object, value map[string]any) {
		for key := range value {
			if _, ok := schema.Properties[key]; !ok {
				t.Errorf("%s: %s emits %q, which the schema does not declare", filename, where, key)
			}
		}
		for _, key := range schema.Required {
			if _, ok := value[key]; !ok {
				t.Errorf("%s: %s is missing required %q", filename, where, key)
			}
		}
	}
	var root object
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	check("result", root, envelope.Result)
	for _, name := range nested {
		value, ok := envelope.Result[name].(map[string]any)
		if !ok {
			t.Errorf("%s: result has no %q object", filename, name)
			continue
		}
		var child object
		if err := json.Unmarshal(root.Properties[name], &child); err != nil {
			t.Fatal(err)
		}
		check(name, child, value)
	}
}

func TestSchemaNameShowsThatSchemaAndPointsToDelegateHelp(t *testing.T) {
	var stdout bytes.Buffer
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	if problem := (&app{}).schemaCommand(renderer, []string{"delegate-request"}); problem != nil {
		t.Fatal(problem)
	}
	var document struct {
		OK     bool `json:"ok"`
		Result struct {
			Schema struct {
				Name string `json:"name"`
				File string `json:"file"`
			} `json:"schema"`
		} `json:"result"`
		NextActions []struct {
			Argv []string `json:"argv"`
		} `json:"next_actions"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if !document.OK || document.Result.Schema.Name != "delegate-request" || document.Result.Schema.File != "schemas/delegate-request.schema.json" {
		t.Fatalf("schema=%#v", document)
	}
	found := false
	for _, action := range document.NextActions {
		if len(action.Argv) == 3 && action.Argv[1] == "help" && action.Argv[2] == "delegate" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing delegate help action: %#v", document.NextActions)
	}
}

func TestSchemaUnknownNameIsNotFoundWithListAction(t *testing.T) {
	var stdout bytes.Buffer
	renderer := output.Renderer{Mode: output.JSON, Writer: &stdout}
	problem := (&app{}).schemaCommand(renderer, []string{"missing-schema"})
	if problem == nil || problem.Code != output.CodeNotFound || len(problem.NextActions) != 1 || problem.NextActions[0].Argv[1] != "schema" {
		t.Fatalf("problem=%#v", problem)
	}
}
