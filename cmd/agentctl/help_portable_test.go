package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHelpPortableListsAndServesEmbeddedReferences(t *testing.T) {
	var stdout, stderr bytes.Buffer
	a := testApp(&stdout, &stderr)
	if code := a.run(context.Background(), []string{"--output", "json", "help", "portable"}); code != 0 {
		t.Fatalf("list exit=%d output=%s", code, stdout.String())
	}
	var list struct {
		OK     bool `json:"ok"`
		Result struct {
			References []struct {
				Topic string `json:"topic"`
				Bytes int    `json:"bytes"`
			} `json:"references"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if !list.OK || len(list.Result.References) == 0 {
		t.Fatalf("list=%#v", list)
	}
	for _, reference := range list.Result.References {
		stdout.Reset()
		if code := a.run(context.Background(), []string{"help", "portable", reference.Topic, "--output", "text"}); code != 0 {
			t.Fatalf("%s exit=%d output=%s", reference.Topic, code, stdout.String())
		}
		if stdout.Len() != reference.Bytes || !strings.Contains(stdout.String(), "agentctl help") {
			t.Fatalf("%s text body bytes=%d want=%d", reference.Topic, stdout.Len(), reference.Bytes)
		}
	}
	stdout.Reset()
	if code := a.run(context.Background(), []string{"--output", "json", "help", "portable", "structured-delegation.md"}); code != 0 {
		t.Fatalf("suffix exit=%d output=%s", code, stdout.String())
	}
	var one struct {
		Result struct {
			Topic string `json:"topic"`
			Body  string `json:"body"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &one); err != nil {
		t.Fatal(err)
	}
	if one.Result.Topic != "structured-delegation" || !strings.Contains(one.Result.Body, "## Structured delegation") {
		t.Fatalf("one=%#v", one.Result.Topic)
	}
	stdout.Reset()
	if code := a.run(context.Background(), []string{"--output", "json", "help", "portable", "missing-topic"}); code != 3 {
		t.Fatalf("missing exit=%d output=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), `"available"`) {
		t.Fatalf("missing topic did not list available references: %s", stdout.String())
	}
}
