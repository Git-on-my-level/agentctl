// Command checkpoint exchanges bounded, offline handoffs with no agent actions.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const usage = `checkpoint save PACKET NOTES [PREVIOUS_SHA256] < status.json
checkpoint inspect PACKET
checkpoint resume PACKET < status.json
Offline only. Use a private directory. Resume compares a new status export,
prints a manual handoff and never launches, retries or acknowledges work.`

var (
	conflict   = errors.New("checkpoint changed or belongs to another attempt")
	unsafeFile = errors.New("cannot read private input or commit packet safely")
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h") {
		fmt.Println(usage)
		return
	}
	if err := run(os.Args[1:], os.Stdin, os.Stdout, time.Now); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func readPacket(path string) (packet, error) {
	raw, err := readFile(path, 128<<10, true)
	if err != nil {
		return packet{}, err
	}
	var p packet
	if decode(raw, &p, true) != nil || p.Body.Version != 1 || !p.Body.Notes.valid() ||
		p.Body.Execution.Revision == 0 || p.Digest == "" || p.Digest != digest(p.Body) {
		return packet{}, invalid
	}
	// Canonical file bytes detect a cut-off final newline and missing zero fields.
	expected, err := json.Marshal(p)
	if err != nil || !bytes.Equal(raw, append(expected, '\n')) {
		return packet{}, invalid
	}
	return p, nil
}

func run(args []string, in io.Reader, out io.Writer, clock func() time.Time) error {
	if len(args) < 2 || !(args[0] == "save" && (len(args) == 3 || len(args) == 4) ||
		(args[0] == "inspect" || args[0] == "resume") && len(args) == 2) {
		return errors.New(usage)
	}
	path := args[1]
	var next packet
	var err error
	if args[0] == "save" {
		raw, err := readFile(args[2], 64<<10, false)
		var n notes
		if err != nil || decode(raw, &n, true) != nil {
			return invalid
		}
		next, err = fromStatus(in, n, clock())
		if err != nil {
			return err
		}
	}
	dir, err := privateDir(filepath.Dir(path), args[0] == "save")
	if err != nil {
		return unsafeFile
	}
	defer dir.Close()
	old, err := readPacket(path)
	if err != nil && !(args[0] == "save" && os.IsNotExist(err) && len(args) == 3) {
		if errors.Is(err, invalid) {
			return invalid
		}
		return unsafeFile
	}
	switch args[0] {
	case "save":
		if !next.Body.fresh(clock()) {
			return stale
		}
		if old.Digest != next.Digest {
			if old.Digest != "" {
				a, b := old.Body.Execution, next.Body.Execution
				if len(args) != 4 || args[3] != old.Digest || old.Body.Notes.ExecutionRef != next.Body.Notes.ExecutionRef ||
					a.Authority != b.Authority || a.AttemptDigest != b.AttemptDigest ||
					(a.ReceiptDigest != "" && a.ReceiptDigest != b.ReceiptDigest) ||
					(a.Issue != nil && (b.Issue == nil || *a.Issue != *b.Issue)) || (a.Run != nil && (b.Run == nil || *a.Run != *b.Run)) ||
					b.Revision < a.Revision || b.Updated.Before(a.Updated) || b.Observed.Before(a.Observed) ||
					(a.State.Terminal() && a.State != b.State) || (a.Revision == b.Revision && digest(a) != digest(b)) {
					return conflict
				}
			}
			raw, err := json.Marshal(next)
			if err != nil || len(raw) >= 128<<10 {
				return invalid
			}
			if replace(dir, path, append(raw, '\n')) != nil {
				return unsafeFile
			}
		}
		old = next
	case "resume":
		if !old.Body.fresh(clock()) {
			return stale
		}
		current, err := fromStatus(in, old.Body.Notes, clock())
		if err != nil {
			return err
		}
		if current.Digest != old.Digest || !old.Body.fresh(clock()) {
			return stale
		}
		latest, err := readPacket(path)
		if err != nil || latest.Digest != old.Digest {
			return conflict
		}
		return emit(out, struct {
			Packet           packet `json:"packet"`
			Disposition      string `json:"disposition"`
			AutomaticActions bool   `json:"automatic_actions"`
		}{old, old.Body.disposition(), false})
	}
	// Inspect is a locator for obtaining fresh evidence, even after expiry.
	return emit(out, map[string]any{"execution_ref": old.Body.Notes.ExecutionRef, "sha256": old.Digest, "revision": old.Body.Execution.Revision})
}

func emit(w io.Writer, v any) error {
	if json.NewEncoder(w).Encode(v) != nil {
		return errors.New("receipt write failed; inspect the packet before retrying")
	}
	return nil
}
