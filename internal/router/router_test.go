package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func testCatalog() Catalog {
	return Catalog{
		Tools: []ToolSpec{
			{
				Name:        "host_role",
				Description: "Look up a fleet host role",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"host":{"type":"string"}},"required":["host"]}`),
				ReadOnly:    true,
			},
			{
				Name:        "restart_service",
				Description: "Restart a systemd service",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"unit":{"type":"string"}},"required":["unit"]}`),
				ReadOnly:    false,
			},
		},
	}
}

func TestRouterExecutesValidatedReadOnlyTool(t *testing.T) {
	r := New(Config{
		Catalog: testCatalog(),
		ToolCaller: StaticToolCaller{
			Call: ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Confidence: 0.91, Calls: 1},
			OK:   true,
		},
		DecisionModel: FixedDecisionModel{Label: "c0", Probability: 0.95, Margin: 0.85},
	})

	dec, err := r.Route(context.Background(), RouteInput{Question: "what role is fern"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionExecuteTool {
		t.Fatalf("action: got %s want %s (reason=%s)", dec.Action, ActionExecuteTool, dec.Reason)
	}
	if dec.ToolCall == nil || dec.ToolCall.Tool != "host_role" || dec.ToolCall.Args["host"] != "fern" {
		t.Fatalf("unexpected tool call: %+v", dec.ToolCall)
	}
	if dec.Lane != LaneRunTool {
		t.Fatalf("lane: got %s want %s", dec.Lane, LaneRunTool)
	}
}

func TestRouterWriteSafetyRequiresAllowWrite(t *testing.T) {
	r := New(Config{
		Catalog: testCatalog(),
		ToolCaller: StaticToolCaller{
			Call: ProposedCall{Tool: "restart_service", Args: map[string]string{"unit": "caddy"}, Confidence: 0.99, Calls: 1},
			OK:   true,
		},
		DecisionModel: FixedDecisionModel{Label: "c0", Probability: 0.99, Margin: 0.95},
	})

	dec, err := r.Route(context.Background(), RouteInput{Question: "restart caddy"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionConfirm {
		t.Fatalf("expected confirm for write tool without allow_write, got %s", dec.Action)
	}

	allow := true
	dec2, err := r.Route(context.Background(), RouteInput{Question: "restart caddy", AllowWrite: &allow})
	if err != nil {
		t.Fatalf("Route with allow_write: %v", err)
	}
	if dec2.Action != ActionExecuteTool {
		t.Fatalf("expected execute_tool with allow_write=true, got %s", dec2.Action)
	}
}

func TestRouterConfidenceGateHoldsProposal(t *testing.T) {
	r := New(Config{
		Catalog: testCatalog(),
		ToolCaller: StaticToolCaller{
			Call: ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Confidence: 0.95, Calls: 1},
			OK:   true,
		},
		DecisionModel: FixedDecisionModel{Label: "c0", Probability: 0.60, Margin: 0.10},
	})

	dec, err := r.Route(context.Background(), RouteInput{Question: "what role is fern"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionConfirm {
		t.Fatalf("expected confirm below confidence gate, got %s", dec.Action)
	}
	if dec.ToolCall == nil || dec.ToolCall.Tool != "host_role" {
		t.Fatalf("expected proposed tool call preserved for confirmation, got %+v", dec.ToolCall)
	}
}

func TestRouterValidationBeforeConfidence(t *testing.T) {
	rawUnknown := []byte(`{"function_calls":[{"name":"invented_tool","arguments":{}}],"confidence":0.99}`)
	if _, _, err := ParseToolCall(rawUnknown, testCatalog()); !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("expected ErrUnknownTool, got %v", err)
	}

	rawMissing := []byte(`{"function_calls":[{"name":"host_role","arguments":{}}],"confidence":0.99}`)
	if _, _, err := ParseToolCall(rawMissing, testCatalog()); !errors.Is(err, ErrMissingArg) {
		t.Fatalf("expected ErrMissingArg, got %v", err)
	}

	r := New(Config{
		Catalog:       testCatalog(),
		ToolCaller:    StaticToolCaller{Err: ErrUnknownTool},
		DecisionModel: FixedDecisionModel{Label: "c0", Probability: 0.99, Margin: 0.99},
	})
	dec, err := r.Route(context.Background(), RouteInput{Question: "do something"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionDecline {
		t.Fatalf("expected decline for unknown tool, got %s", dec.Action)
	}
}

func TestRouterUngroundedDegradesToDirectInference(t *testing.T) {
	r := New(Config{
		Catalog:       testCatalog(),
		ToolCaller:    StaticToolCaller{Err: ErrUngrounded},
		DecisionModel: FixedDecisionModel{Label: "c0", Probability: 0.95, Margin: 0.90},
	})
	dec, err := r.Route(context.Background(), RouteInput{Question: "what is 2 plus 2"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionDirectInference {
		t.Fatalf("expected direct_inference on ungrounded fallback, got %s (reason=%s)", dec.Action, dec.Reason)
	}
}

func TestRouterMultiCallEscalates(t *testing.T) {
	r := New(Config{
		Catalog: testCatalog(),
		ToolCaller: StaticToolCaller{
			Call: ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Calls: 2},
			OK:   true,
		},
		DecisionModel: FixedDecisionModel{Label: "c0", Probability: 0.99, Margin: 0.99},
	})
	dec, err := r.Route(context.Background(), RouteInput{Question: "check fern and restart caddy"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionEscalate {
		t.Fatalf("expected escalate on multi-call, got %s", dec.Action)
	}
}

func TestRouterAllowToolsFalseSkipsCaller(t *testing.T) {
	r := New(Config{
		Catalog:       testCatalog(),
		ToolCaller:    StaticToolCaller{Err: errors.New("caller should not be invoked")},
		DecisionModel: RuleDecisionModel{},
	})
	allow := false
	dec, err := r.Route(context.Background(), RouteInput{Question: "summarize state", AllowTools: &allow})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionDirectInference {
		t.Fatalf("expected direct_inference when allow_tools=false, got %s", dec.Action)
	}
}

func TestHTTPAdaptersAndBudgetEnforcement(t *testing.T) {
	callerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"function_calls":[{"name":"host_role","arguments":{"host":"fern"}}],"confidence":0.92}`))
	}))
	defer callerSrv.Close()

	decisionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"decisions":{"lane":{"status":"selected","value":"c0","probability":0.93,"margin":0.80}}}`))
	}))
	defer decisionSrv.Close()

	r := New(Config{
		Catalog:       testCatalog(),
		ToolCaller:    HTTPToolCaller{Endpoint: callerSrv.URL},
		DecisionModel: HTTPDecisionModel{Endpoint: decisionSrv.URL},
	})

	dec, err := r.Route(context.Background(), RouteInput{Question: "what role is fern"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionExecuteTool {
		t.Fatalf("expected execute_tool via HTTP router models, got %s", dec.Action)
	}

	// Oversized prompt must be rejected before hitting the wire.
	oversized := strings.Repeat("x", MaxEnvelopeBytes)
	if _, err := r.Route(context.Background(), RouteInput{Question: oversized}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
}

func TestReplayToolCallerFixture(t *testing.T) {
	fixture := filepath.Join("..", "vox", "testdata", "needle-hostname.json")
	cat := Catalog{
		Tools: []ToolSpec{{Name: "host_name", Description: "hostname", ReadOnly: true}},
	}
	r := New(Config{
		Catalog:       cat,
		ToolCaller:    ReplayToolCaller{Path: fixture},
		DecisionModel: RuleDecisionModel{},
	})
	dec, err := r.Route(context.Background(), RouteInput{Question: "what is this machine's hostname"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionExecuteTool || dec.ToolCall == nil || dec.ToolCall.Tool != "host_name" {
		t.Fatalf("unexpected replay decision: %+v", dec)
	}
}

func TestUncertainNoToolDecisionConfirmsInsteadOfEscalating(t *testing.T) {
	r := New(Config{
		DecisionModel: FixedDecisionModel{Label: "c1", Probability: 0.45, Margin: 0.05},
	})
	dec, err := r.Route(context.Background(), RouteInput{Question: "ambiguous request"})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.Action != ActionConfirm {
		t.Fatalf("expected confirm when no-tool escalate verdict is below confidence gate, got %s", dec.Action)
	}
}

func TestHTTPModelsDoNotFollowRedirects(t *testing.T) {
	redirectHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirectHits++
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	caller := HTTPToolCaller{Endpoint: srv.URL + "/call"}
	if _, _, err := caller.Propose(context.Background(), "hello", testCatalog()); err == nil {
		t.Fatal("expected error on 307 redirect from HTTPToolCaller")
	}
	decision := HTTPDecisionModel{Endpoint: srv.URL + "/decide"}
	if _, err := decision.Decide(context.Background(), DecisionRequest{Question: "hello", Choices: []Choice{{Label: "c0", Text: "a"}}}); err == nil {
		t.Fatal("expected error on 307 redirect from HTTPDecisionModel")
	}
	if redirectHits != 0 {
		t.Fatalf("expected 0 redirect hits, got %d", redirectHits)
	}
}
