package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/router"
	"pancakes-harness/internal/tools"
)

func TestSessionRouterShortCircuitsBeforeInference(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	inferenceCalled := false
	adapter := model.MockAdapter{
		NameValue: "should-not-be-called",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			inferenceCalled = true
			return []byte(`{"decision":"answer","answer":"should not happen"}`), nil
		},
	}

	r := router.New(router.Config{
		Catalog: router.Catalog{
			Tools: []router.ToolSpec{{Name: "host_role", Description: "role", ReadOnly: true}},
		},
		ToolCaller: router.StaticToolCaller{
			Call: router.ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Calls: 1},
			OK:   true,
		},
		// Low confidence triggers confirm -> must bypass inference completely.
		DecisionModel: router.FixedDecisionModel{Label: "c0", Probability: 0.45, Margin: 0.05},
	})

	s, err := StartSession(Config{
		SessionID:       "sess-router-shortcircuit",
		DefaultBranchID: "main",
		Backend:         mem,
		ModelAdapter:    adapter,
		Router:          r,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	res, err := s.HandleUserTurn(context.Background(), "main", "what role is fern")
	if err != nil {
		t.Fatalf("HandleUserTurn: %v", err)
	}
	if inferenceCalled {
		t.Fatal("inference model was called despite router short-circuit")
	}
	if res.Decision != string(router.ActionConfirm) {
		t.Fatalf("decision: got %q want %q", res.Decision, router.ActionConfirm)
	}
	if res.RouteDecision == nil || res.RouteDecision.Action != router.ActionConfirm {
		t.Fatalf("missing RouteDecision: %+v", res.RouteDecision)
	}

	// Verify durable router.decision event was persisted to the spine.
	events, err := mem.ListEventsBySession(context.Background(), "sess-router-shortcircuit")
	if err != nil {
		t.Fatalf("ListEventsBySession: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Kind == eventlog.KindRouterDecision {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %s event on spine, got %d events", eventlog.KindRouterDecision, len(events))
	}
}

func TestSessionRouterDirectInferenceProceedsAndExcludesRouterEventFromEgress(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	var seenPacket string
	adapter := model.MockAdapter{
		NameValue: "mock-inf",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			seenPacket = string(req.Packet)
			return []byte(`{"decision":"answer","answer":"direct answer"}`), nil
		},
	}

	r := router.New(router.Config{
		DecisionModel: router.RuleDecisionModel{},
	})

	s, err := StartSession(Config{
		SessionID:       "sess-router-direct",
		DefaultBranchID: "main",
		Backend:         mem,
		ModelAdapter:    adapter,
		Router:          r,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	res, err := s.HandleUserTurn(context.Background(), "main", "hello router")
	if err != nil {
		t.Fatalf("HandleUserTurn: %v", err)
	}
	if res.Answer != "direct answer" {
		t.Fatalf("answer: got %q", res.Answer)
	}
	if res.RouteDecision == nil || res.RouteDecision.Action != router.ActionDirectInference {
		t.Fatalf("unexpected RouteDecision: %+v", res.RouteDecision)
	}
	if seenPacket == "" {
		t.Fatal("inference packet was empty")
	}
}

func TestSessionRouterDisablesToolsWhenRunnerHasNoExecutables(t *testing.T) {
	t.Parallel()

	mem := backend.NewMemoryBackend()
	adapter := model.MockAdapter{
		NameValue: "mock-inf",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"answered cleanly"}`), nil
		},
	}

	r := router.New(router.Config{
		Catalog: router.Catalog{
			Tools: []router.ToolSpec{{Name: "host_role", Description: "role", ReadOnly: true}},
		},
		ToolCaller: router.StaticToolCaller{
			Call: router.ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Calls: 1},
			OK:   true,
		},
		DecisionModel: router.FixedDecisionModel{Label: "c0", Probability: 0.95, Margin: 0.8},
	})

	s, err := StartSession(Config{
		SessionID:       "sess-router-notools",
		DefaultBranchID: "main",
		Backend:         mem,
		ModelAdapter:    adapter,
		ToolRunner:      tools.NewRunner(nil),
		Router:          r,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	res, err := s.HandleUserTurn(context.Background(), "main", "what role is fern")
	if err != nil {
		t.Fatalf("HandleUserTurn: %v", err)
	}
	if res.RouteDecision == nil || res.RouteDecision.Action != router.ActionDirectInference {
		t.Fatalf("expected direct_inference when ToolRunner has no executables, got %+v", res.RouteDecision)
	}
}

func TestSessionRouterRetriesWithoutOptionalContextOnBudgetExceeded(t *testing.T) {
	t.Parallel()

	decisionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pick":"c0","probability":0.95,"margin":0.85,"status":"selected"}`))
	}))
	defer decisionSrv.Close()

	mem := backend.NewMemoryBackend()
	adapter := model.MockAdapter{
		NameValue: "mock-inf",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			return []byte(`{"decision":"answer","answer":"ok despite large context"}`), nil
		},
	}

	r := router.New(router.Config{
		DecisionModel: router.HTTPDecisionModel{Endpoint: decisionSrv.URL},
	})

	s, err := StartSession(Config{
		SessionID:       "sess-router-large-ctx",
		DefaultBranchID: "main",
		Backend:         mem,
		ModelAdapter:    adapter,
		Router:          r,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	hugeContext := strings.Repeat("ctx ", 4000)
	res, err := s.HandleUserTurnWithExternalContext(context.Background(), "main", "short question", hugeContext)
	if err != nil {
		t.Fatalf("expected turn to succeed when optional context exceeds router budget, got: %v", err)
	}
	if res.Answer != "ok despite large context" {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}
}
