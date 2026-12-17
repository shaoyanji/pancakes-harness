// Package recall builds a disposable SQLite index for one branch snapshot.
package recall

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"unicode/utf8"

	"pancakes-harness/internal/eventlog"
)

// Python can be set to an absolute interpreter path at link time.
var Python = "python3"

//go:embed recall.py
var script string

const maxFactBytes = 512

type Fact struct {
	ID   string `json:"i"`
	Kind string `json:"k"`
	Text string `json:"t"`
}

type Index struct {
	dir string
}

// New expects events in append order, excluding the current turn.
func New(ctx context.Context, session, branch string, events []eventlog.Event) (*Index, error) {
	if session == "" || branch == "" {
		return nil, errors.New("recall: session and branch required")
	}
	// Preserve Go's exact wire encoding (including HTML escapes) for SQL budgeting.
	rows := make([]string, 0)
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.SessionID != session || e.BranchID != branch || e.ID == "" || e.BlobRef != "" {
			continue
		}
		text := factText(e)
		if len(text)+len(e.ID) > maxFactBytes || strings.TrimSpace(text) == "" {
			continue
		}
		if !utf8.ValidString(text) || !utf8.ValidString(e.ID) || credential.MatchString(text) {
			continue
		}
		raw, err := json.Marshal(Fact{ID: e.ID, Kind: e.Kind, Text: text})
		if err != nil {
			return nil, err
		}
		if len(raw) <= maxFactBytes {
			rows = append(rows, string(raw))
		}
	}
	dir, err := os.MkdirTemp("", "pancakes-recall-")
	if err != nil {
		return nil, err
	}
	idx := &Index{dir: dir}
	if _, err := idx.run(ctx, "build", rows); err != nil {
		return nil, errors.Join(err, idx.Close())
	}
	return idx, nil
}

var credential = regexp.MustCompile(`(?i)\bbearer\s+\S+|(?:password|passphrase|api[ _-]?key|token|secret)["']?\s*[:=]|-----BEGIN [A-Z ]*PRIVATE KEY`)

func factText(e eventlog.Event) string {
	var text string
	switch e.Kind {
	case eventlog.KindTurnUser, eventlog.KindTurnAgent:
		text, _ = e.Meta["text"].(string)
	case eventlog.KindSummaryCheckpoint:
		text, _ = e.Meta["summary"].(string)
	default:
		return ""
	}
	for _, key := range []string{"sensitive", "sensitive_local", "is_sensitive_local", "local_only", "private", "debug", "debug_never", "blob_ref"} {
		if v := e.Meta[key]; v != nil && v != false && v != "false" && v != "" {
			return ""
		}
	}
	return text
}

// Search returns at most three whole facts within a 1024-byte JSON array.
func (i *Index) Search(ctx context.Context, query string) ([]Fact, error) {
	out, err := i.run(ctx, "search", query)
	if err != nil {
		return nil, err
	}
	var facts []Fact
	if err := json.Unmarshal(out, &facts); err != nil {
		return nil, fmt.Errorf("recall: decode results: %w", err)
	}
	return facts, nil
}

func (i *Index) run(ctx context.Context, op string, data any) ([]byte, error) {
	if i.dir == "" {
		return nil, errors.New("recall: uninitialized index")
	}
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(data); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, Python, "-I", "-c", script, op)
	cmd.Dir = i.dir
	cmd.Stdin = &input
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("recall: %s: %w", op, err)
	}
	return out, nil
}

// Close removes the database and any journal left by an interrupted operation.
func (i *Index) Close() error {
	return os.RemoveAll(i.dir)
}
