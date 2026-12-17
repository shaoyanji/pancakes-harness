package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ToolCaller proposes at most one validated tool call from a prompt and a
// compact tool catalog. It is independent of main inference.
type ToolCaller interface {
	Name() string
	Propose(ctx context.Context, prompt string, catalog Catalog) (ProposedCall, bool, error)
}

// DefaultToolCallerTimeout bounds external tool-call model invocations.
const DefaultToolCallerTimeout = 60 * time.Second

type wireToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type wireToolCallResponse struct {
	FunctionCalls []struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function_calls"`
	Confidence float64 `json:"confidence"`
	Validation struct {
		Ungrounded []string `json:"ungrounded"`
	} `json:"validation"`
}

// ParseToolCall validates raw tool-caller JSON output against the catalog.
// Validation always runs before confidence: unknown tools and missing required
// arguments fail closed, and ungrounded arguments surface ErrUngrounded.
func ParseToolCall(raw []byte, catalog Catalog) (ProposedCall, bool, error) {
	var w wireToolCallResponse
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&w); err != nil {
		return ProposedCall{}, false, fmt.Errorf("parse tool caller output: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return ProposedCall{}, false, fmt.Errorf("parse tool caller output: unexpected trailing data")
	}
	if len(w.Validation.Ungrounded) > 0 {
		return ProposedCall{}, false, fmt.Errorf("%w: %s", ErrUngrounded, strings.Join(w.Validation.Ungrounded, ","))
	}
	if len(w.FunctionCalls) == 0 {
		return ProposedCall{}, false, nil
	}
	fc := w.FunctionCalls[0]
	spec, ok := catalog.ByName(fc.Name)
	if !ok {
		return ProposedCall{}, false, fmt.Errorf("%w: %s", ErrUnknownTool, fc.Name)
	}
	args := make(map[string]string, len(fc.Arguments))
	for k, v := range fc.Arguments {
		switch typed := v.(type) {
		case string:
			args[k] = typed
		case nil:
			args[k] = ""
		default:
			args[k] = fmt.Sprint(typed)
		}
	}
	for _, req := range requiredArgs(spec) {
		if _, ok := args[req]; !ok {
			return ProposedCall{}, false, fmt.Errorf("%w: %s.%s", ErrMissingArg, spec.Name, req)
		}
	}
	return ProposedCall{
		Tool:       spec.Name,
		Args:       args,
		arguments:  fc.Arguments,
		Confidence: w.Confidence,
		Calls:      len(w.FunctionCalls),
	}, true, nil
}

// NeedleToolCaller invokes an on-device needle3 binary with only the tool
// schema (name, description, parameters).
type NeedleToolCaller struct {
	Engine  string
	Weights string
	Timeout time.Duration
	Env     []string
}

func (n NeedleToolCaller) Name() string {
	if n.Engine == "" || n.Weights == "" {
		return "needle3 (missing)"
	}
	return "needle3"
}

func (n NeedleToolCaller) Propose(ctx context.Context, prompt string, catalog Catalog) (ProposedCall, bool, error) {
	if n.Engine == "" || n.Weights == "" {
		return ProposedCall{}, false, ErrNoToolCaller
	}
	spec := make([]wireToolSpec, 0, len(catalog.Tools))
	for _, t := range catalog.Tools {
		spec = append(spec, wireToolSpec{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.Parameters,
		})
	}
	body, err := json.Marshal(spec)
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("encode tool catalog: %w", err)
	}
	dir, err := os.MkdirTemp("", "router-tools-")
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("tool catalog temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "tools.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return ProposedCall{}, false, fmt.Errorf("write tool catalog: %w", err)
	}

	timeout := n.Timeout
	if timeout <= 0 {
		timeout = DefaultToolCallerTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, n.Engine,
		"--model", n.Weights,
		"--tools", path,
		"--prompt", prompt,
	)
	cmd.Env = append(os.Environ(), "NEEDLE_TELEMETRY=0", "DO_NOT_TRACK=1")
	cmd.Env = append(cmd.Env, n.Env...)
	var stderr lineBuffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("needle: %v: %s", err, truncate(stderr.String(), 300))
	}
	return ParseToolCall(out, catalog)
}

// ReplayToolCaller answers from a recorded caller JSON file for deterministic
// testing and cross-architecture parity.
type ReplayToolCaller struct {
	Path string
}

func (ReplayToolCaller) Name() string { return "replay" }

func (r ReplayToolCaller) Propose(_ context.Context, _ string, catalog Catalog) (ProposedCall, bool, error) {
	if strings.TrimSpace(r.Path) == "" {
		return ProposedCall{}, false, ErrNoToolCaller
	}
	raw, err := os.ReadFile(r.Path)
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("read replay fixture: %w", err)
	}
	return ParseToolCall(raw, catalog)
}

// HTTPToolCaller sends a stateless JSON tool-call request to an external
// tool-calling model endpoint under the 14,336-byte wire envelope cap.
type HTTPToolCaller struct {
	Endpoint     string
	APIKey       string
	APIKeyHeader string
	Timeout      time.Duration
	Client       *http.Client
}

func (h HTTPToolCaller) Name() string {
	if strings.TrimSpace(h.Endpoint) == "" {
		return "http-caller (unconfigured)"
	}
	return "http-caller"
}

func (h HTTPToolCaller) Propose(ctx context.Context, prompt string, catalog Catalog) (ProposedCall, bool, error) {
	endpoint := strings.TrimSpace(h.Endpoint)
	if endpoint == "" {
		return ProposedCall{}, false, ErrNoToolCaller
	}
	spec := make([]wireToolSpec, 0, len(catalog.Tools))
	for _, t := range catalog.Tools {
		spec = append(spec, wireToolSpec{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.Parameters,
		})
	}
	payload, err := json.Marshal(map[string]any{
		"prompt": prompt,
		"tools":  spec,
	})
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("encode http caller request: %w", err)
	}
	header := strings.TrimSpace(h.APIKeyHeader)
	if header == "" {
		header = "Authorization"
	}
	// Reserve 512 bytes for HTTP request line and standard headers.
	if len(payload)+len(endpoint)+len(header)+len(h.APIKey)+512 > MaxEnvelopeBytes {
		return ProposedCall{}, false, fmt.Errorf("%w: tool caller payload=%d bytes", ErrBudgetExceeded, len(payload))
	}
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = DefaultToolCallerTimeout
	}
	client := noRedirectClient(h.Client, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("build http caller request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if h.APIKey != "" {
		req.Header.Set(header, h.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("http caller: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ProposedCall{}, false, fmt.Errorf("read http caller response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProposedCall{}, false, fmt.Errorf("http caller status %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return ParseToolCall(raw, catalog)
}

// StaticToolCaller is a deterministic in-memory ToolCaller for tests and mocks.
type StaticToolCaller struct {
	NameValue string
	Call      ProposedCall
	OK        bool
	Err       error
}

func (s StaticToolCaller) Name() string {
	if s.NameValue != "" {
		return s.NameValue
	}
	return "static-caller"
}

func (s StaticToolCaller) Propose(_ context.Context, _ string, _ Catalog) (ProposedCall, bool, error) {
	return s.Call, s.OK, s.Err
}
