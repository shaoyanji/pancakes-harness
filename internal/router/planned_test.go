package router

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"pancakes-harness/internal/tooling"
)

type recordingCaller struct {
	ToolCaller
	calls    int
	question string
	catalog  Catalog
}

func (c *recordingCaller) Propose(ctx context.Context, question string, catalog Catalog) (ProposedCall, bool, error) {
	c.calls++
	c.question, c.catalog = question, catalog
	return c.ToolCaller.Propose(ctx, question, catalog)
}

type unexpectedDecision struct{ FixedDecisionModel }

func (unexpectedDecision) Decide(context.Context, DecisionRequest) (Verdict, error) {
	panic("Bind requested a second decision")
}

func plannedVerdict() Verdict {
	return Verdict{Status: "selected", Pick: LaneRunTool, Probability: .95, Margin: .8, Model: "planner"}
}

func TestBindOnlySendsSelectedSchemaAndQuestion(t *testing.T) {
	catalog := testCatalog()
	spec := ToolSpec{Name: "host_name", Description: "hostname", ReadOnly: true}
	catalog.Tools = append(catalog.Tools, spec)
	caller := &recordingCaller{ToolCaller: ReplayToolCaller{
		Path: filepath.Join("..", "vox", "testdata", "needle-hostname.json"),
	}}
	r := New(Config{Catalog: catalog, ToolCaller: caller, DecisionModel: unexpectedDecision{}})
	question := "what is this machines hostname"
	verdict := plannedVerdict()
	got, err := r.Bind(context.Background(), question, spec.Name, verdict, false)
	if err != nil || got.Action != ActionExecuteTool || got.ToolCall == nil || got.ToolCall.Tool != spec.Name {
		t.Fatalf("Bind = %+v, %v", got, err)
	}
	if caller.calls != 1 || caller.question != question || !reflect.DeepEqual(caller.catalog.Tools, []ToolSpec{spec}) {
		t.Fatalf("unexpected caller input: %+v", caller)
	}
	if got.Verdict != verdict || got.DecisionModel != verdict.Model || got.ToolCaller != "replay" || got.Lane != LaneRunTool {
		t.Fatalf("unexpected routing trace: %+v", got)
	}
}

func TestBindRejectsInvalidProposalsBeforeConfidence(t *testing.T) {
	for _, tt := range []struct {
		name   string
		caller ToolCaller
		want   Action
	}{
		{"no caller", nil, ActionDecline},
		{"unavailable", NeedleToolCaller{}, ActionDecline},
		{"abstention", StaticToolCaller{}, ActionDecline},
		{"ungrounded", StaticToolCaller{Err: ErrUngrounded}, ActionDecline},
		{"unknown", StaticToolCaller{Err: ErrUnknownTool}, ActionDecline},
		{"different catalog tool", StaticToolCaller{OK: true, Call: ProposedCall{
			Tool: "restart_service", Args: map[string]string{"unit": "caddy"}, Calls: 1,
		}}, ActionDecline},
		{"missing argument", StaticToolCaller{OK: true, Call: ProposedCall{Tool: "host_role", Calls: 1}}, ActionDecline},
		{"empty argument", StaticToolCaller{OK: true, Call: ProposedCall{
			Tool: "host_role", Args: map[string]string{"host": ""}, Calls: 1,
		}}, ActionDecline},
		{"multiple calls", StaticToolCaller{OK: true, Call: ProposedCall{
			Tool: "host_role", Args: map[string]string{"host": "fern"}, Calls: 2,
		}}, ActionEscalate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := New(Config{Catalog: testCatalog(), ToolCaller: tt.caller, DecisionModel: unexpectedDecision{}})
			got, err := r.Bind(context.Background(), "role of fern", "host_role", Verdict{}, false)
			if err != nil || got.Action != tt.want || got.ToolCall != nil || got.Reason == "" {
				t.Fatalf("Bind = %+v, %v, want %s", got, err, tt.want)
			}
		})
	}
}

func TestBindFailsBeforeCallerForUnknownToolAndPropagatesCallerErrors(t *testing.T) {
	caller := &recordingCaller{ToolCaller: StaticToolCaller{Err: ErrBudgetExceeded}}
	r := New(Config{Catalog: testCatalog(), ToolCaller: caller})
	got, err := r.Bind(context.Background(), "role of fern", "unknown", plannedVerdict(), false)
	if err != nil || got.Action != ActionDecline || caller.calls != 0 {
		t.Fatalf("unexpected unknown tool outcome: %+v, %v, calls=%d", got, err, caller.calls)
	}
	got, err = r.Bind(context.Background(), "role of fern", "host_role", plannedVerdict(), false)
	if !errors.Is(err, ErrBudgetExceeded) || got.Action != ActionDecline || caller.calls != 1 {
		t.Fatalf("unexpected caller failure: %+v, %v, calls=%d", got, err, caller.calls)
	}
}

func TestBindAppliesToolGateWithoutExecution(t *testing.T) {
	reg := tooling.NewRegistry()
	err := reg.Register(tooling.Tool{
		Name: "host_role", Schema: tooling.ToolSchema{Input: map[string]any{"host": "string"}},
		Handler: func(context.Context, map[string]any) (map[string]any, error) {
			t.Fatal("Bind executed a tool")
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := ProposedCall{Tool: "host_role", Args: map[string]string{"host": "fern"}, Calls: 1}
	r := New(Config{
		Catalog: testCatalog(), ToolGate: tooling.NewGate(reg, nil),
		ToolCaller: StaticToolCaller{OK: true, Call: call}, DecisionModel: unexpectedDecision{},
	})
	for question, want := range map[string]Action{"role of fern": ActionExecuteTool, "role of pine": ActionDecline} {
		got, err := r.Bind(context.Background(), question, call.Tool, plannedVerdict(), false)
		if err != nil || got.Action != want {
			t.Fatalf("%q: Bind = %+v, %v, want %s", question, got, err, want)
		}
	}
}

func TestBindRequiresConfidentPlanAndBothWritePermissions(t *testing.T) {
	call := ProposedCall{Tool: "restart_service", Args: map[string]string{"unit": "caddy"}, Calls: 1}
	lowProbability, lowMargin, review := plannedVerdict(), plannedVerdict(), plannedVerdict()
	lowProbability.Probability = .89
	lowMargin.Margin = .49
	review.Status = "needs_review"
	for _, tt := range []struct {
		name    string
		verdict Verdict
		policy  bool
		request bool
		want    Action
	}{
		{"policy veto", plannedVerdict(), false, true, ActionConfirm},
		{"request veto", plannedVerdict(), true, false, ActionConfirm},
		{"probability", lowProbability, true, true, ActionConfirm},
		{"margin", lowMargin, true, true, ActionConfirm},
		{"status", review, true, true, ActionConfirm},
		{"authorized", plannedVerdict(), true, true, ActionExecuteTool},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := New(Config{
				Catalog: testCatalog(), ToolCaller: StaticToolCaller{OK: true, Call: call},
				Policy: Policy{MinProbability: .9, MinMargin: .5, AllowWrite: tt.policy},
			})
			got, err := r.Bind(context.Background(), "restart caddy", call.Tool, tt.verdict, tt.request)
			if err != nil || got.Action != tt.want || !reflect.DeepEqual(got.ToolCall, &call) {
				t.Fatalf("Bind = %+v, %v, want %s with proposed call", got, err, tt.want)
			}
		})
	}
}

func TestBoundArgumentTypes(t *testing.T) {
	catalog := Catalog{Tools: []ToolSpec{{Name: "head", ReadOnly: true}}}
	raw := []byte(`{"function_calls":[{"name":"head","arguments":{"lines":3,"option":false,"values":[12345678901234567890]}}]}`)
	call, ok, err := ParseToolCall(raw, catalog)
	if err != nil || !ok {
		t.Fatalf("parse: %v", err)
	}
	r := New(Config{Catalog: catalog, ToolCaller: StaticToolCaller{OK: true, Call: call}})
	got, err := r.Bind(context.Background(), "first three lines", "head", plannedVerdict(), false)
	if err != nil || got.Action != ActionExecuteTool {
		t.Fatalf("bind: %+v %v", got, err)
	}
	args, err := json.Marshal(got.ToolCall.Arguments())
	if err != nil || string(args) != `{"lines":3,"option":false,"values":[12345678901234567890]}` || got.ToolCall.Args["lines"] != "3" {
		t.Fatalf("execution JSON %s, legacy args %v", args, got.ToolCall.Args)
	}
}
