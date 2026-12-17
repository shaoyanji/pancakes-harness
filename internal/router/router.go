package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"pancakes-harness/internal/hermes"
	"pancakes-harness/internal/tooling"
)

// Config configures a standalone Router unit.
type Config struct {
	Catalog       Catalog
	ToolCaller    ToolCaller
	DecisionModel DecisionModel
	Planner       *hermes.Client
	MaxRequests   int // Hermes provider attempts per turn, including fallback.
	Preferences   Preferences
	Policy        Policy
	// ToolGate optionally adds deterministic filesystem/registry grounding
	// checks on top of catalog validation.
	ToolGate *tooling.Gate
}

// Router orchestrates a ToolCaller and a DecisionModel behind deterministic
// validation, confidence, and write-safety gates — completely independent of
// the main inference adapter.
type Router struct {
	catalog       Catalog
	toolCaller    ToolCaller
	decisionModel DecisionModel
	planner       *hermes.Client
	maxRequests   int
	preferences   Preferences
	policy        Policy
	toolGate      *tooling.Gate
}

// New constructs a Router with normalized policy defaults.
func New(cfg Config) *Router {
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = DefaultMaxRequests
	}
	return &Router{
		catalog:       cfg.Catalog,
		toolCaller:    cfg.ToolCaller,
		decisionModel: cfg.DecisionModel,
		planner:       cfg.Planner,
		maxRequests:   cfg.MaxRequests,
		preferences:   cfg.Preferences,
		policy:        cfg.Policy.normalized(),
		toolGate:      cfg.ToolGate,
	}
}

// ToolNames returns the catalog names in declaration order.
func (r *Router) ToolNames() []string {
	names := make([]string, 0, len(r.catalog.Tools))
	for _, spec := range r.catalog.Tools {
		names = append(names, spec.Name)
	}
	return names
}

// HasTool checks local execution bindings against the loaded catalog.
func (r *Router) HasTool(name string) bool {
	_, ok := r.catalog.ByName(name)
	return ok
}

// Status returns a diagnostic snapshot of the router's configuration.
func (r *Router) Status() Status {
	if r == nil {
		return Status{Enabled: false}
	}
	name := decisionName(r.decisionModel)
	if r.Planning() && r.decisionModel == nil {
		name = "hermes"
	}
	return Status{
		Enabled:       true,
		ToolCaller:    callerName(r.toolCaller),
		DecisionModel: name,
		ToolCount:     len(r.catalog.Tools),
		WritableTools: r.catalog.WritableCount(),
		Policy:        r.policy,
	}
}

// Route evaluates one request through the tool-call model (when enabled and
// configured) and the decision model, returning a deterministic RouteDecision
// without executing a tool or invoking the main inference adapter.
func (r *Router) Route(ctx context.Context, input RouteInput) (RouteDecision, error) {
	if r.Planning() {
		step, err := r.Next(ctx, PlanInput{RouteInput: input, RouteOnly: true})
		return step.Decision, err
	}
	started := time.Now()
	question := strings.TrimSpace(input.Question)
	if question == "" {
		return RouteDecision{}, fmt.Errorf("router input question is required")
	}

	allowTools := true
	if input.AllowTools != nil {
		allowTools = *input.AllowTools
	}
	allowWrite := r.policy.AllowWrite
	if input.AllowWrite != nil {
		allowWrite = *input.AllowWrite
	}

	out := RouteDecision{
		ToolCaller:    callerName(r.toolCaller),
		DecisionModel: decisionName(r.decisionModel),
	}
	finalize := func(d RouteDecision) RouteDecision {
		d.TotalLatencyMS = time.Since(started).Milliseconds()
		return d
	}

	var proposed *ProposedCall
	if !allowTools {
		out.Checks = append(out.Checks, Check{Rule: "allow_tools", OK: true, Detail: "tools disabled by request"})
	} else if r.toolCaller == nil {
		out.Checks = append(out.Checks, Check{Rule: "tool_caller", OK: true, Detail: "no tool caller configured"})
	} else if len(r.catalog.Tools) == 0 {
		out.Checks = append(out.Checks, Check{Rule: "tool_catalog", OK: true, Detail: "empty catalog"})
	} else {
		callStarted := time.Now()
		call, ok, err := r.toolCaller.Propose(ctx, question, r.catalog)
		out.ToolCallerLatencyMS = time.Since(callStarted).Milliseconds()
		if err != nil {
			switch {
			case errors.Is(err, ErrUngrounded):
				// Ungrounded arguments degrade cleanly to non-tool routing
				// instead of executing a guess or killing the turn.
				out.Checks = append(out.Checks, Check{Rule: "grounding", OK: false, Detail: err.Error()})
				out.Reason = err.Error() + "; no tool ran"
			case errors.Is(err, ErrUnknownTool), errors.Is(err, ErrMissingArg):
				out.Checks = append(out.Checks, Check{Rule: "catalog_validation", OK: false, Detail: err.Error()})
				out.Action = ActionDecline
				out.Reason = err.Error()
				return finalize(out), nil
			case errors.Is(err, ErrNoToolCaller):
				out.Checks = append(out.Checks, Check{Rule: "tool_caller", OK: false, Detail: "tool caller unavailable"})
				out.Reason = "no tool caller available; routing without tool call"
			default:
				return finalize(out), err
			}
		} else if ok {
			if r.admitCall(question, call, &out) {
				proposed = &call
			} else if out.Action == ActionEscalate {
				return finalize(out), nil
			}
		} else {
			out.Checks = append(out.Checks, Check{Rule: "tool_caller", OK: true, Detail: "no tool proposed"})
		}
	}

	if proposed == nil {
		return r.routeWithoutCall(ctx, question, input.State, out, finalize)
	}
	return r.routeWithCall(ctx, question, input.State, *proposed, allowWrite, out, finalize)
}

// admitCall checks a catalog-validated proposal before any confidence gates.
func (r *Router) admitCall(question string, call ProposedCall, out *RouteDecision) bool {
	out.Checks = append(out.Checks, Check{Rule: "catalog_validation", OK: true, Detail: call.Tool})
	if call.Calls > 1 {
		out.Checks = append(out.Checks, Check{Rule: "single_call", OK: false, Detail: fmt.Sprintf("%d calls proposed", call.Calls)})
		out.Action = ActionEscalate
		out.Lane = LaneEscalate
		out.Reason = fmt.Sprintf("request decomposed into %d calls; a tool caller is not a planner", call.Calls)
		return false
	}
	out.Checks = append(out.Checks, Check{Rule: "single_call", OK: true})
	if r.toolGate == nil {
		return true
	}
	decision := r.toolGate.Check(question, tooling.Call{Name: call.Tool, Args: call.Arguments()})
	if decision.Verdict == tooling.Abstain {
		out.Checks = append(out.Checks, Check{Rule: "tooling_gate", OK: false, Detail: decision.Reason})
		out.Reason = "tooling gate abstained: " + decision.Reason
		return false
	}
	out.Checks = append(out.Checks, Check{Rule: "tooling_gate", OK: true})
	return true
}

func (r *Router) routeWithCall(
	ctx context.Context,
	question, state string,
	call ProposedCall,
	allowWrite bool,
	out RouteDecision,
	finalize func(RouteDecision) RouteDecision,
) (RouteDecision, error) {
	choices := []Choice{
		{Label: "c0", Text: LaneRunTool + ": run " + call.Tool + " with the arguments the caller proposed"},
		{Label: "c1", Text: LaneAnswerDirectly + ": answer from the prompt alone, with no lookup"},
		{Label: "c2", Text: LaneEscalate + ": hand the request to a reasoning model"},
	}
	verdict, err := r.decide(ctx, question, state, choices, LaneRunTool, &out)
	if err != nil {
		return finalize(out), err
	}
	out.Lane = resolveLane(verdict.Pick, choices)
	out.Verdict = verdict
	r.applyCallGates(call, allowWrite, &out)
	return finalize(out), nil
}

func (r *Router) applyCallGates(call ProposedCall, allowWrite bool, out *RouteDecision) {
	verdict, lane := out.Verdict, out.Lane
	if !r.confident(verdict) {
		out.Checks = append(out.Checks, Check{
			Rule:   "confidence_gate",
			OK:     false,
			Detail: fmt.Sprintf("status=%s p=%.2f m=%.2f", verdict.Status, verdict.Probability, verdict.Margin),
		})
		out.Action = ActionConfirm
		out.ToolCall = &call
		out.Reason = fmt.Sprintf("lane %s at p=%.2f m=%.2f is below gate; decision is a proposal, not an authorization", lane, verdict.Probability, verdict.Margin)
		return
	}
	out.Checks = append(out.Checks, Check{Rule: "confidence_gate", OK: true})

	switch lane {
	case LaneRunTool:
		spec, ok := r.catalog.ByName(call.Tool)
		if !ok {
			out.Checks = append(out.Checks, Check{Rule: "catalog_lookup", OK: false, Detail: call.Tool})
			out.Action = ActionDecline
			out.Reason = fmt.Sprintf("%s: %s", ErrUnknownTool, call.Tool)
			return
		}
		if !spec.ReadOnly && !allowWrite {
			out.Checks = append(out.Checks, Check{Rule: "write_safety", OK: false, Detail: spec.Name + " is not read-only"})
			out.Action = ActionConfirm
			out.ToolCall = &call
			out.Reason = "tool is not read-only; explicit allow_write is required"
			return
		}
		out.Checks = append(out.Checks, Check{Rule: "write_safety", OK: true})
		out.ToolCall = &call
		out.Action = ActionExecuteTool
	case LaneAnswerDirectly:
		out.Action = ActionDirectInference
	case LaneEscalate:
		out.Action = ActionEscalate
		out.Reason = "decision model requested escalation to a reasoning model"
	default:
		out.Checks = append(out.Checks, Check{Rule: "lane_known", OK: false, Detail: verdict.Pick})
		out.Action = ActionConfirm
		out.ToolCall = &call
		out.Reason = "decision model named an unsupported lane: " + verdict.Pick
	}
}

func (r *Router) routeWithoutCall(
	ctx context.Context,
	question, state string,
	out RouteDecision,
	finalize func(RouteDecision) RouteDecision,
) (RouteDecision, error) {
	choices := []Choice{
		{Label: "c0", Text: LaneAnswerDirectly + ": no tool lookup; answer directly via inference"},
		{Label: "c1", Text: LaneEscalate + ": request requires a reasoning model"},
	}
	verdict, err := r.decide(ctx, question, state, choices, LaneAnswerDirectly, &out)
	if err != nil {
		return finalize(out), err
	}
	lane := resolveLane(verdict.Pick, choices)
	out.Lane = lane
	out.Verdict = verdict

	if !r.confident(verdict) {
		out.Checks = append(out.Checks, Check{
			Rule:   "confidence_gate",
			OK:     false,
			Detail: fmt.Sprintf("status=%s p=%.2f m=%.2f", verdict.Status, verdict.Probability, verdict.Margin),
		})
		out.Action = ActionConfirm
		out.Reason = "no tool call, and decision model is below gate"
		return finalize(out), nil
	}
	out.Checks = append(out.Checks, Check{Rule: "confidence_gate", OK: true})
	if lane == LaneEscalate {
		out.Action = ActionEscalate
		out.Reason = "no tool call, and decision model requested escalation"
		return finalize(out), nil
	}
	out.Action = ActionDirectInference
	return finalize(out), nil
}

func (r *Router) decide(
	ctx context.Context,
	question, state string,
	choices []Choice,
	fallbackLane string,
	out *RouteDecision,
) (Verdict, error) {
	if r.decisionModel == nil {
		out.Checks = append(out.Checks, Check{Rule: "decision_model", OK: true, Detail: "fallback:" + fallbackLane})
		return Verdict{
			Status:      "selected",
			Pick:        fallbackLane,
			Probability: 1,
			Margin:      1,
			Model:       "fallback",
		}, nil
	}
	started := time.Now()
	verdict, err := r.decisionModel.Decide(ctx, DecisionRequest{
		State:        state,
		Question:     question,
		Instructions: DefaultLaneInstructions,
		Choices:      choices,
	})
	out.DecisionLatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		return Verdict{}, err
	}
	out.Checks = append(out.Checks, Check{Rule: "decision_model", OK: true, Detail: verdict.Pick})
	return verdict, nil
}

func (r *Router) confident(v Verdict) bool {
	if !v.Selected() {
		return false
	}
	return v.Probability >= r.policy.MinProbability && v.Margin >= r.policy.MinMargin
}

func resolveLane(pick string, choices []Choice) string {
	for _, c := range choices {
		if c.Label == pick {
			lane, _, _ := strings.Cut(c.Text, ":")
			return strings.TrimSpace(lane)
		}
	}
	return strings.TrimSpace(pick)
}

func callerName(c ToolCaller) string {
	if c == nil {
		return ""
	}
	return c.Name()
}

func decisionName(d DecisionModel) string {
	if d == nil {
		return ""
	}
	return d.Name()
}
