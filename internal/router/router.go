package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"pancakes-harness/internal/tooling"
)

// Config configures a standalone Router unit.
type Config struct {
	Catalog       Catalog
	ToolCaller    ToolCaller
	DecisionModel DecisionModel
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
	policy        Policy
	toolGate      *tooling.Gate
}

// New constructs a Router with normalized policy defaults.
func New(cfg Config) *Router {
	return &Router{
		catalog:       cfg.Catalog,
		toolCaller:    cfg.ToolCaller,
		decisionModel: cfg.DecisionModel,
		policy:        cfg.Policy.normalized(),
		toolGate:      cfg.ToolGate,
	}
}

// Status returns a diagnostic snapshot of the router's configuration.
func (r *Router) Status() Status {
	if r == nil {
		return Status{Enabled: false}
	}
	return Status{
		Enabled:       true,
		ToolCaller:    callerName(r.toolCaller),
		DecisionModel: decisionName(r.decisionModel),
		ToolCount:     len(r.catalog.Tools),
		WritableTools: r.catalog.WritableCount(),
		Policy:        r.policy,
	}
}

// Route evaluates one request through the tool-call model (when enabled and
// configured) and the decision model, returning a deterministic RouteDecision
// without invoking any chat/generation inference model.
func (r *Router) Route(ctx context.Context, input RouteInput) (RouteDecision, error) {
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
			out.Checks = append(out.Checks, Check{Rule: "catalog_validation", OK: true, Detail: call.Tool})
			if call.Calls > 1 {
				out.Checks = append(out.Checks, Check{Rule: "single_call", OK: false, Detail: fmt.Sprintf("%d calls proposed", call.Calls)})
				out.Action = ActionEscalate
				out.Lane = LaneEscalate
				out.Reason = fmt.Sprintf("request decomposed into %d calls; a tool caller is not a planner", call.Calls)
				return finalize(out), nil
			}
			out.Checks = append(out.Checks, Check{Rule: "single_call", OK: true})

			if r.toolGate != nil {
				argsAny := make(map[string]any, len(call.Args))
				for k, v := range call.Args {
					argsAny[k] = v
				}
				gateDecision := r.toolGate.Check(question, tooling.Call{Name: call.Tool, Args: argsAny})
				if gateDecision.Verdict == tooling.Abstain {
					out.Checks = append(out.Checks, Check{Rule: "tooling_gate", OK: false, Detail: gateDecision.Reason})
					out.Reason = "tooling gate abstained: " + gateDecision.Reason
				} else {
					out.Checks = append(out.Checks, Check{Rule: "tooling_gate", OK: true})
					c := call
					proposed = &c
				}
			} else {
				c := call
				proposed = &c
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
		c := call
		out.ToolCall = &c
		out.Reason = fmt.Sprintf("lane %s at p=%.2f m=%.2f is below gate; decision is a proposal, not an authorization", lane, verdict.Probability, verdict.Margin)
		return finalize(out), nil
	}
	out.Checks = append(out.Checks, Check{Rule: "confidence_gate", OK: true})

	switch lane {
	case LaneRunTool:
		spec, ok := r.catalog.ByName(call.Tool)
		if !ok {
			out.Checks = append(out.Checks, Check{Rule: "catalog_lookup", OK: false, Detail: call.Tool})
			out.Action = ActionDecline
			out.Reason = fmt.Sprintf("%s: %s", ErrUnknownTool, call.Tool)
			return finalize(out), nil
		}
		if !spec.ReadOnly && !allowWrite {
			out.Checks = append(out.Checks, Check{Rule: "write_safety", OK: false, Detail: spec.Name + " is not read-only"})
			out.Action = ActionConfirm
			c := call
			out.ToolCall = &c
			out.Reason = "tool is not read-only; explicit allow_write is required"
			return finalize(out), nil
		}
		out.Checks = append(out.Checks, Check{Rule: "write_safety", OK: true})
		c := call
		out.ToolCall = &c
		out.Action = ActionExecuteTool
		return finalize(out), nil
	case LaneAnswerDirectly:
		out.Action = ActionDirectInference
		return finalize(out), nil
	case LaneEscalate:
		out.Action = ActionEscalate
		out.Reason = "decision model requested escalation to a reasoning model"
		return finalize(out), nil
	default:
		out.Checks = append(out.Checks, Check{Rule: "lane_known", OK: false, Detail: verdict.Pick})
		out.Action = ActionConfirm
		c := call
		out.ToolCall = &c
		out.Reason = "decision model named an unsupported lane: " + verdict.Pick
		return finalize(out), nil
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
