package router

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// singleRead only runs at turn entry. A caller sees one selected schema and
// never has to decide whether a task needs multiple steps.
func (r *Router) singleRead(ctx context.Context, in PlanInput) (Step, bool, error) {
	start := time.Now()
	question := strings.TrimPrefix(in.Question, "task: ")
	command, explicit := strings.CutPrefix(question, "/tool ")
	if question == "/tool" {
		command, explicit = "", true
	}
	if !explicit && (r.decisionModel == nil || in.State != "" || r.toolCaller == nil) {
		return Step{}, false, nil
	}
	allowed := func(spec ToolSpec) bool {
		return spec.ReadOnly && (in.AllowTools == nil || *in.AllowTools) &&
			(in.HasTool == nil || in.HasTool(spec.Name))
	}
	verdict := Verdict{Model: "local", Status: "selected", Pick: LaneRunTool, Probability: 1, Margin: 1}
	var tool, task string
	if explicit {
		tool, task, _ = strings.Cut(command, " ")
		spec, ok := r.catalog.ByName(tool)
		if !ok || !allowed(spec) || strings.TrimSpace(task) == "" || len(task) > 1024 {
			return Step{Decision: RouteDecision{Action: ActionDecline, DecisionModel: "local",
				Reason: "expected /tool <available read-only tool> <task up to 1024 bytes>"}}, true, nil
		}
	} else {
		if len(in.Question) > 1024 {
			return Step{}, false, nil
		}
		choices := []Choice{{Label: "c0", Text: "Reasoning, synthesis, multiple steps or uncertain"}}
		tools := make(map[string]string)
		for _, spec := range r.catalog.Tools {
			if allowed(spec) {
				label := "c" + strconv.Itoa(len(choices))
				choices = append(choices, Choice{Label: label, Text: spec.Name + ": " + spec.Description})
				tools[label] = spec.Name
			}
		}
		if len(tools) == 0 {
			return Step{}, false, nil
		}
		v, err := r.decisionModel.Decide(ctx, DecisionRequest{
			Question: in.Question, Choices: choices,
			Instructions: "Pick a read only if its raw result fully answers the request and all inputs are given. Otherwise pick c0.",
		})
		if err != nil {
			// An unavailable classifier only disables the shortcut. Preserve
			// cancellation of the enclosing turn, including its deadline.
			return Step{}, false, ctx.Err()
		}
		tool = tools[v.Pick]
		if tool == "" || !r.confident(v) || v.Probability > 1 || v.Margin > v.Probability {
			return Step{}, false, nil
		}
		verdict, task = v, in.Question
		verdict.Model = r.decisionModel.Name()
	}
	elapsed := time.Since(start)
	decision, err := r.Bind(ctx, task, tool, verdict, false)
	decision.DecisionLatencyMS = elapsed.Milliseconds()
	decision.TotalLatencyMS = time.Since(start).Milliseconds()
	return Step{Decision: decision, ReturnSummary: true}, true, err
}
