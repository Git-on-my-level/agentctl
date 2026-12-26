package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"github.com/Git-on-my-level/agentctl/internal/subscription"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

func durableTestSubscription(id string) subscription.Subscription {
	return subscription.Subscription{
		ID: id, Origin: durableTestID(ids.TypeHost, 100),
		Filter:      subscription.EventFilter{ExecutionIDs: []string{durableTestID(ids.TypeExecution, 91)}},
		Destination: callback.Destination{Kind: callback.DestinationStdout},
		State:       subscription.StateActive,
	}
}

func durableTestID(typ ids.Type, payload uint64) string {
	id, err := ids.FromPayload(typ, payload)
	if err != nil {
		panic(err)
	}
	return id.String()
}

func TestSubscriptionPutUpdateCASAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	generator := &sequenceGenerator{next: map[ids.Type]uint64{ids.TypeHost: 100, ids.TypeExecution: 2, ids.TypeEvent: 3, ids.TypeSubscription: 4, ids.TypeDelivery: 5}}
	now := time.Date(2026, 8, 10, 18, 0, 0, 0, time.UTC)
	j, err := Open(path, Options{Generator: generator, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	subID := durableTestID(ids.TypeSubscription, 100)
	created, reused, err := j.PutSubscription(ctx, durableTestSubscription(subID))
	if err != nil || reused || created.ID != subID {
		t.Fatalf("created=%#v reused=%v err=%v", created, reused, err)
	}
	if _, reused, err := j.PutSubscription(ctx, durableTestSubscription(subID)); err != nil || !reused {
		t.Fatalf("idempotent put reused=%v err=%v", reused, err)
	}
	changed := created
	changed.State = subscription.StatePaused
	if _, err := j.UpdateSubscription(ctx, changed, 0); !errors.Is(err, ErrSubscriptionConflict) {
		t.Fatalf("zero CAS err=%v", err)
	}
	record, err := j.GetSubscriptionRecord(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := j.UpdateSubscription(ctx, changed, record.Revision)
	if err != nil || updated.State != subscription.StatePaused {
		t.Fatalf("updated=%#v err=%v", updated, err)
	}
	if _, err := j.UpdateSubscription(ctx, changed, record.Revision); !errors.Is(err, ErrSubscriptionConflict) {
		t.Fatalf("stale CAS err=%v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(path, Options{Generator: generator, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	got, err := j.GetSubscription(ctx, created.ID)
	if err != nil || got.State != subscription.StatePaused {
		t.Fatalf("restarted subscription=%#v err=%v", got, err)
	}
}

func TestOutboxAtomicDedupeConcurrencyAndDeterministicDueOrder(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	subID := durableTestID(ids.TypeSubscription, 100)
	if _, _, err := j.PutSubscription(ctx, durableTestSubscription(subID)); err != nil {
		t.Fatal(err)
	}
	eventOne := durableTestID(ids.TypeEvent, 200)
	deliveryOne := durableTestID(ids.TypeDelivery, 300)
	request := DeliveryRequest{DeliveryID: deliveryOne, SubscriptionID: subID, EventID: eventOne, EventDedupeKey: "sha256:" + strings.Repeat("1", 64), Payload: []byte(`{"event":"one"}`), CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	const workers = 16
	results := make(chan DeliveryRecord, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			item, _, err := j.EnqueueDelivery(ctx, request)
			if err != nil {
				errs <- err
				return
			}
			results <- item
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for item := range results {
		if item.ID != request.DeliveryID || string(item.Payload) != string(request.Payload) {
			t.Fatalf("unexpected concurrent result=%#v", item)
		}
	}
	if pending, err := j.ListPendingDeliveries(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("pending=%#v err=%v", pending, err)
	}
	second := request
	second.DeliveryID = durableTestID(ids.TypeDelivery, 301)
	second.EventID = durableTestID(ids.TypeEvent, 201)
	second.EventDedupeKey = "sha256:" + strings.Repeat("2", 64)
	second.NextAttemptAt = now.Add(-time.Second)
	second.CreatedAt = now.Add(time.Second)
	second.Payload = []byte(`{"event":"two"}`)
	if _, _, err := j.EnqueueDelivery(ctx, second); err != nil {
		t.Fatal(err)
	}
	due, err := j.ListDueDeliveries(ctx, now, 0)
	if err != nil || len(due) != 2 || due[0].ID != second.DeliveryID || due[1].ID != request.DeliveryID {
		t.Fatalf("due order=%#v err=%v", due, err)
	}
}

func TestOutboxReceiptRetryPauseDeadLetterAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(testutil.TempDir(t), "state", "journal.db")
	now := time.Date(2026, 8, 10, 18, 0, 0, 0, time.UTC)
	generator := &sequenceGenerator{next: map[ids.Type]uint64{ids.TypeHost: 100, ids.TypeExecution: 2, ids.TypeEvent: 3, ids.TypeSubscription: 4, ids.TypeDelivery: 5}}
	j, err := Open(path, Options{Generator: generator, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	subID := durableTestID(ids.TypeSubscription, 100)
	if _, _, err := j.PutSubscription(ctx, durableTestSubscription(subID)); err != nil {
		t.Fatal(err)
	}
	item, _, err := j.EnqueueDelivery(ctx, DeliveryRequest{DeliveryID: durableTestID(ids.TypeDelivery, 400), SubscriptionID: subID, EventID: durableTestID(ids.TypeEvent, 500), EventDedupeKey: "sha256:" + strings.Repeat("3", 64), Payload: []byte(`{"ok":true}`), CreatedAt: now, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	receipt := DeliveryReceipt{ReceiverID: "receiver-a", EventDedupeKey: item.EventDedupeKey, StatusCode: 204, ResponseDigest: "sha256:response"}
	if err := j.AckDelivery(ctx, item.ID, receipt); err != nil {
		t.Fatal(err)
	}
	if err := j.AckDelivery(ctx, item.ID, DeliveryReceipt{ReceiverID: receipt.ReceiverID, EventDedupeKey: receipt.EventDedupeKey, StatusCode: receipt.StatusCode, ResponseDigest: receipt.ResponseDigest}); err != nil {
		t.Fatalf("idempotent ack metadata err=%v", err)
	}
	if err := j.Ack(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	gotReceipt, err := j.GetDeliveryReceipt(ctx, item.ID)
	if err != nil || gotReceipt.ReceiverID != receipt.ReceiverID || gotReceipt.StatusCode != 204 {
		t.Fatalf("receipt=%#v err=%v", gotReceipt, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(path, Options{Generator: generator, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if got, err := j.GetDelivery(ctx, item.ID); err != nil || got.State != callback.DeliveryAcked {
		t.Fatalf("restarted delivery=%#v err=%v", got, err)
	}
	if _, err := j.GetDeliveryReceipt(ctx, item.ID); err != nil {
		t.Fatalf("restarted receipt err=%v", err)
	}

	idsForTest := []struct{ delivery, event, dedupe string }{
		{durableTestID(ids.TypeDelivery, 401), durableTestID(ids.TypeEvent, 501), "sha256:" + strings.Repeat("4", 64)},
		{durableTestID(ids.TypeDelivery, 402), durableTestID(ids.TypeEvent, 502), "sha256:" + strings.Repeat("5", 64)},
		{durableTestID(ids.TypeDelivery, 403), durableTestID(ids.TypeEvent, 503), "sha256:" + strings.Repeat("6", 64)},
	}
	for _, item := range idsForTest {
		if _, _, err := j.EnqueueDelivery(ctx, DeliveryRequest{DeliveryID: item.delivery, SubscriptionID: subID, EventID: item.event, EventDedupeKey: item.dedupe, Payload: []byte(`{"ok":true}`), CreatedAt: now, TTL: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Retry(ctx, idsForTest[0].delivery, now.Add(time.Minute), "temporary network failure"); err != nil {
		t.Fatal(err)
	}
	if got, _ := j.GetDelivery(ctx, idsForTest[0].delivery); got.Attempts != 1 || got.State != callback.DeliveryRetry {
		t.Fatalf("retry state=%#v", got)
	}
	if err := j.PauseDelivery(ctx, idsForTest[1].delivery, "credentials unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := j.DeadLetter(ctx, idsForTest[2].delivery, "permanent destination error"); err != nil {
		t.Fatal(err)
	}
	if got, _ := j.GetDelivery(ctx, idsForTest[2].delivery); got.State != callback.DeliveryDeadLetter || got.DeadLetterWhy == "" {
		t.Fatalf("dead state=%#v", got)
	}
}

func TestSubscriptionFanoutUsesNormalizedEnvelopeAndExactFilters(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	execution, _, err := j.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	subID := durableTestID(ids.TypeSubscription, 800)
	sub := durableTestSubscription(subID)
	sub.Filter.ExecutionIDs = []string{execution.ID.String()}
	sub.Filter.Kinds = []string{string(model.EventStarted)}
	if _, _, err := j.PutSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}
	eventID := durableTestID(ids.TypeEvent, 801)
	event := model.Event{SchemaVersion: model.SchemaVersion, ID: ids.EventID(eventID), OriginHostID: execution.OriginHostID, ExecutionID: execution.ID, Sequence: 1, Ordering: model.OrderingObservation, Kind: model.EventStarted, Authority: execution.Authority, Adapter: execution.Adapter, ObservedAt: now, DedupeKey: hash('a'), DedupeVersion: 1, Payload: map[string]any{"accepted": true}}
	projection := []byte(`{"raw_projection":"must-not-ship"}`)
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		return enqueueMatchingSubscriptionsTx(tx, &event, projection, now, j.generator)
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := j.ListPendingDeliveries(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending=%#v err=%v", pending, err)
	}
	var envelope callback.Envelope
	if err := json.Unmarshal(pending[0].Payload, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.SubscriptionID != subID || envelope.EventID != eventID || string(envelope.Event) == string(projection) || strings.Contains(string(envelope.Event), "raw_projection") {
		t.Fatalf("unexpected callback envelope=%s", pending[0].Payload)
	}
	if _, _, err := j.EnqueueDelivery(ctx, DeliveryRequest{DeliveryID: durableTestID(ids.TypeDelivery, 802), SubscriptionID: subID, EventID: eventID, EventDedupeKey: event.DedupeKey, Payload: pending[0].Payload, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if pending, err := j.ListPendingDeliveries(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("dedupe fanout pending=%#v err=%v", pending, err)
	}
}

func TestAcknowledgedEventStaysInJournalUnlessKindIsExplicit(t *testing.T) {
	ctx := context.Background()
	journal, _, now := openTestJournal(t)
	created, _, err := journal.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	put := func(payload uint64, kinds []string) string {
		t.Helper()
		sub := durableTestSubscription(durableTestID(ids.TypeSubscription, payload))
		sub.Filter.ExecutionIDs = []string{created.ID.String()}
		sub.Filter.Kinds = kinds
		stored, _, err := journal.PutSubscription(ctx, sub)
		if err != nil {
			t.Fatal(err)
		}
		return stored.ID
	}
	broad := put(830, nil)
	defaults := put(831, []string{string(model.EventTerminal), string(model.EventAttention), string(model.EventArtifact)})
	explicit := put(832, []string{string(model.EventAcknowledged)})
	withTerminal := put(833, []string{string(model.EventTerminal), string(model.EventAcknowledged)})
	key, projection := semanticEvent(t, created.Adapter, map[string]any{"event": "started"})
	started := model.Event{ExecutionID: created.ID, Authority: created.Authority, Adapter: created.Adapter, Ordering: model.OrderingObservation, Kind: model.EventStarted, ObservedAt: now, DedupeKey: key, DedupeVersion: 1, Payload: map[string]any{"accepted": true}}
	if _, _, err := journal.AppendEvent(ctx, started, projection); err != nil {
		t.Fatal(err)
	}
	terminalAt := now.Add(time.Second)
	completed := created
	completed.State = model.StateCompleted
	completed.Liveness = model.LivenessExited
	completed.TerminalAt = &terminalAt
	completed.UpdatedAt = terminalAt
	completed.Observation.ObservedAt = terminalAt
	if _, err := journal.UpdateExecution(ctx, completed, created.Revision); err != nil {
		t.Fatal(err)
	}
	if _, _, err := journal.AcknowledgeExecution(ctx, created.ID, AcknowledgementBulk); err != nil {
		t.Fatal(err)
	}
	events, err := journal.ListEvents(ctx, created.ID, contracts.EventQuery{})
	if err != nil {
		t.Fatal(err)
	}
	journaled := false
	for _, event := range events {
		if event.Kind == model.EventAcknowledged {
			journaled = true
		}
	}
	if !journaled {
		t.Fatal("acknowledged event was not journaled")
	}
	pending, err := journal.ListPendingDeliveries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, delivery := range pending {
		got[delivery.SubscriptionID]++
	}
	if got[broad] != 1 || got[defaults] != 0 || got[explicit] != 1 || got[withTerminal] != 1 || len(pending) != 3 {
		t.Fatalf("deliveries=%v pending=%d", got, len(pending))
	}
}

func TestLegacyDirectAuthorityFilterMatchesNativeEvent(t *testing.T) {
	now := time.Now().UTC()
	value := subscription.Subscription{State: subscription.StateActive, ExpiresAt: now.Add(time.Hour), Filter: subscription.EventFilter{Authority: "direct"}}
	event := &model.Event{Authority: model.AuthorityNative}
	if !matchesEventScope(value, event, now, nil) {
		t.Fatal("legacy direct authority did not match native event")
	}
	value.Filter.Authority = "unknown"
	if matchesEventScope(value, event, now, nil) {
		t.Fatal("unknown authority unexpectedly matched")
	}
}

func TestSubscriptionAutoExpiresOnlyAfterTerminalAcknowledgement(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	execution, _, err := j.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	autoID := durableTestID(ids.TypeSubscription, 820)
	auto := durableTestSubscription(autoID)
	auto.Filter.ExecutionIDs = []string{execution.ID.String()}
	auto.Filter.Kinds = []string{string(model.EventTerminal)}
	auto.AutoExpireOnTerminal = true
	if _, _, err := j.PutSubscription(ctx, auto); err != nil {
		t.Fatal(err)
	}
	keepID := durableTestID(ids.TypeSubscription, 821)
	keep := durableTestSubscription(keepID)
	keep.Filter.ExecutionIDs = []string{execution.ID.String()}
	keep.Filter.Kinds = []string{string(model.EventTerminal)}
	keep.AutoExpireOnTerminal = false
	if _, _, err := j.PutSubscription(ctx, keep); err != nil {
		t.Fatal(err)
	}
	terminalState := model.StateCompleted
	event := model.Event{SchemaVersion: model.SchemaVersion, ID: ids.EventID(durableTestID(ids.TypeEvent, 822)), OriginHostID: execution.OriginHostID, ExecutionID: execution.ID, Sequence: 1, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &terminalState, Authority: execution.Authority, Adapter: execution.Adapter, ObservedAt: now, DedupeKey: hash('f'), DedupeVersion: 1, Payload: map[string]any{"status": "completed"}}
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		return enqueueMatchingSubscriptionsTx(tx, &event, []byte(`{"terminal":true}`), now, j.generator)
	}); err != nil {
		t.Fatal(err)
	}
	autoBeforeAck, err := j.GetSubscription(ctx, autoID)
	if err != nil || autoBeforeAck.State != subscription.StateActive {
		t.Fatalf("subscription stopped before acknowledgement=%#v err=%v", autoBeforeAck, err)
	}
	keepAfter, err := j.GetSubscription(ctx, keepID)
	if err != nil || keepAfter.State != subscription.StateActive {
		t.Fatalf("kept subscription=%#v err=%v", keepAfter, err)
	}
	pending, err := j.ListPendingDeliveries(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("terminal deliveries=%#v err=%v", pending, err)
	}
	var autoDelivery string
	for _, delivery := range pending {
		if delivery.SubscriptionID == autoID {
			autoDelivery = delivery.ID
		}
	}
	if autoDelivery == "" {
		t.Fatal("auto-expiring subscription has no terminal delivery")
	}
	if err := j.AckDelivery(ctx, autoDelivery, DeliveryReceipt{}); err != nil {
		t.Fatal(err)
	}
	autoAfterAck, err := j.GetSubscription(ctx, autoID)
	if err != nil || autoAfterAck.State != subscription.StateStopped {
		t.Fatalf("acknowledged subscription=%#v err=%v", autoAfterAck, err)
	}
	keepAfter, err = j.GetSubscription(ctx, keepID)
	if err != nil || keepAfter.State != subscription.StateActive {
		t.Fatalf("kept subscription changed after another ack=%#v err=%v", keepAfter, err)
	}
}

func TestSubscriptionReadsExposeEffectiveExpiredState(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	value := durableTestSubscription(durableTestID(ids.TypeSubscription, 823))
	value.ExpiresAt = now.Add(time.Minute)
	if _, _, err := j.PutSubscription(ctx, value); err != nil {
		t.Fatal(err)
	}
	j.clock = func() time.Time { return now.Add(2 * time.Minute) }
	shown, err := j.GetSubscription(ctx, value.ID)
	if err != nil || shown.State != subscription.StateExpired {
		t.Fatalf("expired subscription=%#v err=%v", shown, err)
	}
	listed, err := j.ListSubscriptions(ctx)
	if err != nil || len(listed) != 1 || listed[0].State != subscription.StateExpired {
		t.Fatalf("expired subscription list=%#v err=%v", listed, err)
	}
}

func TestLabelPrefixSubscriptionMatchesExistingAndFutureExecutions(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	create := func(labels ...string) model.Execution {
		t.Helper()
		value := sampleExecution(now)
		value.Labels = labels
		created, _, err := j.CreateExecution(ctx, value, contracts.MutationKey{})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	existing := create("lane.alpha", "review")
	subscriptionID := durableTestID(ids.TypeSubscription, 830)
	value := durableTestSubscription(subscriptionID)
	value.Filter = subscription.EventFilter{LabelPrefix: "lane.", Kinds: []string{string(model.EventTerminal)}}
	// Even if a caller asks for auto-expiry, a label scope must outlive one terminal.
	value.AutoExpireOnTerminal = true
	if _, _, err := j.PutSubscription(ctx, value); err != nil {
		t.Fatal(err)
	}
	future := create("lane.beta")
	unrelated := create("other.lane")
	unlabeled := create()
	terminalState := model.StateCompleted
	for i, execution := range []model.Execution{existing, future, unrelated, unlabeled} {
		event := model.Event{SchemaVersion: model.SchemaVersion, ID: ids.EventID(durableTestID(ids.TypeEvent, uint64(840+i))), OriginHostID: execution.OriginHostID, ExecutionID: execution.ID, Sequence: 1, Ordering: model.OrderingObservation, Kind: model.EventTerminal, State: &terminalState, Authority: execution.Authority, Adapter: execution.Adapter, ObservedAt: now, DedupeKey: hash(byte('a' + i)), DedupeVersion: 1, Payload: map[string]any{"status": "completed"}}
		if err := j.db.Update(func(tx *bbolt.Tx) error {
			return enqueueMatchingSubscriptionsTx(tx, &event, []byte(`{"terminal":true}`), now, j.generator)
		}); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := j.ListPendingDeliveries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	matched := map[string]bool{}
	for _, delivery := range pending {
		if delivery.SubscriptionID != subscriptionID {
			t.Fatalf("unexpected subscription delivery %#v", delivery)
		}
		matched[delivery.ExecutionID] = true
	}
	if len(pending) != 2 || !matched[existing.ID.String()] || !matched[future.ID.String()] {
		t.Fatalf("label-prefix deliveries=%v", matched)
	}
	if err := j.AckDelivery(ctx, pending[0].ID, DeliveryReceipt{}); err != nil {
		t.Fatal(err)
	}
	after, err := j.GetSubscription(ctx, subscriptionID)
	if err != nil || after.State != subscription.StateActive {
		t.Fatalf("label-prefix subscription stopped after one terminal: %#v err=%v", after, err)
	}
}

// A journal is shared across releases: a subscription this release cannot read
// must cost only its own delivery, never the event being appended.
func TestFanoutSkipsSubscriptionsFromAnotherRelease(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	execution, _, err := j.CreateExecution(ctx, sampleExecution(now), contracts.MutationKey{})
	if err != nil {
		t.Fatal(err)
	}
	known := durableTestSubscription(durableTestID(ids.TypeSubscription, 900))
	known.Filter.ExecutionIDs = []string{execution.ID.String()}
	known.Filter.Kinds = []string{string(model.EventStarted)}
	if _, _, err := j.PutSubscription(ctx, known); err != nil {
		t.Fatal(err)
	}
	foreign := func(payload uint64, filter map[string]any) {
		t.Helper()
		id := durableTestID(ids.TypeSubscription, payload)
		base, err := json.Marshal(SubscriptionRecord{Subscription: durableTestSubscription(id), CreatedAt: now, UpdatedAt: now, Revision: 1})
		if err != nil {
			t.Fatal(err)
		}
		var record map[string]any
		if err := json.Unmarshal(base, &record); err != nil {
			t.Fatal(err)
		}
		record["subscription"].(map[string]any)["filter"] = filter
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.db.Update(func(tx *bbolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists(bSubscriptions)
			if err != nil {
				return err
			}
			return bucket.Put([]byte(id), raw)
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Reads as an empty filter here, as label_prefix did to releases before it.
	foreign(901, map[string]any{"future_scope": "lane."})
	// Passes validation once the unknown field is dropped, and would then match every native event.
	foreign(902, map[string]any{"authority": "native", "future_scope": "lane."})

	event := model.Event{SchemaVersion: model.SchemaVersion, ID: ids.EventID(durableTestID(ids.TypeEvent, 903)), OriginHostID: execution.OriginHostID, ExecutionID: execution.ID, Sequence: 1, Ordering: model.OrderingObservation, Kind: model.EventStarted, Authority: execution.Authority, Adapter: execution.Adapter, ObservedAt: now, DedupeKey: hash('b'), DedupeVersion: 1, Payload: map[string]any{"accepted": true}}
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		return enqueueMatchingSubscriptionsTx(tx, &event, []byte(`{}`), now, j.generator)
	}); err != nil {
		t.Fatalf("an unreadable subscription failed the append: %v", err)
	}
	pending, err := j.ListPendingDeliveries(ctx)
	if err != nil || len(pending) != 1 || pending[0].SubscriptionID != known.ID {
		t.Fatalf("pending=%#v err=%v: only the readable subscription should deliver", pending, err)
	}

	if err := j.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bSubscriptions).Put([]byte(durableTestID(ids.TypeSubscription, 904)), []byte("{not json"))
	}); err != nil {
		t.Fatal(err)
	}
	err = j.db.Update(func(tx *bbolt.Tx) error {
		return enqueueMatchingSubscriptionsTx(tx, &event, []byte(`{}`), now, j.generator)
	})
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("unparsable record must stay corruption, got %v", err)
	}
}

func TestPutSubscriptionOnExpiredExistingDoesNotReportCorrupt(t *testing.T) {
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	subID := durableTestID(ids.TypeSubscription, 950)
	first := durableTestSubscription(subID)
	first.ExpiresAt = now.Add(time.Minute)
	if _, _, err := j.PutSubscription(ctx, first); err != nil {
		t.Fatal(err)
	}
	j.clock = func() time.Time { return now.Add(2 * time.Minute) }
	second := durableTestSubscription(subID)
	second.ExpiresAt = now.Add(10 * time.Minute)
	_, _, err := j.PutSubscription(ctx, second)
	if !errors.Is(err, ErrSubscriptionConflict) || errors.Is(err, ErrCorrupt) {
		t.Fatalf("PutSubscription against expired subscription err = %v, want ErrSubscriptionConflict (not ErrCorrupt)", err)
	}
}
