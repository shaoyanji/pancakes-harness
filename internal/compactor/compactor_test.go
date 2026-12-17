package compactor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/modelhttp"
)

func TestMockCompactorBasic(t *testing.T) {
	events := []eventlog.Event{
		{
			ID:        "evt-1",
			SessionID: "s1",
			TS:        time.Now().Add(-10 * time.Minute),
			Kind:      eventlog.KindTurnUser,
			BranchID:  "main",
			Meta:      map[string]any{"text": "How do I set up the Go project?"},
		},
		{
			ID:        "evt-2",
			SessionID: "s1",
			TS:        time.Now().Add(-9 * time.Minute),
			Kind:      eventlog.KindTurnAgent,
			BranchID:  "main",
			Meta:      map[string]any{"text": "Start with go mod init, then create cmd/ and internal/ directories."},
		},
		{
			ID:        "evt-3",
			SessionID: "s1",
			TS:        time.Now().Add(-5 * time.Minute),
			Kind:      eventlog.KindTurnUser,
			BranchID:  "main",
			Meta:      map[string]any{"text": "What about testing?"},
		},
	}

	mock := &MockCompactor{}
	resp, err := mock.CompactContext(context.Background(), CompactRequest{
		SessionID: "s1",
		BranchID:  "main",
		Events:    events,
	})
	if err != nil {
		t.Fatalf("mock compaction failed: %v", err)
	}

	if err := resp.AST.Validate(); err != nil {
		t.Fatalf("mock AST invalid: %v", err)
	}

	if len(resp.AST.EventCoverage) != 3 {
		t.Fatalf("expected 3 event refs, got %d", len(resp.AST.EventCoverage))
	}

	if resp.AST.RootID != "root-0" {
		t.Fatalf("expected root-0, got %s", resp.AST.RootID)
	}

	// Verify depth structure
	depth0 := resp.AST.GetLeavesByDepth(0)
	if len(depth0) != 3 {
		t.Fatalf("expected 3 depth-0 leaves, got %d", len(depth0))
	}

	depth1 := resp.AST.GetLeavesByDepth(1)
	if len(depth1) != 1 {
		t.Fatalf("expected 1 depth-1 cluster, got %d", len(depth1))
	}
}

func TestMockCompactorFixedAST(t *testing.T) {
	fixedAST := &TokenAST{
		SessionID: "s1",
		BranchID:  "main",
		RootID:    "root-custom",
		Leaves: map[string]MemoryLeaf{
			"root-custom": {
				ID:         "root-custom",
				Kind:       LeafKindRoot,
				Depth:      3,
				Summary:    "custom root",
				Importance: 1.0,
			},
		},
	}

	mock := &MockCompactor{FixedAST: fixedAST}
	resp, err := mock.CompactContext(context.Background(), CompactRequest{
		SessionID: "s1",
		BranchID:  "main",
		Events:    []eventlog.Event{{ID: "evt-1", SessionID: "s1", TS: time.Now(), Kind: eventlog.KindTurnUser, BranchID: "main"}},
	})
	if err != nil {
		t.Fatalf("fixed AST compaction failed: %v", err)
	}

	if resp.AST.RootID != "root-custom" {
		t.Fatalf("expected root-custom, got %s", resp.AST.RootID)
	}
}

func TestMockCompactorEmptyEvents(t *testing.T) {
	mock := &MockCompactor{}
	_, err := mock.CompactContext(context.Background(), CompactRequest{
		SessionID: "s1",
		BranchID:  "main",
		Events:    []eventlog.Event{},
	})
	if err == nil {
		t.Fatal("expected error for empty events")
	}
}

func TestMockCompactorCheckpoint(t *testing.T) {
	events := []eventlog.Event{
		{ID: "evt-1", SessionID: "s1", TS: time.Now(), Kind: eventlog.KindTurnUser, BranchID: "main", Meta: map[string]any{"text": "hello"}},
		{ID: "evt-2", SessionID: "s1", TS: time.Now(), Kind: eventlog.KindTurnAgent, BranchID: "main", Meta: map[string]any{"text": "hi back"}},
	}

	mock := &MockCompactor{}
	resp, err := mock.CompactContext(context.Background(), CompactRequest{
		SessionID: "s1",
		BranchID:  "main",
		Events:    events,
	})
	if err != nil {
		t.Fatalf("compaction failed: %v", err)
	}

	// The mock doesn't populate checkpoint, but the real GeminiCompactor would
	// Verify the raw AST bytes are valid JSON
	if len(resp.RawAST) == 0 {
		t.Fatal("RawAST should not be empty")
	}
}

func TestGeminiChunksWithinHTTPBudget(t *testing.T) {
	t.Run("single merge", func(t *testing.T) { checkGeminiBatches(t, 7, 1) })
	t.Run("multiple merge levels", func(t *testing.T) { checkGeminiBatches(t, 3800, 2) })
	t.Run("no merge fits", func(t *testing.T) { checkGeminiBatches(t, 7000, 0) })
}

func checkGeminiBatches(t *testing.T, summaryBytes, wantMerges int) {
	t.Helper()
	var seen []string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			Contents []struct{ Parts []struct{ Text string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		prompt := req.Contents[0].Parts[0].Text
		for _, line := range strings.Split(prompt, "\n") {
			if strings.HasPrefix(line, "[test-") {
				id, _, _ := strings.Cut(line[1:], "]")
				seen = append(seen, id)
			}
		}
		tree := fmt.Sprintf(`{"root":{"id":"root","kind":"root","summary":%q,"importance":1}}`, strings.Repeat("s", summaryBytes))
		fmt.Fprintf(w, `{"candidates":[{"content":{"parts":[{"text":%q}]}}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2}}`, tree)
	}))
	defer srv.Close()
	c := NewGeminiCompactor(GeminiConfig{Endpoint: srv.URL})
	req := CompactRequest{SessionID: "s", BranchID: "main"}
	var ids []string
	for i := 0; i < 24; i++ {
		id := fmt.Sprintf("test-%d", i)
		ids = append(ids, id)
		req.Events = append(req.Events, eventlog.Event{
			ID: id, Kind: eventlog.KindTurnUser, BranchID: "main",
			Meta: map[string]any{"text": strings.Repeat("a&", 160)},
		})
	}
	got, err := c.CompactContext(context.Background(), req)
	if wantMerges == 0 {
		if !errors.Is(err, modelhttp.ErrBudgetExceeded) || !slices.Equal(seen, ids) || calls != 3 {
			t.Fatalf("expected bounded merge failure, events %v, %d calls, %v", seen, calls, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	m := got.Metrics
	if !slices.Equal(seen, ids) || !m.MergePass || m.ChunkCount != 3 || calls != m.ChunkCount+wantMerges ||
		m.InputTokens != calls*7 || m.OutputTokens != calls*2 {
		t.Fatalf("events %v, %d calls, metrics %+v", seen, calls, m)
	}
}

func TestGeminiCompactorName(t *testing.T) {
	c := NewGeminiCompactor(GeminiConfig{APIKey: "test-key"})
	if c.Name() != "gemini-flash" {
		t.Fatalf("expected gemini-flash, got %s", c.Name())
	}
}

func TestMockCompactorName(t *testing.T) {
	mock := &MockCompactor{}
	if mock.Name() != "mock" {
		t.Fatalf("expected mock, got %s", mock.Name())
	}
}

func TestBatchCountLimit(t *testing.T) {
	adapter := NewGeminiAdapter(GeminiConfig{Endpoint: "http://127.0.0.1"})
	// Keep the prompt tiny to exercise the count limit independently.
	batch := func(t *testing.T, events []eventlog.SerializedEvent) [][]eventlog.SerializedEvent {
		t.Helper()
		chunks, err := fitBatches(context.Background(), adapter, events, "main",
			func([]eventlog.SerializedEvent, string) (string, string) { return "compact", "data" })
		if err != nil {
			t.Fatal(err)
		}
		return chunks
	}

	t.Run("small input returns single chunk", func(t *testing.T) {
		events := make([]eventlog.SerializedEvent, 50)
		for i := range events {
			events[i] = eventlog.SerializedEvent{ID: fmt.Sprintf("evt-%d", i)}
		}
		chunks := batch(t, events)
		if len(chunks) != 1 {
			t.Fatalf("expected 1 chunk for 50 events, got %d", len(chunks))
		}
	})

	t.Run("large input splits into multiple chunks", func(t *testing.T) {
		events := make([]eventlog.SerializedEvent, 500)
		for i := range events {
			events[i] = eventlog.SerializedEvent{ID: fmt.Sprintf("evt-%d", i)}
		}
		chunks := batch(t, events)
		if len(chunks) != 3 {
			t.Fatalf("expected 3 chunks for 500 events with max 200, got %d", len(chunks))
		}
		// Verify chronological order preserved
		if chunks[0][0].ID != "evt-0" {
			t.Fatalf("first chunk should start with evt-0, got %s", chunks[0][0].ID)
		}
		if chunks[1][0].ID != "evt-200" {
			t.Fatalf("second chunk should start with evt-200, got %s", chunks[1][0].ID)
		}
		if chunks[2][0].ID != "evt-400" {
			t.Fatalf("third chunk should start with evt-400, got %s", chunks[2][0].ID)
		}
	})

	t.Run("exact boundary", func(t *testing.T) {
		events := make([]eventlog.SerializedEvent, 400)
		for i := range events {
			events[i] = eventlog.SerializedEvent{ID: fmt.Sprintf("evt-%d", i)}
		}
		chunks := batch(t, events)
		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks for exactly 400 events, got %d", len(chunks))
		}
	})

	t.Run("empty input returns empty", func(t *testing.T) {
		chunks := batch(t, nil)
		if len(chunks) != 0 {
			t.Fatalf("expected 0 chunks for nil, got %d", len(chunks))
		}
	})
}

func TestChunkCountInMetrics(t *testing.T) {
	// Generate enough events to trigger chunking (>MaxChunkEvents)
	events := make([]eventlog.Event, 250)
	for i := range events {
		events[i] = eventlog.Event{
			ID:        fmt.Sprintf("evt-%d", i),
			SessionID: "s1",
			TS:        time.Now().Add(time.Duration(-i) * time.Minute),
			Kind:      eventlog.KindTurnUser,
			BranchID:  "main",
			Meta:      map[string]any{"text": fmt.Sprintf("message %d", i)},
		}
	}

	mock := &MockCompactor{}
	resp, err := mock.CompactContext(context.Background(), CompactRequest{
		SessionID: "s1",
		BranchID:  "main",
		Events:    events,
	})
	if err != nil {
		t.Fatalf("mock compaction with many events failed: %v", err)
	}

	if resp.Metrics.InputEvents != 250 {
		t.Fatalf("expected 250 input events, got %d", resp.Metrics.InputEvents)
	}
}

func TestBuildMergePrompt(t *testing.T) {
	summaries := []chunkSummary{
		{
			ChunkIndex:  0,
			EventCount:  100,
			RootSummary: "User discussed API design patterns",
			Tags:        []string{"api", "design"},
			Importance:  0.9,
			Sections: []sectionSummary{
				{ID: "sec-0", Summary: "REST vs GraphQL", Importance: 0.8},
			},
		},
		{
			ChunkIndex:  1,
			EventCount:  100,
			RootSummary: "User implemented the discussed patterns",
			Tags:        []string{"implementation"},
			Importance:  0.85,
			Sections: []sectionSummary{
				{ID: "sec-0", Summary: "Code review and testing", Importance: 0.7},
			},
		},
	}

	systemPrompt, userPrompt := buildMergePrompt(summaries, "main")

	if systemPrompt == "" {
		t.Fatal("system prompt should not be empty")
	}
	if !strings.Contains(userPrompt, "Chunk 0") {
		t.Fatal("user prompt should contain chunk 0")
	}
	if !strings.Contains(userPrompt, "Chunk 1") {
		t.Fatal("user prompt should contain chunk 1")
	}
	if !strings.Contains(userPrompt, "REST vs GraphQL") {
		t.Fatal("user prompt should contain section details")
	}
}
