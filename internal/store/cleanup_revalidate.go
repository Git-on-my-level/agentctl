package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/subscription"
)

// Retention used to prove a delete safe by requiring that no transaction had
// committed since a paged protection scan began. Under sustained writes that
// proof never held, so retention deferred forever (#141). A delete now proves
// the target is still unprotected inside its own write transaction, with the
// committed state it is about to change. Unrelated writers no longer matter.
//
// Every protection selectCleanup derives for an execution T comes from one of:
//   - T's own records (execution, outcome, acknowledgement, terminal index,
//     status contact, events): compared byte for byte by remove;
//   - records in executions or idempotency that name T (graph links, request-key
//     replay, authority and attribution bindings, children index scopes): any
//     such record must be byte-identical to the one the snapshot judged;
//   - subscriptions, deliveries, receipts and ANX links: small buckets, re-evaluated
//     here with the same rules as selectCleanup.
//
// Execution IDs are canonical lowercase word IDs and are stored as plain JSON
// strings or literal key bytes, so a record that refers to T contains T's text.

// cleanupWitness holds the records naming a target that the snapshot judged.
type cleanupWitness struct {
	mentions map[string]map[string][]byte
	ackEpoch []byte
}

var cleanupMentionBuckets = [][]byte{bExecutions, bIdempotency}

var executionIDPrefix = []byte("exec-")

// eachExecutionMention reports the leading seven hyphen fields of every
// "exec-" run in raw. A real reference is an exact ID; a longer run that starts
// with an ID is reported as that ID too, which can only make revalidation more
// conservative.
func eachExecutionMention(raw []byte, fn func(id []byte)) {
	for offset := 0; ; {
		i := bytes.Index(raw[offset:], executionIDPrefix)
		if i < 0 {
			return
		}
		start := offset + i
		end, fields := start, 1
		for end < len(raw) {
			c := raw[end]
			if c == '-' {
				if fields == 7 {
					break
				}
				fields++
			} else if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
				break
			}
			end++
		}
		fn(raw[start:end])
		offset = start + len(executionIDPrefix)
	}
}

func recordMentions(key, raw []byte, targets map[string]bool) (hits []string) {
	seen := map[string]bool{}
	note := func(id []byte) {
		if targets[string(id)] && !seen[string(id)] {
			seen[string(id)] = true
			hits = append(hits, string(id))
		}
	}
	eachExecutionMention(key, note)
	eachExecutionMention(raw, note)
	return hits
}

// witnesses records, for every target, the snapshot records that name it.
func (s *cleanupSnapshot) witnesses(targets []string) (map[string]*cleanupWitness, error) {
	result := map[string]*cleanupWitness{}
	wanted := map[string]bool{}
	for _, id := range targets {
		wanted[id] = true
		result[id] = &cleanupWitness{mentions: map[string]map[string][]byte{}, ackEpoch: s.Bucket(bMetadata).Get(keyAckEpoch)}
		for _, name := range cleanupMentionBuckets {
			result[id].mentions[string(name)] = map[string][]byte{}
		}
	}
	if len(wanted) == 0 {
		return result, nil
	}
	// In-memory and bounded; it deliberately ignores the pass context so a
	// pass that ran out of time still hands its prepared candidates on.
	for _, name := range cleanupMentionBuckets {
		if err := s.Bucket(name).ForEach(func(key, raw []byte) error {
			for _, id := range recordMentions(key, raw, wanted) {
				result[id].mentions[string(name)][string(key)] = raw
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func cleanupReferenceChanged(id, reason string) error {
	return fmt.Errorf("%w: cleanup target %s acquired a protection (%s)", ErrConflict, id, reason)
}

// revalidateCleanupTx runs inside the delete transaction, before any mutation,
// for every target the commit touches. It holds the writer lock for one pass
// over executions and idempotency, so it is bounded by journal metadata size
// and never reads event history.
func revalidateCleanupTx(tx *bbolt.Tx, targets []*cleanupTarget, now time.Time, options CleanupOptions) error {
	byID := map[string]*cleanupTarget{}
	wanted := map[string]bool{}
	for _, target := range targets {
		if target.witness == nil {
			return fmt.Errorf("%w: cleanup target %s has no protection witness", ErrConflict, target.ExecutionID)
		}
		if !bytes.Equal(tx.Bucket(bMetadata).Get(keyAckEpoch), target.witness.ackEpoch) {
			return cleanupReferenceChanged(target.ExecutionID, "acknowledgement_epoch")
		}
		byID[target.ExecutionID] = target
		wanted[target.ExecutionID] = true
	}
	for _, link := range options.ANXRunLinks {
		if wanted[link.String()] {
			return cleanupReferenceChanged(link.String(), "anx_run_link")
		}
	}
	if bucket := tx.Bucket(bANXRunLinks); bucket != nil {
		for id := range wanted {
			if bucket.Get([]byte(id)) != nil {
				return cleanupReferenceChanged(id, "anx_run_link")
			}
		}
	}
	for _, name := range cleanupMentionBuckets {
		bucket := tx.Bucket(name)
		if bucket == nil {
			continue
		}
		if err := bucket.ForEach(func(key, raw []byte) error {
			if raw == nil {
				return nil
			}
			for _, id := range recordMentions(key, raw, wanted) {
				previous, ok := byID[id].witness.mentions[string(name)][string(key)]
				if !ok || !bytes.Equal(previous, raw) {
					return cleanupReferenceChanged(id, "reference_"+string(name))
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	eventOwner := func(eventID string) (string, error) {
		if eventID == "" {
			return "", nil
		}
		raw := tx.Bucket(bEvents).Get([]byte(eventID))
		if raw == nil {
			return "", nil
		}
		var stored storedEvent
		if err := json.Unmarshal(raw, &stored); err != nil {
			return "", corrupt(err)
		}
		return stored.Event.ExecutionID.String(), nil
	}
	if bucket := tx.Bucket(bSubscriptions); bucket != nil {
		if err := bucket.ForEach(func(_, raw []byte) error {
			var record SubscriptionRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return corrupt(err)
			}
			value := record.Subscription
			if !((value.State == subscription.StateActive || value.State == subscription.StatePaused) && (value.ExpiresAt.IsZero() || now.Before(value.ExpiresAt))) {
				return nil
			}
			if wanted[value.CoordinatorExecutionID] {
				return cleanupReferenceChanged(value.CoordinatorExecutionID, "active_subscription")
			}
			for _, other := range value.Filter.ExecutionIDs {
				if wanted[other] {
					return cleanupReferenceChanged(other, "active_subscription")
				}
			}
			owner, err := eventOwner(value.Cursor.EventID)
			if err != nil {
				return err
			}
			if wanted[owner] {
				return cleanupReferenceChanged(owner, "active_subscription_cursor")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	// Same rule as selectCleanup: a delivery with no execution id keeps the
	// execution stored on its event, and a missing event is corruption.
	// eventOwner stays limited to subscription cursors, where a missing event
	// has no owner. A receipt key must match an outbox or dead-letter row.
	deliveryKeys := map[string]bool{}
	for _, name := range [][]byte{bOutbox, bOutboxDead} {
		bucket := tx.Bucket(name)
		if bucket == nil {
			continue
		}
		if err := bucket.ForEach(func(key, raw []byte) error {
			item, err := decodeDelivery(raw)
			if err != nil {
				return err
			}
			deliveryKeys[string(key)] = true
			owner := item.ExecutionID
			if owner == "" {
				var eventRaw []byte
				if events := tx.Bucket(bEvents); events != nil {
					eventRaw = events.Get([]byte(item.EventID))
				}
				if eventRaw == nil {
					return fmt.Errorf("%w: delivery event missing", ErrCorrupt)
				}
				var stored storedEvent
				if err := json.Unmarshal(eventRaw, &stored); err != nil {
					return corrupt(err)
				}
				owner = stored.Event.ExecutionID.String()
			}
			if wanted[owner] {
				return cleanupReferenceChanged(owner, "outbox_delivery")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if receipts := tx.Bucket(bOutboxReceipts); receipts != nil {
		if err := receipts.ForEach(func(key, _ []byte) error {
			if !deliveryKeys[string(key)] {
				return fmt.Errorf("%w: receipt delivery missing", ErrCorrupt)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
