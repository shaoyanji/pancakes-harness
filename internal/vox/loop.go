package vox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"pancakes-harness/internal/router"
)

// Result kinds. They are the CLI's exit codes too, so a script never parses
// prose to learn what happened.
const (
	KindAnswered = "answered"
	KindActed    = "acted"
	KindConfirm  = "confirm"
	KindEscalate = "escalate"
	KindDeclined = "declined"
)

// Lane labels the decision model chooses between.
const (
	LaneRunTool      = router.LaneRunTool
	LaneAnswer       = router.LaneAnswerDirectly
	LaneEscalate     = router.LaneEscalate
	laneInstructions = router.DefaultLaneInstructions
	defaultMinProb   = router.DefaultMinProbability
	defaultMinMargin = router.DefaultMinMargin
)

// Engine is the explainer harness: a surface, a caller, a router and a voice.
// Routing (tool-call validation, decision model evaluation, confidence and
// write-safety gates) is delegated to internal/router, independent of Voice.
type Engine struct {
	Manifest   Manifest
	Caller     Caller
	Decision   Decision
	Voice      Voice
	AllowWrite bool
	MinProb    float64
	MinMargin  float64
}

// Result is the one object the CLI prints, human or JSON.
type Result struct {
	Kind        string            `json:"decision"`
	Lane        string            `json:"lane,omitempty"`
	Tool        string            `json:"tool,omitempty"`
	Args        map[string]string `json:"args,omitempty"`
	Output      string            `json:"output,omitempty"`
	Explanation string            `json:"explanation,omitempty"`
	Reason      string            `json:"reason,omitempty"`
	Confidence  float64           `json:"confidence"`
	Probability float64           `json:"probability"`
	Margin      float64           `json:"margin"`
	Caller      string            `json:"caller"`
	Decision    string            `json:"decision_model"`
	Voice       string            `json:"voice"`
}

// Ask is one turn: route via internal/router, then run tool or explain via Voice.
// A refusal is a Result with a reason, because "nothing happened, and here is why"
// is an answer.
var errNoVoiceWithoutTool = errors.New("no voice configured for no-tool request")

func (e Engine) Ask(ctx context.Context, question string) (Result, error) {
	res := Result{
		Confidence: 0,
		Caller:     nameOf(e.Caller),
		Decision:   nameOf(e.Decision),
		Voice:      nameOf(e.Voice),
	}

	r := e.buildRouter()
	dec, err := r.Route(ctx, router.RouteInput{
		Question:   question,
		State:      question,
		AllowWrite: &e.AllowWrite,
	})
	if err != nil {
		if errors.Is(err, errNoVoiceWithoutTool) {
			res.Kind = KindDeclined
			res.Reason = "no tool call proposed and voice is disabled"
			return res, nil
		}
		return res, err
	}

	res.Lane = dec.Lane
	res.Probability = dec.Verdict.Probability
	res.Margin = dec.Verdict.Margin
	if dec.ToolCall != nil {
		res.Confidence = dec.ToolCall.Confidence
	}
	if dec.Reason != "" {
		res.Reason = dec.Reason
	}
	for _, chk := range dec.Checks {
		if chk.Rule == "tool_caller" && !chk.OK {
			res.Reason = "no tool caller on this host: answered from the chat lane alone"
			break
		}
	}

	switch dec.Action {
	case router.ActionDecline:
		res.Kind = KindDeclined
		return res, nil
	case router.ActionEscalate:
		res.Kind = KindEscalate
		return res, nil
	case router.ActionConfirm:
		res.Kind = KindConfirm
		if dec.ToolCall != nil {
			res.Tool = dec.ToolCall.Tool
			res.Args = dec.ToolCall.Args
		}
		return res, nil
	case router.ActionExecuteTool:
		if dec.ToolCall == nil {
			res.Kind = KindDeclined
			res.Reason = "router selected execute_tool with no tool call"
			return res, nil
		}
		return e.runTool(ctx, question, Call{
			Tool:       dec.ToolCall.Tool,
			Args:       dec.ToolCall.Args,
			Confidence: dec.ToolCall.Confidence,
			Calls:      dec.ToolCall.Calls,
		}, res)
	case router.ActionDirectInference:
		return e.speak(ctx, question, res)
	default:
		res.Kind = KindConfirm
		res.Reason = "unsupported router action: " + string(dec.Action)
		return res, nil
	}
}

func (e Engine) buildRouter() *router.Router {
	specs := make([]router.ToolSpec, 0, len(e.Manifest.Tools))
	for _, t := range e.Manifest.Tools {
		specs = append(specs, router.ToolSpec{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.Parameters,
			ReadOnly:    t.ReadOnly,
		})
	}
	var tc router.ToolCaller
	if e.Caller != nil {
		tc = voxCallerAdapter{caller: e.Caller, manifest: e.Manifest}
	}
	var dm router.DecisionModel
	if e.Decision != nil {
		dm = voxDecisionAdapter{decision: e.Decision, voiceEnabled: e.Voice != nil}
	}
	return router.New(router.Config{
		Catalog:       router.Catalog{Tools: specs},
		ToolCaller:    tc,
		DecisionModel: dm,
		Policy: router.Policy{
			MinProbability: e.MinProb,
			MinMargin:      e.MinMargin,
			AllowWrite:     e.AllowWrite,
		},
	})
}

type voxCallerAdapter struct {
	caller   Caller
	manifest Manifest
}

func (a voxCallerAdapter) Name() string { return a.caller.Name() }

func (a voxCallerAdapter) Propose(ctx context.Context, prompt string, _ router.Catalog) (router.ProposedCall, bool, error) {
	call, ok, err := a.caller.Call(ctx, prompt, a.manifest)
	if err != nil {
		switch {
		case errors.Is(err, ErrUngrounded):
			return router.ProposedCall{}, false, fmt.Errorf("%w: %s", router.ErrUngrounded, err.Error())
		case errors.Is(err, ErrUnknownTool):
			return router.ProposedCall{}, false, fmt.Errorf("%w: %s", router.ErrUnknownTool, err.Error())
		case errors.Is(err, ErrMissingArg):
			return router.ProposedCall{}, false, fmt.Errorf("%w: %s", router.ErrMissingArg, err.Error())
		case errors.Is(err, ErrNoCaller):
			return router.ProposedCall{}, false, router.ErrNoToolCaller
		default:
			return router.ProposedCall{}, false, err
		}
	}
	if !ok {
		return router.ProposedCall{}, false, nil
	}
	return router.ProposedCall{
		Tool:       call.Tool,
		Args:       call.Args,
		Confidence: call.Confidence,
		Calls:      call.Calls,
	}, true, nil
}

type voxDecisionAdapter struct {
	decision     Decision
	voiceEnabled bool
}

func (a voxDecisionAdapter) Name() string { return a.decision.Name() }

func (a voxDecisionAdapter) Decide(ctx context.Context, req router.DecisionRequest) (router.Verdict, error) {
	if !a.voiceEnabled {
		hasToolLane := false
		for _, c := range req.Choices {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.Text)), router.LaneRunTool) {
				hasToolLane = true
				break
			}
		}
		if !hasToolLane {
			return router.Verdict{}, errNoVoiceWithoutTool
		}
	}
	choices := make([]Choice, 0, len(req.Choices))
	for _, c := range req.Choices {
		choices = append(choices, Choice{Label: c.Label, Text: c.Text})
	}
	v, err := a.decision.Choose(ctx, LaneRequest{
		State:        req.State,
		Question:     req.Question,
		Instructions: req.Instructions,
		Choices:      choices,
	})
	if err != nil {
		return router.Verdict{}, err
	}
	return router.Verdict{
		Status:      v.Status,
		Pick:        v.Pick,
		Probability: v.Probability,
		Margin:      v.Margin,
		Model:       a.decision.Name(),
	}, nil
}

func (e Engine) runTool(ctx context.Context, question string, call Call, res Result) (Result, error) {
	tool, ok := e.Manifest.byName(call.Tool)
	if !ok {
		return res, fmt.Errorf("%w: %s", ErrUnknownTool, call.Tool)
	}
	if !tool.ReadOnly && !e.AllowWrite {
		res.Kind = KindConfirm
		res.Tool, res.Args = call.Tool, call.Args
		res.Reason = "this tool is not read-only; re-run with --allow-write to execute it"
		return res, nil
	}
	out, err := tool.Execute(ctx, call.Args, e.AllowWrite)
	if err != nil {
		return res, err
	}
	res.Kind = KindActed
	res.Tool, res.Args, res.Output = call.Tool, call.Args, out
	if e.Voice == nil {
		return res, nil
	}
	said, err := e.Voice.Say(ctx, ExplainPrompt(question, call.Tool, call.Args, out))
	if err != nil {
		// The tool answer is the answer; a dead voice costs prose, never the
		// result. The reason is reported instead of swallowed.
		res.Reason = err.Error()
		return res, nil
	}
	res.Explanation = said
	return res, nil
}

func (e Engine) speak(ctx context.Context, question string, res Result) (Result, error) {
	if e.Voice == nil {
		res.Kind = KindDeclined
		res.Reason = "the lane asked for a direct answer and no chat lane is configured"
		return res, nil
	}
	said, err := e.Voice.Say(ctx, question)
	if err != nil {
		res.Kind = KindDeclined
		res.Reason = err.Error()
		return res, nil
	}
	res.Kind = KindAnswered
	res.Explanation = said
	return res, nil
}

// resolveLane maps a decision's pick back to a lane name. Kept for package tests.
func resolveLane(pick string, choices []Choice) string {
	for _, c := range choices {
		if c.Label == pick {
			lane, _, _ := strings.Cut(c.Text, ":")
			return strings.TrimSpace(lane)
		}
	}
	return strings.TrimSpace(pick)
}

func nameOf(v any) string {
	switch typed := v.(type) {
	case Caller:
		if typed == nil {
			return ""
		}
		return typed.Name()
	case Decision:
		if typed == nil {
			return ""
		}
		return typed.Name()
	case Voice:
		if typed == nil {
			return ""
		}
		return typed.Name()
	default:
		return ""
	}
}
