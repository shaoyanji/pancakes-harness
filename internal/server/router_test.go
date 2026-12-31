package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/router"
)

func TestPostRouteIndependentOfInference(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	inferenceCalled := false
	adapter := model.MockAdapter{
		NameValue: "must-not-run",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			inferenceCalled = true
			return []byte(`{"decision":"answer","answer":"nope"}`), nil
		},
	}

	r := router.New(router.Config{
		Catalog: router.Catalog{
			Tools: []router.ToolSpec{{Name: "host_role", Description: "role", ReadOnly: true}},
		},
		ToolCaller: router.StaticToolCaller{
			Call: router.ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Confidence: 0.94, Calls: 1},
			OK:   true,
		},
		DecisionModel: router.FixedDecisionModel{Label: "c0", Probability: 0.96, Margin: 0.88},
	})

	srv, err := New(Config{
		Backend:      mem,
		ModelAdapter: adapter,
		Router:       r,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/route", bytes.NewReader([]byte(`{"question":"what role is fern"}`)))
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if inferenceCalled {
		t.Fatal("/v1/route must never invoke the inference model adapter")
	}
	var dec router.RouteDecision
	if err := json.Unmarshal(rec.Body.Bytes(), &dec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.Action != router.ActionExecuteTool || dec.ToolCall == nil || dec.ToolCall.Tool != "host_role" {
		t.Fatalf("unexpected route decision: %+v", dec)
	}

	// Verify /healthz reports router status.
	hRec := httptest.NewRecorder()
	hReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	srv.Handler().ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d", hRec.Code)
	}
	var hz healthzResponse
	if err := json.Unmarshal(hRec.Body.Bytes(), &hz); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if !hz.Router.Enabled || hz.Router.ToolCount != 1 {
		t.Fatalf("unexpected router health status: %+v", hz.Router)
	}
}

func TestPostRouteUnconfiguredReturns503(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	srv := newTestServer(t, mem)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/route", bytes.NewReader([]byte(`{"question":"hello"}`)))
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when router unconfigured, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPostRouteRejectsOversizedBody(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	r := router.New(router.Config{DecisionModel: router.RuleDecisionModel{}})
	srv, err := New(Config{
		Backend:      mem,
		ModelAdapter: model.MockAdapter{},
		Router:       r,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	oversized := `{"question":"` + strings.Repeat("a", 70*1024) + `"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/route", strings.NewReader(oversized))
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized route body, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFindTraceStopsAtCurrentTurnUserMessage(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	ctx := context.Background()
	now := time.Now().UTC()
	events := []eventlog.Event{
		{ID: "u1", SessionID: "s1", BranchID: "b1", TS: now, Kind: eventlog.KindTurnUser},
		{ID: "p1", SessionID: "s1", BranchID: "b1", TS: now, Kind: eventlog.KindPacketSent},
		{ID: "r1", SessionID: "s1", BranchID: "b1", TS: now, Kind: eventlog.KindResponseReceived},
		// Second turn short-circuited by router: no packet.sent or response.received.
		{ID: "u2", SessionID: "s1", BranchID: "b1", TS: now, Kind: eventlog.KindTurnUser},
		{ID: "rt2", SessionID: "s1", BranchID: "b1", TS: now, Kind: eventlog.KindRouterDecision},
	}
	for _, ev := range events {
		if err := mem.AppendEvent(ctx, ev); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	srv := newTestServer(t, mem)
	trace := srv.findTrace(context.Background(), "s1", "b1")
	if trace.PacketEventID != "" || trace.ResponseEventID != "" {
		t.Fatalf("expected empty trace for short-circuited turn, got %+v", trace)
	}
}
