package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
	"go.etcd.io/bbolt"
)

// ErrChildrenBounded means no bounded, membership-stable answer was produced. Consumers must
// treat it as unknown, never as an empty list that permits a parent to exit.
var ErrChildrenBounded = errors.New("children query exceeded safety bound or membership changed")

type ChildrenScope struct {
	Parent                    *ids.ExecutionID
	Provider, NativeSessionID string
}

type ChildExecution = model.UncollectedChild

// Children only visits caller-indexed projections, attribution snapshots,
// selected acknowledgements and bounded subscription metadata. Event/result history is
// never scanned. Each page drops the shared flock so writers can progress.
// Live awaits are proven by process-held locks, never by stale registration files.
func (c Cleanup) Children(ctx context.Context, scope ChildrenScope, now time.Time) ([]ChildExecution, error) {
	if scope.Parent == nil && (scope.Provider == "" || scope.NativeSessionID == "") {
		return nil, ErrChildrenBounded
	}
	return children(c.reader(ctx), scope, now, nil)
}

// Children reuses a borrowed journal handle during terminal commit preparation.
func (j *Journal) Children(ctx context.Context, scope ChildrenScope, now time.Time) ([]ChildExecution, error) {
	return children(j.cleanupReader(ctx), scope, now, nil)
}

type waiterCoverage struct {
	live        bool
	parentAwait bool
}

// CheckChildCollection also reports whether unacknowledged attributed children
// exist, including currently covered children. Errors never establish settlement.
type ChildCollectionCheck struct {
	// OpenAwaitID is one live child await attributed to the exiting parent.
	OpenAwaitID *ids.ExecutionID
	Children    []ChildExecution
	Recheck     bool
}

func (j *Journal) CheckChildCollection(ctx context.Context, scope ChildrenScope, now time.Time) (ChildCollectionCheck, error) {
	var check ChildCollectionCheck
	var err error
	check.Children, err = children(j.cleanupReader(ctx), scope, now, &check)
	return check, err
}

func children(r *cleanupReader, scope ChildrenScope, now time.Time, check *ChildCollectionCheck) ([]ChildExecution, error) {
	ctx := r.ctx
	if scope.Parent == nil && (scope.Provider == "" || scope.NativeSessionID == "") {
		return nil, ErrChildrenBounded
	}
	prefix := childrenScopePrefix(scope)
	var subscriptions []SubscriptionRecord
	subscriptionsLoaded := false
	subscriptionsTxID := 0
	result := []ChildExecution{}
	var membership *childrenMembership
	var after []byte
	scanned, totalBytes := 0, 0
	for {
		var last []byte
		err := r.view(func(tx *bbolt.Tx) error {
			indexes, executions := tx.Bucket(bIdempotency), tx.Bucket(bExecutions)
			if indexes == nil || executions == nil {
				return corrupt(errors.New("missing required children index or execution bucket"))
			}
			current, err := childrenMembershipAt(tx, prefix)
			if err != nil {
				return err
			}
			if membership == nil {
				membership = &current
			} else if *membership != current {
				return ErrChildrenBounded
			}
			cursor := indexes.Cursor()
			key, raw := cursor.Seek(prefix)
			if after != nil {
				key, raw = cursor.Seek(after)
				if bytes.Equal(key, after) {
					key, raw = cursor.Next()
				}
			}
			size, count := 0, 0
			for ; key != nil && bytes.HasPrefix(key, prefix) && count < cleanupPageSize && size < cleanupPageBytes; key, raw = cursor.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				scanned++
				count++
				size += len(raw)
				totalBytes += len(raw)
				if scanned > 100000 || totalBytes > 64<<20 || len(raw) > 1<<20 {
					return ErrChildrenBounded
				}
				last = bytes.Clone(key)
				id, expired, err := decodeChildMembership(tx, prefix, key, raw)
				if err != nil {
					return err
				}
				if expired {
					continue
				}
				executionRaw := executions.Get([]byte(id.String()))
				if executionRaw == nil || len(executionRaw) > 1<<20 {
					return ErrChildrenBounded
				}
				var e model.Execution
				if err := decodeExecution(tx, executionRaw, &e); err != nil {
					return corrupt(err)
				}
				if err := e.Validate(); err != nil {
					return corrupt(err)
				}
				// Never trust an index to widen caller ownership.
				if scope.Parent != nil {
					if e.ParentExecutionID == nil || *e.ParentExecutionID != *scope.Parent {
						return corrupt(errors.New("children parent index mismatch"))
					}
				} else if e.CallerIdentity == nil || e.CallerIdentity.Provider != scope.Provider || e.CallerIdentity.NativeSessionID != scope.NativeSessionID {
					return corrupt(errors.New("children session index mismatch"))
				}
				if refusedAdmission(e) {
					continue
				}
				if e.State.Terminal() {
					// Attributed rows are new and do not need the historical ack epoch.
					if b := tx.Bucket(bAcknowledgements); b != nil {
						if b.Bucket([]byte(e.ID.String())) != nil {
							return corrupt(errors.New("invalid children acknowledgement bucket"))
						}
						if raw := b.Get([]byte(e.ID.String())); raw != nil {
							if len(raw) > 1<<20 {
								return ErrChildrenBounded
							}
							if _, err := decodeCollectionAcknowledgement([]byte(e.ID.String()), raw); err != nil {
								return err
							}
							continue
						}
					}
				}
				if check != nil {
					check.Recheck = true
				}
				item := ChildExecution{ID: e.ID, CreatedAt: e.CreatedAt, State: e.State, Authority: e.Authority, Adapter: e.Adapter, Reason: "running_without_known_waiter", WaiterStatus: "unknown", CollectArgv: []string{"agentctl", "await", e.ID.String(), "--content"}}
				if e.RemoteForwarded() {
					item.Remote = e.Delegation.RemotePlan
				}
				if e.State.Terminal() {
					item.Reason = "terminal_uncollected"
					item.WaiterStatus = "not_applicable"
				} else if e.State == model.StateAttention && check != nil && scope.Parent != nil && e.Observation.Integrity != model.IntegrityConflicted {
					coverage, err := probeWaiters(ctx, r.path, e.ID, *scope.Parent)
					if err != nil {
						return err
					}
					if coverage.parentAwait && check.OpenAwaitID == nil {
						check.OpenAwaitID = &e.ID
					}
				} else if e.State != model.StateAttention {
					covered := false
					if e.Observation.Integrity != model.IntegrityConflicted {
						var parent ids.ExecutionID
						if check != nil && scope.Parent != nil {
							parent = *scope.Parent
						}
						coverage, err := probeWaiters(ctx, r.path, e.ID, parent)
						if err != nil {
							return err
						}
						covered = coverage.live
						if check != nil && coverage.parentAwait && check.OpenAwaitID == nil {
							check.OpenAwaitID = &e.ID
						}
					}
					// Local terminal subscriptions cannot observe a forwarded remote event.
					if !covered && !e.RemoteForwarded() {
						if !subscriptionsLoaded || tx.ID() != subscriptionsTxID {
							var err error
							subscriptions, err = childrenSubscriptions(ctx, tx)
							if err != nil {
								return err
							}
							subscriptionsLoaded = true
							subscriptionsTxID = tx.ID()
						}

						state := model.StateCompleted
						event := &model.Event{ExecutionID: e.ID, Authority: e.Authority, Kind: model.EventTerminal, State: &state}
						for _, record := range subscriptions {
							if matchesEvent(record.Subscription, event, now, func() []string { return e.Labels }) {
								covered = true
								break
							}
						}
					}
					if covered {
						continue
					}
				}
				if len(result) >= 200 {
					return ErrChildrenBounded
				}
				result = append(result, item)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if last == nil {
			return result, nil
		}
		after = last
	}
}

// Called lazily inside the current page transaction. Acknowledged terminals,
// attention, remote rows and exact-await-covered children never need this scan.
func childrenSubscriptions(ctx context.Context, tx *bbolt.Tx) ([]SubscriptionRecord, error) {
	var subscriptions []SubscriptionRecord
	b := tx.Bucket(bSubscriptions)
	if b == nil {
		return nil, nil
	}
	size, records := 0, 0
	err := b.ForEach(func(key, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		size += len(raw)
		records++
		if records > 1024 || size > 4<<20 {
			return ErrChildrenBounded
		}
		record, understood, err := decodeFanoutSubscription(key, raw)
		if err != nil {
			return err
		}
		if understood {
			subscriptions = append(subscriptions, record)
		}
		return nil
	})
	return subscriptions, err
}

// Attribution digests are SHA-256 in the representation emitted by
// attributionDigest; replayTombstone preserves that input_digest verbatim.
var childExpiryDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// decodeChildMembership shares the retained-index/expiry proof between the
// authoritative query and inbox's negative-evidence shortcut.
func decodeChildMembership(tx *bbolt.Tx, prefix, key, raw []byte) (ids.ExecutionID, bool, error) {
	executions := tx.Bucket(bExecutions)
	var index mutationRecord
	if err := json.Unmarshal(raw, &index); err != nil {
		return "", false, corrupt(err)
	}
	id, err := ids.ParseExecutionID(string(key[len(prefix):]))
	if err != nil || index.ObjectID != id.String() {
		return "", false, corrupt(errors.New("invalid children index identity"))
	}
	// Compact replay tombstones omit BOTH scope and key. Full records retain
	// BOTH matching values. Presence matters: null/empty is not omission.
	if index.ObjectType == expiredExecutionObject {
		if err := validateChildExpiryJSON(raw); err != nil {
			return "", false, err
		}
		var shape struct {
			Scope json.RawMessage `json:"scope"`
			Key   json.RawMessage `json:"key"`
		}
		if err := json.Unmarshal(raw, &shape); err != nil {
			return "", false, corrupt(err)
		}
		compact := shape.Scope == nil && shape.Key == nil
		full := shape.Scope != nil && shape.Key != nil && index.Scope == string(prefix[:len(prefix)-1]) && index.Key == id.String()
		if (!compact && !full) || !childExpiryDigestPattern.MatchString(index.InputDigest) || executions.Get([]byte(id.String())) != nil || executions.Bucket([]byte(id.String())) != nil {
			return "", false, corrupt(errors.New("invalid children index tombstone"))
		}
		return id, true, nil
	}
	if index.Scope != string(prefix[:len(prefix)-1]) || index.Key != id.String() || index.ObjectType != "execution" {
		return "", false, corrupt(errors.New("invalid children index"))
	}
	return id, false, nil
}
