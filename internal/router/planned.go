package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Bind asks the configured caller to fill one planned tool's arguments. The
// planner already chose the step, so its verdict supplies the confidence signal
// without another lane decision. Only the runtime can execute the returned call.
func (r *Router) Bind(ctx context.Context, question, tool string, verdict Verdict, allowWrite bool) (out RouteDecision, err error) {
	started := time.Now()
	defer func() { out.TotalLatencyMS = time.Since(started).Milliseconds() }()
	out = RouteDecision{
		Action:        ActionDecline,
		Lane:          LaneRunTool,
		Verdict:       verdict,
		DecisionModel: verdict.Model,
		ToolCaller:    callerName(r.toolCaller),
	}
	decline := func(rule, reason string) (RouteDecision, error) {
		out.Checks = append(out.Checks, Check{Rule: rule, OK: false, Detail: reason})
		out.Reason = reason
		return out, nil
	}

	question = strings.TrimSpace(question)
	if question == "" {
		return decline("question", "router input question is required")
	}
	if err := r.catalog.Validate(); err != nil {
		return decline("catalog_validation", err.Error())
	}
	spec, ok := r.catalog.ByName(tool)
	if !ok {
		return decline("catalog_lookup", fmt.Sprintf("%s: %s", ErrUnknownTool, tool))
	}
	if r.toolCaller == nil {
		return decline("tool_caller", ErrNoToolCaller.Error())
	}

	callStarted := time.Now()
	call, ok, err := r.toolCaller.Propose(ctx, question, Catalog{Tools: []ToolSpec{spec}})
	out.ToolCallerLatencyMS = time.Since(callStarted).Milliseconds()
	if err != nil {
		switch {
		case errors.Is(err, ErrUnknownTool), errors.Is(err, ErrMissingArg):
			return decline("catalog_validation", err.Error())
		case errors.Is(err, ErrUngrounded):
			return decline("grounding", err.Error())
		case errors.Is(err, ErrNoToolCaller):
			return decline("tool_caller", err.Error())
		default:
			return out, err
		}
	}
	if !ok {
		return decline("tool_caller", "no tool proposed")
	}

	// In-process callers can bypass ParseToolCall. Enforce the selected
	// schema even when the caller returns a proposal directly.
	if call.Tool != spec.Name {
		return decline("catalog_validation", fmt.Sprintf("planned %q, caller proposed %q", spec.Name, call.Tool))
	}
	for _, arg := range requiredArgs(spec) {
		// Literal arguments such as grep patterns can consist entirely of whitespace.
		if call.Args[arg] == "" {
			return decline("catalog_validation", fmt.Sprintf("%s: %s.%s", ErrMissingArg, spec.Name, arg))
		}
	}
	if r.admitCall(question, call, &out) {
		r.applyCallGates(call, r.policy.AllowWrite && allowWrite, &out)
	}
	return out, nil
}
