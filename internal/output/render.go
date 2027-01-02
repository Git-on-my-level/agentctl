package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Git-on-my-level/agentctl/internal/redact"
)

type Mode string

const (
	Text Mode = "text"
	JSON Mode = "json"
)

func ParseMode(value string) (Mode, error) {
	mode := Mode(value)
	if mode != Text && mode != JSON {
		return "", fmt.Errorf("output must be text or json")
	}
	return mode, nil
}

type SideEffectClass string

const (
	ReadOnly                SideEffectClass = "read_only"
	LocalOperationalWrite   SideEffectClass = "local_operational_write"
	RemoteCoordinationWrite SideEffectClass = "remote_coordination_write"
	ExternalSideEffect      SideEffectClass = "external_side_effect"
)

type NextAction struct {
	Label string   `json:"label"`
	Argv  []string `json:"argv"`
	// StdinFrom names a file whose bytes the caller must pipe into argv's
	// stdin. It keeps Argv executable without embedding shell redirection.
	StdinFrom       string          `json:"stdin_from,omitempty"`
	Mutates         bool            `json:"mutates"`
	SideEffectClass SideEffectClass `json:"side_effect_class"`
	Preconditions   []string        `json:"preconditions"`
}
type Warning struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}
type SuccessDocument struct {
	OK            bool         `json:"ok"`
	SchemaVersion int          `json:"schema_version"`
	Result        any          `json:"result"`
	Warnings      []Warning    `json:"warnings,omitempty"`
	NextActions   []NextAction `json:"next_actions,omitempty"`
}

type Field struct {
	Name  string
	Value any
}
type Line struct {
	Lead   string
	Fields []Field
}
type Success struct {
	Result      any
	Warnings    []Warning
	NextActions []NextAction
	Lines       []Line
}
type Renderer struct {
	Mode         Mode
	Writer       io.Writer
	Warnings     []Warning
	warningsSent *atomic.Bool
	// ErrorWriter receives failures as one CompactError line. Internal
	// renderers leave it nil and keep the full ErrorDocument on Writer.
	ErrorWriter io.Writer
	// FullErrors keeps the complete document, in Mode, on ErrorWriter.
	FullErrors bool
	// HelpCommand is the fallback recovery command for errors without actions.
	HelpCommand string
	// WriteSent reports whether the failed invocation may have written state.
	WriteSent func(*Error) bool
}

func (r Renderer) WithWarnings(warnings ...Warning) Renderer {
	r.Warnings = append(append([]Warning{}, r.Warnings...), warnings...)
	r.warningsSent = &atomic.Bool{}
	return r
}

func (r Renderer) Success(value Success) error {
	if r.Writer == nil {
		return errors.New("output writer is nil")
	}
	warnings := append(r.claimWarnings(), value.Warnings...)
	if r.Mode == JSON {
		return writeJSON(r.Writer, SuccessDocument{OK: true, SchemaVersion: 1, Result: value.Result, Warnings: warnings, NextActions: value.NextActions})
	}
	for _, line := range value.Lines {
		if _, err := fmt.Fprintln(r.Writer, RenderLine(line)); err != nil {
			return err
		}
	}
	for _, action := range value.NextActions {
		if _, err := fmt.Fprintln(r.Writer, renderNextAction(action)); err != nil {
			return err
		}
	}
	if err := renderWarnings(r.Writer, warnings); err != nil {
		return err
	}
	return nil
}

func (r Renderer) Failure(err *Error) error {
	if err == nil {
		err = NewError(CodeInternal, "internal error", false)
	}
	safe := *err
	safe.Message = redact.Text(err.Message)
	if err.Details != nil {
		safe.Details = make(map[string]any, len(err.Details))
		for key, value := range err.Details {
			if text, ok := value.(string); ok {
				value = redact.Text(text)
			}
			safe.Details[key] = value
		}
	}
	err = &safe
	if r.ErrorWriter != nil {
		if !r.FullErrors {
			return r.compactFailure(err)
		}
		r.Writer = r.ErrorWriter
	}
	if r.Writer == nil {
		return errors.New("output writer is nil")
	}
	warnings := append(r.claimWarnings(), err.Warnings...)
	if r.Mode == JSON {
		return writeJSON(r.Writer, ErrorDocument{OK: false, SchemaVersion: 1, Error: err, Warnings: warnings})
	}
	fields := []Field{{"code", err.Code}, {"exit", err.ExitCode}, {"retryable", err.Retryable}, {"message", err.Message}}
	keys := make([]string, 0, len(err.Details))
	for key := range err.Details {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fields = append(fields, Field{key, err.Details[key]})
	}
	if _, writeErr := fmt.Fprintln(r.Writer, RenderLine(Line{Lead: "error", Fields: fields})); writeErr != nil {
		return writeErr
	}
	for _, action := range err.NextActions {
		if _, writeErr := fmt.Fprintln(r.Writer, renderNextAction(action)); writeErr != nil {
			return writeErr
		}
	}
	return renderWarnings(r.Writer, warnings)
}

func (r Renderer) claimWarnings() []Warning {
	if len(r.Warnings) == 0 {
		return nil
	}
	if r.warningsSent != nil && !r.warningsSent.CompareAndSwap(false, true) {
		return nil
	}
	return append([]Warning{}, r.Warnings...)
}

func renderWarnings(writer io.Writer, warnings []Warning) error {
	for _, warning := range warnings {
		fields := []Field{{"code", warning.Code}, {"message", warning.Message}}
		keys := make([]string, 0, len(warning.Details))
		for key := range warning.Details {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fields = append(fields, Field{key, warning.Details[key]})
		}
		if _, err := fmt.Fprintln(writer, RenderLine(Line{Lead: "warning", Fields: fields})); err != nil {
			return err
		}
	}
	return nil
}

var bareValue = regexp.MustCompile(`^[a-zA-Z0-9_./:@+-]+$`)

func RenderLine(line Line) string {
	var b strings.Builder
	b.WriteString(line.Lead)
	for _, field := range line.Fields {
		if field.Value == nil {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(field.Name)
		b.WriteByte('=')
		b.WriteString(renderValue(field.Value))
	}
	return b.String()
}
func renderValue(value any) string {
	switch v := value.(type) {
	case string:
		if bareValue.MatchString(v) {
			return v
		}
		return marshalCompact(v)
	case fmt.Stringer:
		return renderValue(v.String())
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	default:
		reflected := reflect.ValueOf(value)
		if reflected.IsValid() && reflected.Kind() == reflect.String {
			return renderValue(reflected.String())
		}
		return marshalCompact(v)
	}
}

func marshalCompact(value any) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return `"<unrenderable>"`
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}
func renderArgv(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = renderValue(arg)
	}
	return strings.Join(parts, " ")
}

func renderNextAction(action NextAction) string {
	line := "next " + renderArgv(action.Argv)
	if action.StdinFrom != "" {
		line += " stdin_from=" + renderValue(action.StdinFrom)
	}
	return line
}
func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}
