package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"go.etcd.io/bbolt"
)

const headerTestID = "exec-abandon-abandon-abandon-abandon-absorb-donkey"

// headerCases cover encoder output and the JSON shapes where a top-level
// scanner could diverge from encoding/json: nesting, escapes inside skipped
// strings, duplicates, nulls, whitespace, case-folded and escaped keys.
var headerCases = []string{
	`{}`,
	`{"id":"` + headerTestID + `","created_at":"2026-12-01T10:00:00.123456789Z","state":"running","liveness":"alive","adapter":"codex","labels":["a","b"]}`,
	`{"labels":null,"state":"completed"}`,
	` {"adapter" : "codex" , "labels" : [ ] } `,
	`{"capabilities":{"items":[{"name":"x}","note":"]\"{"}]},"state":"failed"}`,
	`{"task_contract":{"objective_summary":"say \"state\":\"bogus\" {[","x":[1,2,{"y":"}"}]},"adapter":"claude-code"}`,
	`{"state":"running","state":"completed"}`,
	`{"labels":["a"],"labels":["b","c"]}`,
	`{"adapter":"codex","adapter":null}`,
	`{"State":"completed"}`,
	`{"ADAPTER":"x","adapter":"y"}`,
	`{"st\u0061te":"completed"}`,
	`{"ſtate":"completed"}`,
	`{"revision":12,"progress_at":null,"ok":true,"neg":-1.5e3,"state":"running"}`,
	`{"created_at":"not-a-time"}`,
	`{"state":5}`,
	`{"labels":"one"}`,
	`{"state":"running"} trailing`,
	`{"state":"running",}`,
	`{"state":"running"`,
	`["state","running"]`,
	`{"text":"\\","state":"running"}`,
	`{"text":"\\\"","state":"queued"}`,
}

func referenceHeader(raw []byte) (ExecutionHeader, error) {
	var value executionHeaderJSON
	err := json.Unmarshal(raw, &value)
	return value.header(), err
}

func assertHeaderMatchesReference(t *testing.T, raw []byte) {
	t.Helper()
	want, wantErr := referenceHeader(raw)
	var got ExecutionHeader
	gotErr := decodeExecutionHeader(raw, &got)
	if wantErr != nil {
		// A malformed header must not decode; skipped values are delimited,
		// not validated, so only header-relevant malformation is compared.
		if gotErr == nil && json.Valid(raw) {
			t.Fatalf("%s: reference failed (%v) but header decoded %+v", raw, wantErr, got)
		}
		return
	}
	if gotErr != nil {
		t.Fatalf("%s: header failed: %v", raw, gotErr)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got %+v\nwant %+v", raw, got, want)
	}
}

func TestDecodeExecutionHeaderMatchesEncodingJSON(t *testing.T) {
	for _, raw := range headerCases {
		assertHeaderMatchesReference(t, []byte(raw))
	}
	// The scanner itself (not the fallback) must handle encoder output.
	j, _, now := openTestJournal(t)
	e := sampleExecution(now)
	e.Labels = []string{"audit", "wave.3c"}
	objective := `quote " brace { bracket ] backslash \ unicode ü`
	e.TaskContract = &model.TaskContract{ObjectiveSummary: objective, SideEffectBoundary: "local"}
	created, _, err := j.CreateExecution(context.Background(), e, contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(created)
	if err != nil {
		t.Fatal(err)
	}
	var fast executionHeaderJSON
	if err := scanExecutionHeader(raw, &fast); err != nil {
		t.Fatalf("scanner rejected encoder output: %v", err)
	}
	want := ExecutionHeader{ID: created.ID, CreatedAt: created.CreatedAt, State: created.State, Liveness: created.Liveness, Adapter: created.Adapter, Labels: created.Labels}
	if !reflect.DeepEqual(fast.header(), want) {
		t.Fatalf("got %+v want %+v", fast.header(), want)
	}
	// Case-folded or escaped header keys must take the reference path.
	for _, raw := range []string{`{"State":"completed"}`, `{"st\u0061te":"completed"}`, `{"ſtate":"completed"}`} {
		if err := scanExecutionHeader([]byte(raw), &executionHeaderJSON{}); err == nil {
			t.Fatalf("scanner accepted %s", raw)
		}
	}
}

func FuzzDecodeExecutionHeader(f *testing.F) {
	for _, raw := range headerCases {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		assertHeaderMatchesReference(t, raw)
	})
}

func TestSelectExecutionsDecodesOnlyChosenInListOrder(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	var created []model.Execution
	for i := 0; i < 6; i++ {
		e := sampleExecution(now)
		at := now.Add(time.Duration(i%3) * time.Minute) // ties exercise ID order
		e.CreatedAt, e.UpdatedAt = at, at
		e.Labels = []string{"n" + strings.Repeat("x", i)}
		value, _, err := j.CreateExecution(ctx, e, contracts.MutationKey{})
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, value)
	}
	list, err := j.ListExecutions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var order []ids.ExecutionID
	selected, err := j.SelectExecutions(ctx, func(headers []ExecutionHeader) []ids.ExecutionID {
		for _, h := range headers {
			order = append(order, h.ID)
		}
		return []ids.ExecutionID{headers[len(headers)-1].ID, headers[0].ID}
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range list {
		if list[i].ID != order[i] {
			t.Fatalf("header order %v differs from ListExecutions at %d", order, i)
		}
	}
	if len(selected) != 2 || !reflect.DeepEqual(selected[0], list[len(list)-1]) || !reflect.DeepEqual(selected[1], list[0]) {
		t.Fatalf("selected executions differ from full decode")
	}
	if _, err := j.SelectExecutions(ctx, func([]ExecutionHeader) []ids.ExecutionID { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestAcknowledgementIndexForRejectsMismatchedIdentity(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	a := seedTerminalForRetention(t, j, now.Add(-time.Hour), contracts.MutationKey{})
	b := seedTerminalForRetention(t, j, now.Add(-time.Hour), contracts.MutationKey{})
	if _, _, err := j.AcknowledgeExecution(ctx, b.ID, AcknowledgementResult); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bAcknowledgements)
		return bucket.Put([]byte(a.ID.String()), bucket.Get([]byte(b.ID.String())))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := j.AcknowledgementIndexFor(ctx, []model.Execution{a}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("mismatched acknowledgement accepted: %v", err)
	}
	if _, err := j.AcknowledgementIndex(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("full index accepted mismatch: %v", err)
	}
}
