package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/ids"
	"github.com/Git-on-my-level/agentctl/internal/model"
)

// ExecutionHeader is the part of a stored execution that listing order and
// header filters read. Every field comes verbatim from the stored projection;
// hydration from immutable bindings never changes them.
type ExecutionHeader struct {
	ID        ids.ExecutionID
	CreatedAt time.Time
	State     model.State
	Liveness  model.Liveness
	Adapter   string
	Labels    []string
}

// SelectExecutions decodes only the header of every stored execution and
// passes them to choose, oldest first in ListExecutions order (created_at,
// then ID). It fully decodes, hydrates and validates only the IDs choose
// returns, in that order, inside the same read transaction. A listing that
// shows a few rows no longer pays to decode every retained execution.
func (j *Journal) SelectExecutions(ctx context.Context, choose func([]ExecutionHeader) []ids.ExecutionID) ([]model.Execution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var selected []model.Execution
	err := j.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bExecutions)
		headers := []ExecutionHeader{}
		if err := bucket.ForEach(func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var header ExecutionHeader
			if err := decodeExecutionHeader(raw, &header); err != nil {
				return corrupt(err)
			}
			headers = append(headers, header)
			return nil
		}); err != nil {
			return err
		}
		sort.Slice(headers, func(a, b int) bool {
			if headers[a].CreatedAt.Equal(headers[b].CreatedAt) {
				return headers[a].ID.String() < headers[b].ID.String()
			}
			return headers[a].CreatedAt.Before(headers[b].CreatedAt)
		})
		chosen := choose(headers)
		selected = make([]model.Execution, 0, len(chosen))
		for _, id := range chosen {
			if err := ctx.Err(); err != nil {
				return err
			}
			raw := bucket.Get([]byte(id.String()))
			if raw == nil {
				return ErrNotFound
			}
			var value model.Execution
			if err := decodeExecution(tx, raw, &value); err != nil {
				return corrupt(err)
			}
			if err := value.Validate(); err != nil {
				return corrupt(err)
			}
			selected = append(selected, value)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return selected, nil
}

// executionHeaderJSON is the reference decoding: decodeExecutionHeader must
// produce exactly what json.Unmarshal produces into this struct.
type executionHeaderJSON struct {
	ID        ids.ExecutionID `json:"id"`
	CreatedAt time.Time       `json:"created_at"`
	State     model.State     `json:"state"`
	Liveness  model.Liveness  `json:"liveness"`
	Adapter   string          `json:"adapter"`
	Labels    []string        `json:"labels"`
}

func (v executionHeaderJSON) header() ExecutionHeader {
	return ExecutionHeader{ID: v.ID, CreatedAt: v.CreatedAt, State: v.State, Liveness: v.Liveness, Adapter: v.Adapter, Labels: v.Labels}
}

var errHeaderScan = errors.New("execution header needs a full JSON decode")

// decodeExecutionHeader reads the header fields of one stored execution. The
// fast path walks only the top-level object: it decodes the six header values
// with encoding/json and skips every other value without decoding it. Anything
// unusual (escaped or non-ASCII keys, keys that differ from a header field only
// by case, malformed structure) falls back to json.Unmarshal, so header values
// always match the reference decoding. Skipped values are delimited, not
// validated: a listing tolerates a malformed non-header field in a row it does
// not show, while every row it shows is still fully decoded and validated.
func decodeExecutionHeader(raw []byte, header *ExecutionHeader) error {
	var fast executionHeaderJSON
	if err := scanExecutionHeader(raw, &fast); err == nil {
		*header = fast.header()
		return nil
	}
	var slow executionHeaderJSON
	if err := json.Unmarshal(raw, &slow); err != nil {
		return err
	}
	*header = slow.header()
	return nil
}

func scanExecutionHeader(raw []byte, out *executionHeaderJSON) error {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return errHeaderScan
	}
	i = skipSpace(raw, i+1)
	if i < len(raw) && raw[i] == '}' {
		return trailingSpaceOnly(raw, i+1)
	}
	for {
		if i >= len(raw) || raw[i] != '"' {
			return errHeaderScan
		}
		keyStart := i + 1
		keyEnd := keyStart
		for keyEnd < len(raw) && raw[keyEnd] != '"' {
			// Escapes and non-ASCII bytes can alias a field name under
			// encoding/json's matching; leave those to the reference decoder.
			if raw[keyEnd] == '\\' || raw[keyEnd] >= 0x80 || raw[keyEnd] < 0x20 {
				return errHeaderScan
			}
			keyEnd++
		}
		if keyEnd >= len(raw) {
			return errHeaderScan
		}
		key := raw[keyStart:keyEnd]
		i = skipSpace(raw, keyEnd+1)
		if i >= len(raw) || raw[i] != ':' {
			return errHeaderScan
		}
		valueStart := skipSpace(raw, i+1)
		valueEnd, ok := skipJSONValue(raw, valueStart)
		if !ok {
			return errHeaderScan
		}
		var target any
		switch string(key) {
		case "id":
			target = &out.ID
		case "created_at":
			target = &out.CreatedAt
		case "state":
			target = &out.State
		case "liveness":
			target = &out.Liveness
		case "adapter":
			target = &out.Adapter
		case "labels":
			target = &out.Labels
		default:
			if foldsToHeaderField(key) {
				return errHeaderScan
			}
		}
		if target != nil {
			if err := json.Unmarshal(raw[valueStart:valueEnd], target); err != nil {
				return errHeaderScan
			}
		}
		i = skipSpace(raw, valueEnd)
		if i >= len(raw) {
			return errHeaderScan
		}
		switch raw[i] {
		case ',':
			i = skipSpace(raw, i+1)
		case '}':
			return trailingSpaceOnly(raw, i+1)
		default:
			return errHeaderScan
		}
	}
}

var headerFieldNames = []string{"id", "created_at", "state", "liveness", "adapter", "labels"}

// foldsToHeaderField reports an ASCII key that encoding/json would match to a
// header field case-insensitively (keys here are ASCII-only).
func foldsToHeaderField(key []byte) bool {
	for _, name := range headerFieldNames {
		if len(name) != len(key) {
			continue
		}
		match := true
		for k := range key {
			c := key[k]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != name[k] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func skipSpace(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\t') {
		i++
	}
	return i
}

func trailingSpaceOnly(raw []byte, i int) error {
	if skipSpace(raw, i) != len(raw) {
		return errHeaderScan
	}
	return nil
}

// skipJSONValue returns the index just past the value starting at i. It
// tracks strings (with escapes) and nesting; scalars end at a delimiter.
func skipJSONValue(raw []byte, i int) (int, bool) {
	if i >= len(raw) {
		return 0, false
	}
	switch raw[i] {
	case '"':
		return skipJSONString(raw, i)
	case '{', '[':
		depth := 0
		for i < len(raw) {
			switch raw[i] {
			case '"':
				end, ok := skipJSONString(raw, i)
				if !ok {
					return 0, false
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return 0, false
	default:
		start := i
		for i < len(raw) {
			switch raw[i] {
			case ',', '}', ']', ' ', '\n', '\r', '\t':
				return i, i > start
			}
			i++
		}
		return i, i > start
	}
}

func skipJSONString(raw []byte, i int) (int, bool) {
	for i++; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			return i + 1, true
		}
	}
	return 0, false
}
