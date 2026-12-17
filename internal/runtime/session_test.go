package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pancakes-harness/internal/assembler"
	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/backend/xs"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/hermes"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/router"
	"pancakes-harness/internal/tools"
)

func TestHermesTurnDeadlineRetainsAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-ctx.Done()
	}))
	defer upstream.Close()
	db := backend.NewMemoryBackend()
	session, err := StartSession(Config{
		SessionID: "timeout", Backend: db, ModelAdapter: model.MockAdapter{},
		Router: router.New(router.Config{Planner: hermes.NewForTest(upstream.URL, upstream.URL)}),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.HandleUserTurn(ctx, "main", "what is the status?")
	if !errors.Is(err, context.DeadlineExceeded) || result.PacketEnvelopeBytes == 0 {
		t.Fatalf("expected deadline during planning, got %+v, %v", result, err)
	}
	events, err := db.ListEventsBySession(context.Background(), "timeout")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{eventlog.KindTurnUser, eventlog.KindPacketSent, eventlog.KindRouterDecision}
	if !slices.Equal(kinds(events), want) || events[1].Meta["attempts"] != 1 || events[2].Meta["status"] != "failed" {
		t.Fatalf("deadline receipts: %+v", events)
	}
}

func TestEndToEndLocalSessionValidModelResponse(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	m := model.MockAdapter{
		NameValue: "mock",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"hello from agent"}`), nil
		},
	}
	s, err := StartSession(Config{
		SessionID:    "s-e2e-answer",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   tools.NewRunner(nil),
		ModelHeaders: []assembler.Header{{Name: "Content-Type", Value: "application/json"}},
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	res, err := s.HandleUserTurn(context.Background(), "main", "hi")
	if err != nil {
		t.Fatalf("handle turn: %v", err)
	}
	if res.Answer != "hello from agent" {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}

	events, err := mem.ListEventsBySession(context.Background(), "s-e2e-answer")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("expected persisted events")
	}
	if !containsKind(events, eventlog.KindTurnUser) || !containsKind(events, eventlog.KindTurnAgent) {
		t.Fatalf("expected persisted user+agent turns, got %#v", kinds(events))
	}
}

func TestEndToEndToolCallFlowPersistsToolEvents(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	step := 0
	m := model.MockAdapter{
		NameValue: "mock-tools",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			step++
			if step == 1 {
				return []byte(`{"decision":"tool_calls","tool_calls":[{"tool":"echo_tool","call_id":"c1","args":{"q":"weather"}}]}`), nil
			}
			if !strings.Contains(string(req.Packet), "summary://tool/c1") {
				return []byte(`{"decision":"answer","answer":"missing followup summary ref"}`), nil
			}
			return []byte(`{"decision":"answer","answer":"tool integrated"}`), nil
		},
	}

	runner := tools.NewRunner(map[string]tools.CommandSpec{
		"echo_tool": {
			Path: "sh",
			Args: []string{"-c", `cat >/dev/null; printf '{"ok":true,"call_id":"c1","result":{"payload":"big output"},"summary":"tool summary","artifacts":[]}'`},
		},
	})
	s, err := StartSession(Config{
		SessionID:    "s-e2e-tool",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   runner,
		ModelHeaders: []assembler.Header{{Name: "Content-Type", Value: "application/json"}},
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	res, err := s.HandleUserTurn(context.Background(), "main", "use tool please")
	if err != nil {
		t.Fatalf("handle turn: %v", err)
	}
	if res.Answer != "tool integrated" {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}
	events, err := mem.ListEventsBySession(context.Background(), "s-e2e-tool")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !containsKind(events, eventlog.KindToolRequest) || !containsKind(events, eventlog.KindToolResult) {
		t.Fatalf("expected tool events persisted, got %#v", kinds(events))
	}
}

func TestReplayRebuildsSessionStateAfterSeveralTurns(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	m := model.MockAdapter{
		NameValue: "mock-replay",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"ok"}`), nil
		},
	}
	s, err := StartSession(Config{
		SessionID:    "s-replay-runtime",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   tools.NewRunner(nil),
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	_, _ = s.HandleUserTurn(context.Background(), "main", "first")
	if err := s.ForkBranch(context.Background(), "main", "alt"); err != nil {
		t.Fatalf("fork branch: %v", err)
	}
	_, _ = s.HandleUserTurn(context.Background(), "alt", "branch turn")
	_, _ = s.HandleUserTurn(context.Background(), "main", "second")

	replayed, err := s.ReplaySession(context.Background())
	if err != nil {
		t.Fatalf("replay session: %v", err)
	}
	if replayed.SessionState.EventCount < 6 {
		t.Fatalf("expected multiple persisted events, got %d", replayed.SessionState.EventCount)
	}
	if replayed.Branches["main"] == "" || replayed.Branches["alt"] == "" {
		t.Fatalf("expected replayed branch heads for main+alt, got %#v", replayed.Branches)
	}
}

func TestOutboundModelPacketsRemainUnderBudgetInLongConversationFlow(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	m := model.MockAdapter{
		NameValue: "mock-long",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"ok"}`), nil
		},
	}
	s, err := StartSession(Config{
		SessionID:    "s-long-runtime",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   tools.NewRunner(nil),
		ModelHeaders: []assembler.Header{{Name: "Content-Type", Value: "application/json"}},
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	longTurn := strings.Repeat("local-memory-chunk-", 120)
	for i := 0; i < 12; i++ {
		if _, err := s.HandleUserTurn(context.Background(), "main", longTurn); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}

	events, err := mem.ListEventsBySession(context.Background(), "s-long-runtime")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	candidates := filterKind(events, eventlog.KindPacketCandidate)
	if len(candidates) == 0 {
		t.Fatal("expected packet candidate events")
	}
	for _, e := range candidates {
		val := readMetaString(e.Meta, "envelope_bytes")
		n, convErr := strconv.Atoi(val)
		if convErr != nil {
			t.Fatalf("bad envelope_bytes value %q: %v", val, convErr)
		}
		if n > assembler.MaxEnvelopeBytes {
			t.Fatalf("packet candidate exceeded budget: %d", n)
		}
	}
}

func TestMalformedModelResponseDoesNotCorruptRuntimeState(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	m := model.MockAdapter{
		NameValue: "mock-bad",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"answer":"missing decision"}`), nil
		},
	}
	s, err := StartSession(Config{
		SessionID:    "s-malformed-runtime",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   tools.NewRunner(nil),
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	_, err = s.HandleUserTurn(context.Background(), "main", "hi")
	if !errors.Is(err, model.ErrMalformedModelResponse) {
		t.Fatalf("expected malformed response error, got %v", err)
	}

	events, err := mem.ListEventsBySession(context.Background(), "s-malformed-runtime")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !containsKind(events, eventlog.KindResponseInvalid) {
		t.Fatalf("expected response.invalid_schema event, got %#v", kinds(events))
	}
	if containsKind(events, eventlog.KindTurnAgent) {
		t.Fatalf("agent turn must not be persisted on malformed model response, got %#v", kinds(events))
	}
}

func TestBackendSwapDoesNotChangeRuntimeBehavior(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, b backend.Backend, sessionID string) string {
		t.Helper()
		m := model.MockAdapter{
			NameValue: "mock-swap",
			CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
				return []byte(`{"decision":"answer","answer":"consistent"}`), nil
			},
		}
		s, err := StartSession(Config{
			SessionID:    sessionID,
			Backend:      b,
			ModelAdapter: m,
			ToolRunner:   tools.NewRunner(nil),
		})
		if err != nil {
			t.Fatalf("start session: %v", err)
		}
		res, err := s.HandleUserTurn(context.Background(), "main", "hello")
		if err != nil {
			t.Fatalf("handle turn: %v", err)
		}
		return res.Answer
	}

	mem := backend.NewMemoryBackend()
	xsBackend := xs.NewAdapter(
		xs.Config{Command: "sh", HealthArgs: []string{"-c", "echo ok"}},
		xs.WithCommandRunner(func(ctx context.Context, command string, args ...string) ([]byte, error) {
			return []byte("ok"), nil
		}),
	)

	a := run(t, mem, "s-swap-mem")
	b := run(t, xsBackend, "s-swap-xs")
	if a != b {
		t.Fatalf("expected equal runtime-facing behavior across backends: %q vs %q", a, b)
	}
}

func TestPacketSentPersistsBeforeResponseReceived(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	m := model.MockAdapter{
		NameValue: "mock-order",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"ok"}`), nil
		},
	}
	s, err := StartSession(Config{
		SessionID:    "s-trace-order",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   tools.NewRunner(nil),
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	if _, err := s.HandleUserTurn(context.Background(), "main", "hi"); err != nil {
		t.Fatalf("handle turn: %v", err)
	}

	events, err := mem.ListEventsBySession(context.Background(), "s-trace-order")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}

	packetIdx := -1
	responseIdx := -1
	for i, e := range events {
		if packetIdx == -1 && e.Kind == eventlog.KindPacketSent {
			packetIdx = i
		}
		if responseIdx == -1 && e.Kind == eventlog.KindResponseReceived {
			responseIdx = i
		}
	}
	if packetIdx == -1 || responseIdx == -1 {
		t.Fatalf("expected packet.sent and response.received, got %#v", kinds(events))
	}
	if packetIdx > responseIdx {
		t.Fatalf("expected packet.sent before response.received, got packet_idx=%d response_idx=%d", packetIdx, responseIdx)
	}
}

func TestExternalContextStatusRecordedInPacketEvents(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	m := model.MockAdapter{
		NameValue: "mock-ext",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"ok"}`), nil
		},
	}
	s, err := StartSession(Config{
		SessionID:    "s-ext-status",
		Backend:      mem,
		ModelAdapter: m,
		ToolRunner:   tools.NewRunner(nil),
		ModelHeaders: []assembler.Header{{Name: "Content-Type", Value: "application/json"}},
	})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	_, err = s.HandleUserTurnWithExternalContext(context.Background(), "main", "hi", strings.Repeat("E", 14000))
	if err != nil {
		t.Fatalf("handle turn with external context: %v", err)
	}

	events, err := mem.ListEventsBySession(context.Background(), "s-ext-status")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	foundCandidate := false
	foundSent := false
	for _, e := range events {
		if e.Kind != eventlog.KindPacketCandidate && e.Kind != eventlog.KindPacketSent {
			continue
		}
		status := readMetaString(e.Meta, "external_context_status")
		if status != "dropped_budget" {
			t.Fatalf("expected dropped_budget status on %s, got %q meta=%#v", e.Kind, status, e.Meta)
		}
		if readMetaString(e.Meta, "external_context_bytes") != "14000" {
			t.Fatalf("expected external_context_bytes=14000 on %s, meta=%#v", e.Kind, e.Meta)
		}
		if e.Kind == eventlog.KindPacketCandidate {
			foundCandidate = true
		}
		if e.Kind == eventlog.KindPacketSent {
			foundSent = true
		}
	}
	if !foundCandidate || !foundSent {
		t.Fatalf("expected both packet.candidate and packet.sent events, got %#v", kinds(events))
	}
}

func containsKind(events []eventlog.Event, kind string) bool {
	for _, e := range events {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func filterKind(events []eventlog.Event, kind string) []eventlog.Event {
	out := make([]eventlog.Event, 0)
	for _, e := range events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func kinds(events []eventlog.Event) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}
