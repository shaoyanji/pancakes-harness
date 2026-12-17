// Package router implements an inference-independent routing unit for
// pancakes-harness. It separates two narrow model roles — a tool-call model
// (ToolCaller) and a decision model (DecisionModel) — behind deterministic
// validation, confidence, and write-safety gates. It never depends on or
// invokes the main chat/generation inference adapter.
package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// noRedirectClient returns a shallow copy of base (or a new client) that never
// follows HTTP redirects, preventing 307/308 redirects from resending payloads
// with longer request lines that could bypass the 14,336-byte envelope budget.
func noRedirectClient(base *http.Client, timeout time.Duration) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	} else {
		c.Timeout = timeout
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

// MaxEnvelopeBytes mirrors the harness's non-negotiable 14,336-byte outbound
// wire budget for any remote HTTP router call.
const MaxEnvelopeBytes = 14336

const (
	DefaultMinProbability = 0.8
	DefaultMinMargin      = 0.15
)

// Action is the terminal routing outcome emitted by Router.Route.
type Action string

const (
	ActionExecuteTool     Action = "execute_tool"
	ActionDirectInference Action = "direct_inference"
	ActionConfirm         Action = "confirm"
	ActionEscalate        Action = "escalate"
	ActionDecline         Action = "decline"
)

// Lane labels evaluated by the DecisionModel.
const (
	LaneRunTool        = "run_tool"
	LaneAnswerDirectly = "answer_directly"
	LaneEscalate       = "escalate"

	DefaultLaneInstructions = "Pick the lane that answers the question with the least invented content. " +
		"run_tool is correct when the named tool's output answers it; " +
		"answer_directly when no lookup is needed; " +
		"escalate when the request needs a reasoning model, a plan, or more than one lookup."
)

var (
	ErrNoToolCaller    = errors.New("no tool-call model configured")
	ErrNoDecisionModel = errors.New("no decision model configured")
	ErrUnknownTool     = errors.New("tool-call model named a tool not in the catalog")
	ErrMissingArg      = errors.New("tool call is missing a required argument")
	ErrUngrounded      = errors.New("tool-call model flagged an argument as ungrounded")
	ErrBudgetExceeded  = errors.New("router request exceeds 14336-byte envelope budget")
)

// ToolSpec declares one tool visible to the router's tool-call model.
// Only Name, Description, and Parameters are exposed to the caller; execution
// details live outside the router.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	ReadOnly    bool            `json:"read_only"`
}

// Catalog is the ordered set of tools available for routing.
type Catalog struct {
	Tools []ToolSpec `json:"tools"`
}

// LoadCatalog reads a tool catalog from JSON (either a bare array or an object
// with a "tools" field).
func LoadCatalog(path string) (Catalog, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Catalog{}, fmt.Errorf("read tool catalog: %w", err)
	}
	return ParseCatalog(raw)
}

// ParseCatalog parses a JSON tool catalog.
func ParseCatalog(raw []byte) (Catalog, error) {
	var direct []ToolSpec
	if err := json.Unmarshal(raw, &direct); err != nil {
		var wrapper struct {
			Tools []ToolSpec `json:"tools"`
		}
		if err := json.Unmarshal(raw, &wrapper); err != nil {
			return Catalog{}, fmt.Errorf("parse tool catalog: %w", err)
		}
		direct = wrapper.Tools
	}
	c := Catalog{Tools: direct}
	if err := c.Validate(); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

// Validate checks that every declared tool has a unique non-empty name.
func (c Catalog) Validate() error {
	seen := make(map[string]bool, len(c.Tools))
	for i, t := range c.Tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return fmt.Errorf("tool %d has empty name", i)
		}
		if seen[name] {
			return fmt.Errorf("duplicate tool %q", name)
		}
		seen[name] = true
	}
	return nil
}

// ByName returns the named ToolSpec if present.
func (c Catalog) ByName(name string) (ToolSpec, bool) {
	for _, t := range c.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return ToolSpec{}, false
}

// WritableCount returns the number of tools that are not read-only.
func (c Catalog) WritableCount() int {
	n := 0
	for _, t := range c.Tools {
		if !t.ReadOnly {
			n++
		}
	}
	return n
}

func requiredArgs(t ToolSpec) []string {
	if len(t.Parameters) == 0 {
		return nil
	}
	var p struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(t.Parameters, &p); err != nil {
		return nil
	}
	return p.Required
}

// ProposedCall is one validated tool-call proposal emitted by a ToolCaller.
// Calls records how many function calls the model proposed (>1 escalates).
type ProposedCall struct {
	Tool       string            `json:"tool"`
	Args       map[string]string `json:"args,omitempty"`
	Confidence float64           `json:"confidence"`
	Calls      int               `json:"calls"`
	arguments  map[string]any
}

// Arguments preserves JSON types for execution while Args remains the string
// projection used by Vox and the route API.
func (c ProposedCall) Arguments() map[string]any {
	if c.arguments != nil {
		return c.arguments
	}
	args := make(map[string]any, len(c.Args))
	for k, v := range c.Args {
		args[k] = v
	}
	return args
}

// Choice is one labeled option evaluated by a DecisionModel.
type Choice struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// DecisionRequest is the bounded input to a DecisionModel.
type DecisionRequest struct {
	State        string   `json:"state,omitempty"`
	Question     string   `json:"question"`
	Instructions string   `json:"instructions"`
	Choices      []Choice `json:"choices"`
}

// ToPayload converts the request into the Jev-compatible wire JSON object.
func (r DecisionRequest) ToPayload() map[string]any {
	criteria := make(map[string]string, len(r.Choices))
	for _, c := range r.Choices {
		criteria[c.Label] = c.Text
	}
	state := map[string]any{"question": r.Question}
	if r.State != "" {
		state["context"] = r.State
	}
	return map[string]any{
		"state": state,
		"questions": map[string]any{
			"lane": map[string]any{
				"type":         "choice",
				"instructions": r.Instructions,
				"criteria":     criteria,
			},
		},
	}
}

// Verdict is the calibrated output of a DecisionModel. It is a signal, never
// an authorization on its own.
type Verdict struct {
	Status      string  `json:"status"`
	Pick        string  `json:"pick"`
	Probability float64 `json:"probability"`
	Margin      float64 `json:"margin"`
	Model       string  `json:"model,omitempty"`
}

// Selected reports whether the decision model reached a confident selection.
func (v Verdict) Selected() bool { return v.Status == "selected" }

// Check records one deterministic gate or validation step evaluated during routing.
type Check struct {
	Rule   string `json:"rule"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Policy governs deterministic confidence and write-safety gates.
type Policy struct {
	MinProbability float64 `json:"min_probability"`
	MinMargin      float64 `json:"min_margin"`
	AllowWrite     bool    `json:"allow_write"`
}

func (p Policy) normalized() Policy {
	if p.MinProbability <= 0 {
		p.MinProbability = DefaultMinProbability
	}
	if p.MinMargin <= 0 {
		p.MinMargin = DefaultMinMargin
	}
	return p
}

// RouteInput is the inference-independent input to Router.Route.
type RouteInput struct {
	Question   string `json:"question"`
	State      string `json:"state,omitempty"`
	AllowWrite *bool  `json:"allow_write,omitempty"`
	AllowTools *bool  `json:"allow_tools,omitempty"`
}

// RouteDecision is the auditable, deterministic output of Router.Route.
type RouteDecision struct {
	Action              Action        `json:"action"`
	Lane                string        `json:"lane,omitempty"`
	ToolCall            *ProposedCall `json:"tool_call,omitempty"`
	Verdict             Verdict       `json:"verdict"`
	Reason              string        `json:"reason,omitempty"`
	ToolCaller          string        `json:"tool_caller,omitempty"`
	DecisionModel       string        `json:"decision_model,omitempty"`
	Checks              []Check       `json:"checks,omitempty"`
	ToolCallerLatencyMS int64         `json:"tool_caller_latency_ms"`
	DecisionLatencyMS   int64         `json:"decision_latency_ms"`
	TotalLatencyMS      int64         `json:"total_latency_ms"`
}

// Status reports the router's configured models and catalog for diagnostics.
type Status struct {
	Enabled       bool   `json:"enabled"`
	ToolCaller    string `json:"tool_caller,omitempty"`
	DecisionModel string `json:"decision_model,omitempty"`
	ToolCount     int    `json:"tool_count"`
	WritableTools int    `json:"writable_tools"`
	Policy        Policy `json:"policy"`
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

type lineBuffer struct {
	b []byte
}

func (l *lineBuffer) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > 4096 {
		l.b = l.b[len(l.b)-4096:]
	}
	return len(p), nil
}

func (l *lineBuffer) String() string { return string(l.b) }
