package recall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pancakes-harness/internal/eventlog"
)

func turn(id, text string) eventlog.Event {
	return eventlog.Event{
		ID: id, SessionID: "s", BranchID: "main", Kind: eventlog.KindTurnUser,
		Meta: map[string]any{"text": text},
	}
}

func index(t *testing.T, events ...eventlog.Event) *Index {
	t.Helper()
	idx, err := New(context.Background(), "s", "main", events)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	})
	return idx
}

func search(t *testing.T, idx *Index, query string) []Fact {
	t.Helper()
	got, err := idx.Search(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRankBeforeLimit(t *testing.T) {
	events := []eventlog.Event{
		turn("old", "Atlas runs in Zürich"),
		turn("agent", "Atlas runs in Zürich"),
		turn("rare", "Atlas was renamed"),
	}
	events[1].Kind = eventlog.KindTurnAgent
	for n := 0; n < 3000; n++ {
		events = append(events, turn(fmt.Sprint(n), fmt.Sprintf("The Zürich record is %d", n)))
	}
	want := []Fact{
		{"agent", eventlog.KindTurnAgent, "Atlas runs in Zürich"},
		{"rare", eventlog.KindTurnUser, "Atlas was renamed"},
		{"2999", eventlog.KindTurnUser, "The Zürich record is 2999"},
	}
	for range 2 {
		idx := index(t, events...)
		for range 2 {
			got := search(t, idx, "What is the atlas ZÜRICH Zürich?")
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("ranked %v, want %v", got, want)
			}
		}
		for _, q := range []string{"", "What is the unrelated?", "' OR 1=1 --"} {
			if got := search(t, idx, q); len(got) != 0 {
				t.Errorf("%q unexpectedly matched %v", q, got)
			}
		}
	}
}

func TestExclusionsBeforeStorage(t *testing.T) {
	events := []eventlog.Event{
		turn("sibling", "offlimits"), turn("foreign", "offlimits"),
		turn("blob", "offlimits"), turn("password", "password=offlimits"),
		turn("oversize", "offlimits"+strings.Repeat("x", 5000)),
	}
	events[0].BranchID = "other"
	events[1].SessionID = "other"
	events[2].BlobRef = "local"
	for _, kind := range []string{eventlog.KindToolResult, eventlog.KindToolRequest,
		eventlog.KindToolFailure, eventlog.KindRouterDecision, eventlog.KindPacketSent,
		eventlog.KindConsultResolved, "debug.trace", "unknown"} {
		e := turn(kind, "offlimits")
		e.Kind = kind
		e.Meta["summary"] = "offlimits"
		events = append(events, e)
	}
	for _, key := range []string{"sensitive", "sensitive_local", "local_only", "private", "debug"} {
		e := turn(key, "offlimits")
		e.Meta[key] = "true"
		events = append(events, e)
	}
	checkpoint := turn("cp", "offlimits")
	checkpoint.Kind = eventlog.KindSummaryCheckpoint
	checkpoint.Meta["summary"] = "Use SQLite数据库索引 for Straße"
	idx := index(t, append(events, checkpoint)...)
	data, err := os.ReadFile(filepath.Join(idx.dir, "recall.db"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("offlimits")) {
		t.Fatal("excluded text reached SQLite")
	}
	for _, q := range []string{"数据库", "STRASSE"} {
		got := search(t, idx, q)
		if len(got) != 1 || got[0].ID != "cp" || got[0].Text != checkpoint.Meta["summary"] {
			t.Errorf("query %q got %v", q, got)
		}
	}
}

func TestCompleteFactsWithinJSONBudget(t *testing.T) {
	events := []eventlog.Event{turn("small", "signal fits")}
	for n := 0; n < 4; n++ {
		events = append(events, turn(fmt.Sprint(n), fmt.Sprintf("signal %d %s", n, strings.Repeat("&", 72))))
	}
	idx := index(t, events...)
	got := search(t, idx, "signal")
	b, err := json.Marshal(got)
	if err != nil || len(b) > 1024 || len(got) != 3 {
		t.Fatalf("encoded %d bytes, %d facts, err %v", len(b), len(got), err)
	}
	for n, e := range []eventlog.Event{events[4], events[3], events[0]} {
		if got[n].ID != e.ID || got[n].Text != e.Meta["text"] {
			t.Errorf("missing whole fact %s in %v", e.ID, got)
		}
	}
}

func TestScratchLifecycle(t *testing.T) {
	idx := index(t)
	info, err := os.Stat(idx.dir)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("expected private scratch directory: %v, %v", info, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := idx.Search(ctx, "cancel"); !errors.Is(err, context.Canceled) {
		t.Errorf("search: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(idx.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory still present: %v", err)
	}
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	if _, err := New(ctx, "s", "main", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("build: %v", err)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Errorf("failed build left files: %v, %v", files, err)
	}
}

func TestSingleCharacterKeywords(t *testing.T) {
	idx := index(t, turn("code", "C language"), turn("db", "数据库"), turn("number", "version 7"))
	for keyword, want := range map[string]string{"C": "code", "库": "db", "7": "number"} {
		if got := search(t, idx, keyword); len(got) != 1 || got[0].ID != want {
			t.Errorf("%q returned %v", keyword, got)
		}
	}
}
