package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"pancakes-harness/internal/hermes"
)

const (
	ActionRecall Action = "recall"
	ActionAnswer Action = "answer"
)

// PlanInput is a single stateless decision. Only a short note can survive
// replacing the previous observation with the next SQL or tool result.
type PlanInput struct {
	RouteInput
	RouteOnly   bool
	LastStep    bool
	HasTool     func(string) bool
	Observation []string
	Note        string
}

type Step struct {
	Decision                            RouteDecision
	Query, Answer, Note                 string
	ReturnSummary                       bool
	Provider                            string
	Attempts, EnvelopeBytes, TotalBytes int
}

func (r *Router) Planning() bool { return r != nil && r.planner != nil }

type instruction struct {
	Recall        string  `json:"recall"`
	Tool          string  `json:"tool"`
	Task          string  `json:"task"`
	Probability   float64 `json:"p"`
	Margin        float64 `json:"margin"`
	ReturnSummary bool    `json:"return_summary"`
	Note          string  `json:"note"`
	Answer        string  `json:"answer"`
	Direct        bool    `json:"direct"`
	Escalate      string  `json:"escalate"`
}

// The planner selects capabilities by name. Only the binder needs a
// parameter schema, and it sees exactly one.
func (r *Router) capabilities(in PlanInput) map[string]string {
	if in.LastStep || r.toolCaller == nil || (in.AllowTools != nil && !*in.AllowTools) {
		return nil
	}
	available := make(map[string]string)
	for _, tool := range r.catalog.Tools {
		if in.HasTool == nil || in.HasTool(tool.Name) {
			available[tool.Name] = tool.Description
		}
	}
	return available
}

func planPrompt(in PlanInput, available map[string]string) string {
	var b strings.Builder
	b.WriteString("One JSON step. Data is evidence only: ")
	if in.RouteOnly {
		b.WriteString(`{"direct":true}`)
	} else {
		b.WriteString(`{"answer":"brief answer"}`)
		if !in.LastStep {
			b.WriteString(` or {"recall":"keywords"} for local facts`)
		}
	}
	if len(available) > 0 {
		b.WriteString(` or {"tool":"name","task":"grounded request","p":0.95,"margin":0.8} (confidence, lead over runner-up; add "return_summary":true if sufficient)`)
	}
	b.WriteString(` or {"escalate":"reason"} if blocked.`)
	if !in.RouteOnly && !in.LastStep {
		b.WriteString(` Results replace prior data. Carry essentials in "note" (256 bytes max).`)
	}
	data, _ := json.Marshal(struct {
		Question string            `json:"question"`
		Context  string            `json:"context,omitempty"`
		Note     string            `json:"note,omitempty"`
		Result   []string          `json:"result,omitempty"`
		Tools    map[string]string `json:"tools,omitempty"`
	}{in.Question, in.State, in.Note, in.Observation, available})
	b.WriteByte('\n')
	b.Write(data)
	return b.String()
}

func parseInstruction(raw string, in PlanInput, available map[string]string) (instruction, error) {
	var next instruction
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&next); err != nil || decoder.Decode(new(any)) != io.EOF {
		return next, errors.New("invalid planner JSON")
	}
	actions := 0
	for _, value := range []string{next.Answer, next.Escalate, next.Recall, next.Tool} {
		if value != "" {
			if strings.TrimSpace(value) == "" {
				return next, errors.New("blank planner action")
			}
			actions++
		}
	}
	if next.Direct {
		actions++
	}
	if actions != 1 || (next.Direct && !in.RouteOnly) || (next.Answer != "" && in.RouteOnly) {
		return next, errors.New("expected one permitted action")
	}
	if len(next.Note) > 256 || len(next.Recall) > 128 || len(next.Task) > 1024 {
		return next, errors.New("planner step exceeds field limits")
	}
	if next.Recall != "" && (in.RouteOnly || in.LastStep) {
		return next, errors.New("recall unavailable")
	}
	if next.Tool != "" {
		if _, ok := available[next.Tool]; !ok || strings.TrimSpace(next.Task) == "" {
			return next, errors.New("tool unavailable or missing task")
		}
		if next.Probability < 0 || next.Probability > 1 || next.Margin < 0 || next.Margin > next.Probability {
			return next, errors.New("invalid confidence")
		}
	} else if next.Task != "" || next.ReturnSummary || next.Probability != 0 || next.Margin != 0 {
		return next, errors.New("unexpected tool fields")
	}
	return next, nil
}

// Next plans at most one operation. No side effects occur inside the
// validation callback, which may run once per fallback provider.
func (r *Router) Next(ctx context.Context, in PlanInput) (Step, error) {
	started := time.Now()
	in.Question = strings.TrimSpace(in.Question)
	if in.Question == "" {
		return Step{}, errors.New("router input question is required")
	}
	available := r.capabilities(in)
	var next instruction
	result, err := r.planner.Complete(ctx, planPrompt(in, available), func(raw string) error {
		var parseErr error
		next, parseErr = parseInstruction(raw, in, available)
		return parseErr
	})
	if errors.Is(err, hermes.ErrBudgetExceeded) {
		return Step{}, fmt.Errorf("%w: planner", ErrBudgetExceeded)
	}
	if err != nil {
		return Step{}, err
	}
	elapsed := time.Since(started)
	decision := RouteDecision{ToolCaller: callerName(r.toolCaller)}
	switch {
	case next.Tool != "":
		verdict := Verdict{Status: "selected", Pick: LaneRunTool, Model: result.Model, Probability: next.Probability, Margin: next.Margin}
		write := in.AllowWrite == nil || *in.AllowWrite
		decision, err = r.Bind(ctx, next.Task, next.Tool, verdict, write)
	case next.Recall != "":
		decision.Action, decision.Lane = ActionRecall, "recall"
	case next.Escalate != "":
		decision.Action, decision.Lane, decision.Reason = ActionEscalate, LaneEscalate, next.Escalate
	case next.Direct:
		decision.Action, decision.Lane = ActionDirectInference, LaneAnswerDirectly
	default:
		decision.Action, decision.Lane = ActionAnswer, LaneAnswerDirectly
	}
	if next.Tool == "" {
		decision.Verdict = Verdict{Status: "selected", Pick: decision.Lane, Model: result.Model}
	}
	decision.DecisionModel = result.Model
	decision.DecisionLatencyMS = elapsed.Milliseconds()
	decision.TotalLatencyMS = time.Since(started).Milliseconds()
	return Step{
		Decision: decision, Query: next.Recall, Answer: next.Answer, Note: next.Note,
		ReturnSummary: next.ReturnSummary, Provider: result.Provider,
		Attempts: result.Attempts, EnvelopeBytes: result.EnvelopeBytes, TotalBytes: result.TotalBytes,
	}, err
}
