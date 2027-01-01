package output

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// CompactErrorLimit bounds the default stderr error line, newline included.
const CompactErrorLimit = 300

// compactNextLimit reserves room for the message beside a long next command.
const compactNextLimit = 160

// CompactError is the default error line. The full ErrorDocument stays
// available behind --explain.
type CompactError struct {
	Code      Code   `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	WriteSent bool   `json:"write_sent"`
	Next      string `json:"next"`
}

// tokenDetails name the caller's offending input, most specific first.
var tokenDetails = []string{"flag", "field", "argument", "command", "subcommand", "topic", "ref", "reference", "adapter", "name", "label", "kind", "path"}

func (r Renderer) compactFailure(err *Error) error {
	line := CompactError{Code: err.Code, Message: err.Message, Retryable: err.Retryable, Next: r.HelpCommand}
	if line.Next == "" {
		line.Next = "agentctl help"
	}
	if r.WriteSent != nil {
		line.WriteSent = r.WriteSent(err)
	}
	for _, key := range tokenDetails {
		if token, ok := err.Details[key].(string); ok && token != "" {
			if !strings.Contains(line.Message, token) {
				line.Message += ": " + token
			}
			break
		}
	}
	if path, ok := err.Details["review_log"].(string); ok {
		line.Message += " (review_log " + path + ")"
	}
	if cause, ok := err.Details["cause"].(string); ok && cause != "" {
		line.Message += ": " + cause
	}
	if code, ok := err.Details["diagnostic_code"]; ok {
		line.Message = fmt.Sprintf("%v: %s", code, line.Message)
	}
	if id, ok := err.Details["execution_id"]; ok && len(err.NextActions) == 0 {
		line.Next = fmt.Sprintf("agentctl status %v", id)
	}
	for _, action := range err.NextActions {
		if next := shellCommand(action); len(next) <= compactNextLimit {
			line.Next = next
			break
		}
	}
	return writeCompact(r.ErrorWriter, line)
}

// writeCompact trims only the message, so code, flags and next stay exact.
func writeCompact(w io.Writer, line CompactError) error {
	message := strings.ToValidUTF8(line.Message, "�")
	for {
		encoded := marshalCompact(line)
		excess := len(encoded) + 1 - CompactErrorLimit
		if excess <= 0 || message == "" {
			_, err := w.Write([]byte(encoded + "\n"))
			return err
		}
		cut := max(len(message)-max(excess/2, 1), 0)
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut]
		line.Message = message + "…"
	}
}

// shellCommand renders one action as a pasteable command line.
func shellCommand(action NextAction) string {
	command := ShellCommand(action.Argv)
	if action.StdinFrom != "" {
		command += " < " + shellWord(action.StdinFrom)
	}
	return command
}

// ShellCommand quotes argv for a POSIX shell.
func ShellCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = shellWord(arg)
	}
	return strings.Join(parts, " ")
}

func shellWord(value string) string {
	if bareValue.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
