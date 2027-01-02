package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/callback"
	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

var (
	ErrNotFound         = errors.New("journal record not found")
	ErrConflict         = errors.New("journal conflict")
	ErrPermission       = errors.New("unsafe journal permissions")
	ErrReadOnly         = errors.New("journal is read-only")
	ErrCorrupt          = errors.New("journal corruption")
	ErrTerminalConflict = errors.New("contradictory terminal event")
	ErrBusy             = errors.New("journal busy")
	ErrEventValidation  = errors.New("event validation failed")
)

var (
	bMetadata          = []byte("metadata")
	bExecutions        = []byte("executions")
	bEvents            = []byte("events")
	bEventsByExecution = []byte("events_by_execution")
	bDedupe            = []byte("event_dedupe")
	bTerminal          = []byte("terminal_events")
	bIdempotency       = []byte("idempotency")
	bOutcomes          = []byte("outcomes")
	bAcknowledgements  = []byte("execution_acknowledgements")
	bStatusContacts    = []byte("status_contacts")
	bANXRunLinks       = []byte("anx_run_links")
	keySchema          = []byte("schema_version")
	keyHost            = []byte("origin_host_id")
	keyAckEpoch        = []byte("acknowledgement_epoch")
)

type Options struct {
	ReadOnly    bool
	Generator   ids.Generator
	Clock       func() time.Time
	LockTimeout time.Duration
	// OnCommit runs after each committed write that follows Open's own setup.
	OnCommit func()
}

type Journal struct {
	db        *bbolt.DB
	path      string
	readOnly  bool
	generator ids.Generator
	clock     func() time.Time
	onCommit  func()
}

func DefaultPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("AGENTCTL_STATE_HOME")); explicit != "" {
		return filepath.Join(filepath.Clean(explicit), "journal.db"), nil
	}
	if root := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); root != "" {
		return filepath.Join(filepath.Clean(root), "agentctl", "journal.db"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "agentctl", "journal.db"), nil
}

func Open(path string, options Options) (*Journal, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("journal path is required")
	}
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("resolve journal path: %w", err)
	}
	if err := rejectSymlinks(absolute); err != nil {
		return nil, err
	}
	root := filepath.Dir(absolute)
	if options.ReadOnly {
		if err := verifyOwnerDirectory(root); err != nil {
			return nil, err
		}
		if err := verifyOwnerFile(absolute); err != nil {
			return nil, err
		}
	} else {
		if err := verifyStateParent(root); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, fmt.Errorf("create state root: %w", err)
		}
		if err := verifyOwnerDirectory(root); err != nil {
			return nil, err
		}
		if _, err := os.Lstat(absolute); err == nil {
			if err := verifyOwnerFile(absolute); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	timeout := options.LockTimeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	boltOptions := &bbolt.Options{ReadOnly: options.ReadOnly, Timeout: timeout, NoFreelistSync: false}
	configureOpenLock(boltOptions)
	db, err := bbolt.Open(absolute, 0o600, boltOptions)
	if err != nil {
		if errors.Is(err, bbolt.ErrTimeout) {
			return nil, fmt.Errorf("%w: %v", ErrBusy, err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("open journal: %w", err)
	}
	j := &Journal{db: db, path: absolute, readOnly: options.ReadOnly, generator: options.Generator, clock: options.Clock}
	if j.generator == nil {
		j.generator = ids.CryptoGenerator{}
	}
	if j.clock == nil {
		j.clock = time.Now
	}
	if !options.ReadOnly {
		if err := j.initialize(); err != nil {
			_ = db.Close()
			return nil, err
		}
	} else if err := j.validateSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	j.onCommit = options.OnCommit
	return j, nil
}

func (j *Journal) Close() error {
	if j == nil || j.db == nil {
		return nil
	}
	return j.db.Close()
}
func (j *Journal) Path() string { return j.path }

// CompatEpoch identifies releases that can share one journal while running at
// the same time. Bump it only for a change that a process from the previous
// release cannot tolerate; `make check-release-skew` fails when such a change
// ships without a bump. Updates install under live owners within an epoch and
// wait for them across one.
const CompatEpoch = 1

func (j *Journal) initialize() error {
	// Most opens are one short scoped mutation. Rewriting schema_version on
	// every open adds an unnecessary durable transaction under the exclusive
	// process lock. Older schema-1 journals with missing optional buckets still
	// take the existing additive initialization path below.
	complete := false
	if err := j.db.View(func(tx *bbolt.Tx) error {
		metadata := tx.Bucket(bMetadata)
		if metadata == nil {
			return nil
		}
		if current := metadata.Get(keySchema); current != nil && string(current) != "1" {
			return fmt.Errorf("%w: unsupported journal schema %q", ErrCorrupt, current)
		}
		for _, name := range [][]byte{bMetadata, bExecutions, bEvents, bEventsByExecution, bDedupe, bTerminal, bIdempotency, bOutcomes, bAcknowledgements, bStatusContacts} {
			if tx.Bucket(name) == nil {
				return nil
			}
		}
		complete = string(metadata.Get(keySchema)) == "1" && metadata.Get(keyHost) != nil && metadata.Get(keyAckEpoch) != nil
		return nil
	}); err != nil {
		return err
	}
	if complete {
		return nil
	}
	return j.update(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{bMetadata, bExecutions, bEvents, bEventsByExecution, bDedupe, bTerminal, bIdempotency, bOutcomes, bAcknowledgements, bStatusContacts} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		metadata := tx.Bucket(bMetadata)
		if current := metadata.Get(keySchema); current != nil && string(current) != "1" {
			return fmt.Errorf("%w: unsupported journal schema %q", ErrCorrupt, current)
		}
		if err := metadata.Put(keySchema, []byte("1")); err != nil {
			return err
		}
		if metadata.Get(keyHost) == nil {
			host, err := newHostID(j.generator)
			if err != nil {
				return err
			}
			if err := metadata.Put(keyHost, []byte(host)); err != nil {
				return err
			}
		}
		if metadata.Get(keyAckEpoch) == nil {
			if err := metadata.Put(keyAckEpoch, []byte(j.clock().UTC().Format(time.RFC3339Nano))); err != nil {
				return err
			}
		}
		return nil
	})
}

func (j *Journal) validateSchema() error {
	return j.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bMetadata)
		if bucket == nil || string(bucket.Get(keySchema)) != "1" {
			return fmt.Errorf("%w: missing or unsupported journal schema", ErrCorrupt)
		}
		if tx.Bucket(bIdempotency) == nil || tx.Bucket(bExecutions) == nil {
			return fmt.Errorf("%w: missing required index or execution bucket", ErrCorrupt)
		}
		return nil
	})
}

func (j *Journal) HostID(ctx context.Context) (ids.HostID, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var host ids.HostID
	err := j.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bMetadata).Get(keyHost)
		if raw == nil {
			return fmt.Errorf("%w: missing origin host", ErrCorrupt)
		}
		parsed, err := ids.ParseHostID(string(raw))
		host = parsed
		return err
	})
	return host, err
}

func (j *Journal) CreateExecution(ctx context.Context, execution model.Execution, mutation contracts.MutationKey) (model.Execution, bool, error) {
	if j.readOnly {
		return model.Execution{}, false, ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return model.Execution{}, false, err
	}
	var result model.Execution
	var reused bool
	err := j.update(func(tx *bbolt.Tx) error {
		if mutation.Enabled() {
			record, err := lookupMutation(tx, mutation)
			if err != nil {
				return err
			}
			if record != nil {
				raw := tx.Bucket(bExecutions).Get([]byte(record.ObjectID))
				if raw == nil {
					return fmt.Errorf("%w: idempotency target missing", ErrCorrupt)
				}
				if err := decodeExecution(tx, raw, &result); err != nil {
					return corrupt(err)
				}
				if !refusedAdmission(result) {
					reused = true
					return nil
				}
				result = model.Execution{}
			}
		}
		host, err := ids.ParseHostID(string(tx.Bucket(bMetadata).Get(keyHost)))
		if err != nil {
			return corrupt(err)
		}
		if execution.ID.IsZero() {
			execution.ID, err = newUniqueExecutionID(tx, j.generator)
			if err != nil {
				return err
			}
		}
		if execution.OriginHostID.IsZero() {
			execution.OriginHostID = host
		} else if execution.OriginHostID != host {
			return fmt.Errorf("%w: origin host does not match journal", ErrConflict)
		}
		now := j.clock().UTC()
		execution.SchemaVersion = model.SchemaVersion
		execution.Revision = 1
		if execution.CreatedAt.IsZero() {
			execution.CreatedAt = now
		}
		if execution.UpdatedAt.IsZero() {
			execution.UpdatedAt = execution.CreatedAt
		}
		if execution.Observation.ObservedAt.IsZero() {
			execution.Observation.ObservedAt = execution.UpdatedAt
		}
		if execution.SourceBindings == nil {
			execution.SourceBindings = []model.SourceBinding{}
		}
		if execution.Supersedes == nil {
			execution.Supersedes = []ids.ExecutionID{}
		}
		if execution.Capabilities.Items == nil {
			execution.Capabilities.Items = []model.CapabilityItem{}
		}
		if err := execution.Validate(); err != nil {
			return fmt.Errorf("execution validation: %w", err)
		}
		key := []byte(execution.ID.String())
		if tx.Bucket(bExecutions).Get(key) != nil {
			return fmt.Errorf("%w: execution ID exists", ErrConflict)
		}
		encoded, err := encodeExecution(tx, execution)
		if err != nil {
			return err
		}
		if err := tx.Bucket(bExecutions).Put(key, encoded); err != nil {
			return err
		}
		if err := putDelegationBinding(tx, execution); err != nil {
			return err
		}
		if err := putChildExitRecheck(tx, execution); err != nil {
			return err
		}
		if err := putAutomaticContinuationBinding(tx, execution); err != nil {
			return err
		}
		if err := putAttributionBinding(tx, execution); err != nil {
			return err
		}
		if err := putCallerBinding(tx, execution); err != nil {
			return err
		}
		if mutation.Enabled() {
			if err := putMutation(tx, mutation, "execution", execution.ID.String()); err != nil {
				return err
			}
		}
		if execution.RetryOf != nil {
			if err := j.linkOpenCodeRecovery(tx, execution, now); err != nil {
				return err
			}
		}
		result = execution
		return nil
	})
	return result, reused, err
}

// GetExecutionByMutation returns the execution already reserved for an exact
// semantic mutation key. It is read-only and lets a caller recover prepared
// work without re-running mutable external discovery first.
func (j *Journal) GetExecutionByMutation(ctx context.Context, mutation contracts.MutationKey) (model.Execution, bool, error) {
	if err := ctx.Err(); err != nil {
		return model.Execution{}, false, err
	}
	if !mutation.Enabled() {
		return model.Execution{}, false, errors.New("idempotency key is required")
	}
	var result model.Execution
	found := false
	err := j.db.View(func(tx *bbolt.Tx) error {
		record, err := lookupMutation(tx, mutation)
		if err != nil {
			return err
		}
		if record == nil {
			return nil
		}
		if record.ObjectType != "execution" {
			return fmt.Errorf("%w: idempotency target is not an execution", ErrCorrupt)
		}
		raw := tx.Bucket(bExecutions).Get([]byte(record.ObjectID))
		if raw == nil {
			return fmt.Errorf("%w: idempotency target missing", ErrCorrupt)
		}
		if err := decodeExecution(tx, raw, &result); err != nil {
			return corrupt(err)
		}
		if refusedAdmission(result) {
			result = model.Execution{}
			return nil
		}
		found = true
		return nil
	})
	return result, found, err
}

func (j *Journal) GetExecution(ctx context.Context, id ids.ExecutionID) (model.Execution, error) {
	if err := ctx.Err(); err != nil {
		return model.Execution{}, err
	}
	var value model.Execution
	err := j.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bExecutions).Get([]byte(id.String()))
		if raw == nil {
			return ErrNotFound
		}
		if err := decodeExecution(tx, raw, &value); err != nil {
			return corrupt(err)
		}
		return value.Validate()
	})
	return value, err
}

func (j *Journal) UpdateExecution(ctx context.Context, next model.Execution, expectedRevision uint64) (model.Execution, error) {
	if j.readOnly {
		return model.Execution{}, ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return model.Execution{}, err
	}
	var result model.Execution
	err := j.update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bExecutions)
		raw := bucket.Get([]byte(next.ID.String()))
		if raw == nil {
			return ErrNotFound
		}
		var previous model.Execution
		if err := decodeExecution(tx, raw, &previous); err != nil {
			return corrupt(err)
		}
		if previous.Revision != expectedRevision {
			return fmt.Errorf("%w: expected revision %d, current %d", ErrConflict, expectedRevision, previous.Revision)
		}
		next.Revision = expectedRevision + 1
		if next.UpdatedAt.IsZero() {
			next.UpdatedAt = j.clock().UTC()
		}
		if next.Observation.ObservedAt.IsZero() {
			next.Observation.ObservedAt = next.UpdatedAt
		}
		if err := model.ValidateTransition(previous, next); err != nil {
			return fmt.Errorf("%w: %v", ErrConflict, err)
		}
		next.ChildExitRecheck = next.ChildExitRecheck || previous.ChildExitRecheck
		if err := putChildExitRecheck(tx, next); err != nil {
			return err
		}
		encoded, err := encodeExecution(tx, next)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(next.ID.String()), encoded); err != nil {
			return err
		}
		result = next
		return nil
	})
	return result, err
}

func (j *Journal) ListExecutions(ctx context.Context, nonTerminalOnly bool) ([]model.Execution, error) {
	return j.listExecutions(ctx, nonTerminalOnly, "")
}

// ListExecutionsByLabelPrefix filters the lightweight stored projection before
// loading immutable bindings. It is a cached read, including for Multica.
func (j *Journal) ListExecutionsByLabelPrefix(ctx context.Context, prefix string) ([]model.Execution, error) {
	return j.listExecutions(ctx, false, prefix)
}

func (j *Journal) listExecutions(ctx context.Context, nonTerminalOnly bool, prefix string) ([]model.Execution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values := []model.Execution{}
	err := j.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bExecutions).ForEach(func(_, raw []byte) error {
			// A large journal must not hold a cancelled or timed-out caller
			// (and its shared lock) for the whole enumeration.
			if err := ctx.Err(); err != nil {
				return err
			}
			// Recovery only needs active envelopes. Decode the small state
			// projection before hydrating/validating immutable delegation and
			// caller bindings for thousands of retained terminal executions.
			// A terminal event index alone is insufficient: legacy append-only
			// events do not necessarily update the execution projection.
			matched, err := executionMatchesRawFilter(raw, nonTerminalOnly, prefix)
			if err != nil {
				return err
			}
			if !matched {
				return nil
			}
			var value model.Execution
			if err := decodeExecution(tx, raw, &value); err != nil {
				return corrupt(err)
			}
			if err := value.Validate(); err != nil {
				return corrupt(err)
			}
			if !nonTerminalOnly || !value.State.Terminal() {
				values = append(values, value)
			}
			return nil
		})
	})
	if err != nil {
		// Do not sort a partial (cancelled or corrupt) listing.
		return nil, err
	}
	sortExecutions(values)
	return values, err
}

func (j *Journal) AppendEvent(ctx context.Context, event model.Event, canonicalProjection []byte) (model.Event, bool, error) {
	if j.readOnly {
		return model.Event{}, false, ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return model.Event{}, false, err
	}
	if len(canonicalProjection) == 0 {
		return model.Event{}, false, errors.New("canonical semantic projection is required")
	}
	if err := validateEventProjection(event, canonicalProjection); err != nil {
		return model.Event{}, false, err
	}
	var result model.Event
	var reused bool
	err := j.update(func(tx *bbolt.Tx) error {
		var err error
		result, reused, err = j.appendEventTx(tx, event, canonicalProjection)
		return err
	})
	return result, reused, err
}

func validateEventProjection(event model.Event, canonicalProjection []byte) error {
	var projectionValue any
	if err := json.Unmarshal(canonicalProjection, &projectionValue); err != nil {
		return fmt.Errorf("%w: canonical semantic projection: %v", ErrEventValidation, err)
	}
	if err := model.ValidateBoundedMetadata(projectionValue, 64*1024); err != nil {
		return fmt.Errorf("%w: canonical semantic projection: %v", ErrEventValidation, err)
	}
	// Keep integer metadata exact when checking the original canonical bytes.
	// Decoding into interface{} first would recanonicalize large integers as floats.
	expectedKey, normalizedProjection, err := callback.SemanticDedupeKey(event.Adapter, uint32(event.DedupeVersion), json.RawMessage(canonicalProjection))
	if err != nil {
		return fmt.Errorf("%w: canonical semantic projection: %v", ErrEventValidation, err)
	}
	if !bytes.Equal(normalizedProjection, canonicalProjection) {
		return fmt.Errorf("%w: semantic projection is not canonical JSON", ErrConflict)
	}
	if event.DedupeKey != expectedKey {
		return fmt.Errorf("%w: event dedupe key does not match its semantic projection", ErrConflict)
	}
	return nil
}

func (j *Journal) appendEventTx(tx *bbolt.Tx, event model.Event, canonicalProjection []byte) (model.Event, bool, error) {
	if known := tx.Bucket(bDedupe).Get([]byte(event.DedupeKey)); known != nil {
		var record dedupeRecord
		if err := json.Unmarshal(known, &record); err != nil {
			return model.Event{}, false, corrupt(err)
		}
		digest := projectionDigest(canonicalProjection)
		if record.ProjectionDigest != digest {
			return model.Event{}, false, fmt.Errorf("%w: unequal projections share dedupe key", ErrCorrupt)
		}
		raw := tx.Bucket(bEvents).Get([]byte(record.EventID))
		if raw == nil {
			return model.Event{}, false, fmt.Errorf("%w: dedupe target missing", ErrCorrupt)
		}
		var stored storedEvent
		if err := json.Unmarshal(raw, &stored); err != nil {
			return model.Event{}, false, corrupt(err)
		}
		if err := stored.Event.Validate(); err != nil {
			return model.Event{}, false, corrupt(err)
		}
		return stored.Event, true, nil
	}
	execRaw := tx.Bucket(bExecutions).Get([]byte(event.ExecutionID.String()))
	if execRaw == nil {
		return model.Event{}, false, ErrNotFound
	}
	var execution model.Execution
	if err := decodeExecution(tx, execRaw, &execution); err != nil {
		return model.Event{}, false, corrupt(err)
	}
	if execution.State.Terminal() && terminalRejectsEvent(event.Kind, event.SourceState) {
		return model.Event{}, false, ErrTerminalConflict
	}
	if event.ID.IsZero() {
		allocated, err := newUniqueEventID(tx, j.generator)
		if err != nil {
			return model.Event{}, false, err
		}
		event.ID = allocated
	}
	if event.OriginHostID.IsZero() {
		event.OriginHostID = execution.OriginHostID
	}
	if event.OriginHostID != execution.OriginHostID || event.Authority != execution.Authority || event.Adapter != execution.Adapter {
		return model.Event{}, false, fmt.Errorf("%w: event provenance disagrees with execution", ErrConflict)
	}
	byExec := tx.Bucket(bEventsByExecution)
	nested, err := byExec.CreateBucketIfNotExists([]byte(event.ExecutionID.String()))
	if err != nil {
		return model.Event{}, false, err
	}
	// The last sequence is authoritative even when old history was retained
	// with gaps. Stats traverses the whole index and its count is not needed.
	sequence := uint64(1)
	if lastKey, _ := nested.Cursor().Last(); lastKey != nil {
		sequence = binary.BigEndian.Uint64(lastKey) + 1
	}
	event.Sequence = sequence
	event.SchemaVersion = model.SchemaVersion
	if event.ObservedAt.IsZero() {
		event.ObservedAt = j.clock().UTC()
	}
	if event.Kind == model.EventTerminal && tx.Bucket(bTerminal).Get([]byte(event.ExecutionID.String())) != nil {
		return model.Event{}, false, ErrTerminalConflict
	}
	if err := event.Validate(); err != nil {
		return model.Event{}, false, fmt.Errorf("%w: event validation: %v", ErrEventValidation, err)
	}
	stored := storedEvent{Event: event, Projection: append([]byte(nil), canonicalProjection...)}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return model.Event{}, false, err
	}
	if err := tx.Bucket(bEvents).Put([]byte(event.ID.String()), encoded); err != nil {
		return model.Event{}, false, err
	}
	var seqKey [8]byte
	binary.BigEndian.PutUint64(seqKey[:], sequence)
	if err := nested.Put(seqKey[:], []byte(event.ID.String())); err != nil {
		return model.Event{}, false, err
	}
	dedupe, err := json.Marshal(dedupeRecord{EventID: event.ID.String(), ProjectionDigest: projectionDigest(canonicalProjection)})
	if err != nil {
		return model.Event{}, false, err
	}
	if err := tx.Bucket(bDedupe).Put([]byte(event.DedupeKey), dedupe); err != nil {
		return model.Event{}, false, err
	}
	if event.Kind == model.EventTerminal {
		if err := tx.Bucket(bTerminal).Put([]byte(event.ExecutionID.String()), []byte(event.ID.String())); err != nil {
			return model.Event{}, false, err
		}
	}
	if err := enqueueMatchingSubscriptionsTx(tx, &event, canonicalProjection, event.ObservedAt, j.generator); err != nil {
		return model.Event{}, false, fmt.Errorf("subscription fan-out: %w", err)
	}
	return event, false, nil
}

// CommitObservedEvent atomically records a nonterminal execution observation,
// its normalized event, and matching callback deliveries. An exact duplicate
// event is reused without advancing the execution revision.
func (j *Journal) CommitObservedEvent(ctx context.Context, next model.Execution, expectedRevision uint64, event model.Event, canonicalProjection []byte) (model.Execution, model.Event, bool, error) {
	if j.readOnly {
		return model.Execution{}, model.Event{}, false, ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return model.Execution{}, model.Event{}, false, err
	}
	if event.Kind == model.EventTerminal || next.State.Terminal() {
		return model.Execution{}, model.Event{}, false, fmt.Errorf("%w: observed event must be nonterminal", ErrConflict)
	}
	if err := validateEventProjection(event, canonicalProjection); err != nil {
		return model.Execution{}, model.Event{}, false, err
	}
	var storedExecution model.Execution
	var storedEvent model.Event
	var reused bool
	err := j.update(func(tx *bbolt.Tx) error {
		executions := tx.Bucket(bExecutions)
		raw := executions.Get([]byte(next.ID.String()))
		if raw == nil {
			return ErrNotFound
		}
		var previous model.Execution
		if err := decodeExecution(tx, raw, &previous); err != nil {
			return corrupt(err)
		}
		if previous.State.Terminal() {
			return ErrTerminalConflict
		}
		if previous.Revision != expectedRevision {
			return fmt.Errorf("%w: expected revision %d, current %d", ErrConflict, expectedRevision, previous.Revision)
		}
		var appendErr error
		storedEvent, reused, appendErr = j.appendEventTx(tx, event, canonicalProjection)
		if appendErr != nil {
			return appendErr
		}
		if reused {
			storedExecution = previous
			return nil
		}
		next.Revision = expectedRevision + 1
		if next.UpdatedAt.IsZero() {
			next.UpdatedAt = j.clock().UTC()
		}
		if next.Observation.ObservedAt.IsZero() {
			next.Observation.ObservedAt = next.UpdatedAt
		}
		if err := model.ValidateTransition(previous, next); err != nil {
			return fmt.Errorf("%w: %v", ErrConflict, err)
		}
		next.ChildExitRecheck = next.ChildExitRecheck || previous.ChildExitRecheck
		if err := putChildExitRecheck(tx, next); err != nil {
			return err
		}
		encoded, err := encodeExecution(tx, next)
		if err != nil {
			return err
		}
		if err := executions.Put([]byte(next.ID.String()), encoded); err != nil {
			return err
		}
		storedExecution = next
		return nil
	})
	return storedExecution, storedEvent, reused, err
}

// CommitTerminalOutcome atomically records terminal execution state, its
// bounded outcome, the terminal event, and matching callback deliveries.
func (j *Journal) CommitTerminalOutcome(ctx context.Context, next model.Execution, expectedRevision uint64, outcome model.Outcome, event model.Event, canonicalProjection []byte) (model.Execution, model.Outcome, model.Event, bool, error) {
	if j.readOnly {
		return model.Execution{}, model.Outcome{}, model.Event{}, false, ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return model.Execution{}, model.Outcome{}, model.Event{}, false, err
	}
	if err := outcome.Validate(); err != nil {
		return model.Execution{}, model.Outcome{}, model.Event{}, false, fmt.Errorf("outcome validation: %w", err)
	}
	if err := validateEventProjection(event, canonicalProjection); err != nil {
		return model.Execution{}, model.Outcome{}, model.Event{}, false, err
	}
	var storedExecution model.Execution
	var storedOutcome model.Outcome
	var storedEvent model.Event
	var reused bool
	err := j.update(func(tx *bbolt.Tx) error {
		executions := tx.Bucket(bExecutions)
		raw := executions.Get([]byte(next.ID.String()))
		if raw == nil {
			return ErrNotFound
		}
		var previous model.Execution
		if err := decodeExecution(tx, raw, &previous); err != nil {
			return corrupt(err)
		}
		outcomes, err := ensureJournalBucket(tx, bOutcomes)
		if err != nil {
			return err
		}
		if previous.State.Terminal() {
			existing := outcomes.Get([]byte(next.ID.String()))
			// A forwarded admission can already report a terminal state before
			// its remote outcome is collected. Only that exact case may fill
			// a missing outcome; ordinary terminal records stay immutable.
			if existing == nil && (!previous.RemoteForwarded() || previous.State != next.State) {
				return ErrTerminalConflict
			}
			if existing != nil {
				if err := json.Unmarshal(existing, &storedOutcome); err != nil {
					return corrupt(err)
				}
				candidate, _ := json.Marshal(outcome)
				if !bytes.Equal(existing, candidate) {
					return ErrTerminalConflict
				}
				storedExecution = previous
				storedEvent, reused, err = j.appendEventTx(tx, event, canonicalProjection)
				return err
			}
		}

		if previous.Revision != expectedRevision {
			return fmt.Errorf("%w: expected revision %d, current %d", ErrConflict, expectedRevision, previous.Revision)
		}
		next.Revision = expectedRevision + 1
		if err := model.ValidateTransition(previous, next); err != nil {
			return fmt.Errorf("%w: %v", ErrConflict, err)
		}
		outcome.Revision = 1
		expectedResultRef := fmt.Sprintf("agentctl://%s/%s", next.OriginHostID, next.ID)
		if outcome.ExecutionID != next.ID || outcome.State != next.State || outcome.Source != next.Adapter || outcome.ResultRef != expectedResultRef {
			return fmt.Errorf("%w: outcome disagrees with execution", ErrConflict)
		}
		if err := outcome.Validate(); err != nil {
			return fmt.Errorf("outcome validation: %w", err)
		}
		next.ChildExitRecheck = next.ChildExitRecheck || previous.ChildExitRecheck
		if next.ChildExitRecheck != outcome.ChildExitRecheck {
			return fmt.Errorf("%w: child recheck outcome mismatch", ErrConflict)
		}
		if err := putChildExitRecheck(tx, next); err != nil {
			return err
		}
		encodedExecution, err := encodeExecution(tx, next)
		if err != nil {
			return err
		}
		encodedOutcome, err := json.Marshal(outcome)
		if err != nil {
			return err
		}
		if err := executions.Put([]byte(next.ID.String()), encodedExecution); err != nil {
			return err
		}
		if err := outcomes.Put([]byte(next.ID.String()), encodedOutcome); err != nil {
			return err
		}
		storedEvent, reused, err = j.appendEventTx(tx, event, canonicalProjection)
		if err != nil {
			return err
		}
		storedExecution, storedOutcome = next, outcome
		return nil
	})
	return storedExecution, storedOutcome, storedEvent, reused, err
}

// RemoteCollectionPending checks for a local outcome without loading its content.
// A forwarding receipt can already be terminal when it is first recorded.
func (j *Journal) RemoteCollectionPending(ctx context.Context, e model.Execution) (bool, error) {
	if !e.RemoteForwarded() || !e.State.Terminal() {
		return e.RemoteForwarded(), nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var pending bool
	err := j.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bOutcomes)
		pending = bucket == nil || bucket.Get([]byte(e.ID.String())) == nil
		return nil
	})
	return pending, err
}

func (j *Journal) GetOutcome(ctx context.Context, executionID ids.ExecutionID) (model.Outcome, error) {
	if err := ctx.Err(); err != nil {
		return model.Outcome{}, err
	}
	var outcome model.Outcome
	err := j.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bOutcomes)
		if bucket == nil {
			return ErrNotFound
		}
		raw := bucket.Get([]byte(executionID.String()))
		if raw == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(raw, &outcome); err != nil {
			return corrupt(err)
		}
		return outcome.Validate()
	})
	return outcome, err
}

func (j *Journal) GetEvent(ctx context.Context, id ids.EventID) (model.Event, error) {
	if err := ctx.Err(); err != nil {
		return model.Event{}, err
	}
	var event model.Event
	err := j.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bEvents).Get([]byte(id.String()))
		if raw == nil {
			return ErrNotFound
		}
		var stored storedEvent
		if err := json.Unmarshal(raw, &stored); err != nil {
			return corrupt(err)
		}
		event = stored.Event
		return event.Validate()
	})
	return event, err
}

// LastEventSequence reads the sequence index in O(log n), without decoding
// historical event bodies. It does not acknowledge or mutate an execution.
func (j *Journal) LastEventSequence(ctx context.Context, executionID ids.ExecutionID) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var sequence uint64
	err := j.db.View(func(tx *bbolt.Tx) error {
		if tx.Bucket(bExecutions).Get([]byte(executionID.String())) == nil {
			return ErrNotFound
		}
		bucket := tx.Bucket(bEventsByExecution).Bucket([]byte(executionID.String()))
		if bucket == nil {
			return nil
		}
		key, eventID := bucket.Cursor().Last()
		if key == nil {
			return nil
		}
		if len(key) != 8 || tx.Bucket(bEvents).Get(eventID) == nil {
			return fmt.Errorf("%w: invalid last event index", ErrCorrupt)
		}
		sequence = binary.BigEndian.Uint64(key)
		return nil
	})
	return sequence, err
}

func (j *Journal) ListEvents(ctx context.Context, executionID ids.ExecutionID, query contracts.EventQuery) ([]model.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if query.Limit < 0 {
		return nil, errors.New("limit cannot be negative")
	}
	if query.Limit == 0 {
		query.Limit = 100
	}
	if query.Limit > 1000 {
		return nil, errors.New("limit exceeds 1000")
	}
	kinds := map[model.EventKind]bool{}
	for _, kind := range query.Kinds {
		kinds[kind] = true
	}
	events := []model.Event{}
	err := j.db.View(func(tx *bbolt.Tx) error {
		if tx.Bucket(bExecutions).Get([]byte(executionID.String())) == nil {
			return ErrNotFound
		}
		nested := tx.Bucket(bEventsByExecution).Bucket([]byte(executionID.String()))
		if nested == nil || query.AfterSequence == math.MaxUint64 {
			return nil
		}
		var seek [8]byte
		binary.BigEndian.PutUint64(seek[:], query.AfterSequence+1)
		cursor := nested.Cursor()
		for _, eventID := cursor.Seek(seek[:]); eventID != nil && len(events) < query.Limit; _, eventID = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			raw := tx.Bucket(bEvents).Get(eventID)
			if raw == nil {
				return fmt.Errorf("%w: event index target missing", ErrCorrupt)
			}
			var stored storedEvent
			if err := json.Unmarshal(raw, &stored); err != nil {
				return corrupt(err)
			}
			if len(kinds) == 0 || kinds[stored.Event.Kind] {
				events = append(events, stored.Event)
			}
		}
		return nil
	})
	return events, err
}

// LatestEventOfKind returns the most recently appended event of kind for
// one execution, scanning the per-execution index from its newest entry.
func (j *Journal) LatestEventOfKind(ctx context.Context, executionID ids.ExecutionID, kind model.EventKind) (model.Event, bool, error) {
	if err := ctx.Err(); err != nil {
		return model.Event{}, false, err
	}
	var result model.Event
	found := false
	err := j.db.View(func(tx *bbolt.Tx) error {
		if tx.Bucket(bExecutions).Get([]byte(executionID.String())) == nil {
			return ErrNotFound
		}
		nested := tx.Bucket(bEventsByExecution).Bucket([]byte(executionID.String()))
		if nested == nil {
			return nil
		}
		cursor := nested.Cursor()
		for _, eventID := cursor.Last(); eventID != nil; _, eventID = cursor.Prev() {
			if err := ctx.Err(); err != nil {
				return err
			}
			raw := tx.Bucket(bEvents).Get(eventID)
			if raw == nil {
				return fmt.Errorf("%w: event index target missing", ErrCorrupt)
			}
			var stored storedEvent
			if err := json.Unmarshal(raw, &stored); err != nil {
				return corrupt(err)
			}
			if stored.Event.Kind == kind {
				result, found = stored.Event, true
				return nil
			}
		}
		return nil
	})
	return result, found, err
}

type storedEvent struct {
	Event      model.Event `json:"event"`
	Projection []byte      `json:"projection"`
}
type dedupeRecord struct {
	EventID          string `json:"event_id"`
	ProjectionDigest string `json:"projection_digest"`
}
type mutationRecord struct {
	ReviewRecovery          *model.OpenCodeRecovery     `json:"review_recovery,omitempty"`
	AutomaticContinuationOf *ids.ExecutionID            `json:"auto_continuation_of,omitempty"`
	Attribution             *launchAttribution          `json:"launch_attribution,omitempty"`
	Caller                  *model.ExecutionCaller      `json:"caller,omitempty"`
	NativePlan              *model.DelegationNativePlan `json:"native_plan,omitempty"`
	Delegation              *model.DelegationBinding    `json:"delegation,omitempty"`
	Scope                   string                      `json:"scope"`
	Key                     string                      `json:"key"`
	InputDigest             string                      `json:"input_digest"`
	ObjectType              string                      `json:"object_type"`
	ObjectID                string                      `json:"object_id"`
}

func lookupMutation(tx *bbolt.Tx, key contracts.MutationKey) (*mutationRecord, error) {
	if key.Scope == "" || key.InputDigest == "" {
		return nil, errors.New("idempotency scope and input digest are required")
	}
	raw := tx.Bucket(bIdempotency).Get([]byte(key.Scope + "\x00" + key.Key))
	if raw == nil {
		return nil, nil
	}
	var record mutationRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, corrupt(err)
	}
	if record.InputDigest != key.InputDigest {
		return nil, fmt.Errorf("%w: idempotency key reused with different input digest", ErrConflict)
	}
	if record.ObjectType == expiredExecutionObject {
		return nil, &ReplayExpired{ExecutionID: record.ObjectID}
	}
	return &record, nil
}

const admissionRefusedSource = "admission_refused"

func refusedAdmission(execution model.Execution) bool {
	return execution.State == model.StateCancelled && execution.SourceState != nil && *execution.SourceState == admissionRefusedSource
}

// ClearMutation drops an idempotency reservation. Callers use it when the
// reserved execution never launched, so a later retry of the same key may start
// the work instead of recovering a cancelled placeholder.
func (j *Journal) ClearMutation(ctx context.Context, mutation contracts.MutationKey) error {
	if j.readOnly {
		return ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !mutation.Enabled() {
		return nil
	}
	return j.update(func(tx *bbolt.Tx) error {
		record, err := lookupMutation(tx, mutation)
		if err != nil || record == nil {
			return err
		}
		key := []byte(mutation.Scope + "\x00" + mutation.Key)
		if err := tx.Bucket(bIdempotency).Delete(key); err != nil {
			return err
		}
		return noteChildrenIndexMutation(tx, key)
	})
}
func putMutation(tx *bbolt.Tx, key contracts.MutationKey, objectType, objectID string) error {
	record := mutationRecord{Scope: key.Scope, Key: key.Key, InputDigest: key.InputDigest, ObjectType: objectType, ObjectID: objectID}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	indexKey := []byte(key.Scope + "\x00" + key.Key)
	if err := tx.Bucket(bIdempotency).Put(indexKey, raw); err != nil {
		return err
	}
	return noteChildrenIndexMutation(tx, indexKey)
}
func newHostID(g ids.Generator) (ids.HostID, error) {
	id, err := g.New(ids.TypeHost)
	if err != nil {
		return "", err
	}
	return ids.ParseHostID(id.String())
}
func newUniqueExecutionID(tx *bbolt.Tx, g ids.Generator) (ids.ExecutionID, error) {
	for range 16 {
		id, err := g.New(ids.TypeExecution)
		if err != nil {
			return "", err
		}
		parsed, err := ids.ParseExecutionID(id.String())
		if err != nil {
			return "", err
		}
		if tx.Bucket(bExecutions).Get([]byte(parsed.String())) == nil {
			return parsed, nil
		}
	}
	return "", fmt.Errorf("%w: exhausted execution ID collision retries", ErrConflict)
}
func newUniqueEventID(tx *bbolt.Tx, g ids.Generator) (ids.EventID, error) {
	for range 16 {
		id, err := g.New(ids.TypeEvent)
		if err != nil {
			return "", err
		}
		parsed, err := ids.ParseEventID(id.String())
		if err != nil {
			return "", err
		}
		if tx.Bucket(bEvents).Get([]byte(parsed.String())) == nil {
			return parsed, nil
		}
	}
	return "", fmt.Errorf("%w: exhausted event ID collision retries", ErrConflict)
}
func projectionDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
func corrupt(err error) error { return fmt.Errorf("%w: %v", ErrCorrupt, err) }

// Validate the nearest existing parent before creating a private directory.
// A group-writable state home is supported beneath a restricted user home.
func verifyStateParent(root string) error {
	for parent := filepath.Dir(root); ; parent = filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if errors.Is(err, fs.ErrNotExist) && parent != filepath.Dir(parent) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrPermission
		}
		mode := info.Mode().Perm()
		if mode&0022 == 0 {
			return nil
		}
		if mode&0002 == 0 {
			if home, err := os.UserHomeDir(); err == nil {
				rel, err := filepath.Rel(home, parent)
				if err == nil && rel != "." && filepath.IsLocal(rel) {
					h, err := os.Lstat(home)
					if err == nil && h.IsDir() && h.Mode().Perm()&0027 == 0 {
						return nil
					}
				}
			}
		}
		return fmt.Errorf("%w: unsafe state parent %s", ErrPermission, parent)
	}
}

func verifyOwnerDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: state root is not a directory", ErrPermission)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s must be 0700 or stricter (is %04o)", ErrPermission, path, info.Mode().Perm())
	}
	return nil
}
func verifyOwnerFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: journal must be a regular non-symlink file", ErrPermission)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s must be 0600 or stricter (is %04o)", ErrPermission, path, info.Mode().Perm())
	}
	return nil
}
func rejectSymlinks(path string) error {
	current := string(filepath.Separator)
	volume := filepath.VolumeName(path)
	rest := strings.TrimPrefix(path, volume+string(filepath.Separator))
	if volume != "" {
		current = volume + string(filepath.Separator)
	}
	for _, part := range strings.Split(rest, string(filepath.Separator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink traversal at %s", ErrPermission, current)
		}
	}
	return nil
}

var _ contracts.Journal = (*Journal)(nil)

// executionMatchesRawFilter decodes only the small state/labels header before
// hydrating immutable delegation and caller bindings.
func executionMatchesRawFilter(raw []byte, nonTerminalOnly bool, prefix string) (bool, error) {
	if !nonTerminalOnly && prefix == "" {
		return true, nil
	}
	var header struct {
		State  model.State `json:"state"`
		Labels []string    `json:"labels"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return false, corrupt(err)
	}
	if nonTerminalOnly && header.State.Terminal() {
		return false, nil
	}
	if prefix != "" {
		for _, label := range header.Labels {
			if strings.HasPrefix(label, prefix) {
				return true, nil
			}
		}
		return false, nil
	}
	return true, nil
}

// terminalRejectsEvent is shared by ingestion and partial retention. Cleanup
// can forget only events that a terminal execution cannot accept again.
// A terminal_conflict health event is accepted on a terminal execution so the
// runtime can durably record contradictory terminal evidence.
func terminalRejectsEvent(kind model.EventKind, sourceState *string) bool {
	switch kind {
	case model.EventStarted, model.EventProgress, model.EventAttention:
		return true
	case model.EventHealth:
		return sourceState == nil || *sourceState != "terminal_conflict"
	default:
		return false
	}
}
