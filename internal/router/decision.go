package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// DecisionModel chooses one labeled lane from a bounded DecisionRequest.
// It returns a calibrated Verdict, never prose and never an authorization.
type DecisionModel interface {
	Name() string
	Decide(ctx context.Context, req DecisionRequest) (Verdict, error)
}

// DefaultDecisionTimeout bounds external decision model invocations.
const DefaultDecisionTimeout = 30 * time.Second

type jevWireResponse struct {
	Decisions map[string]struct {
		Status      string  `json:"status"`
		Value       string  `json:"value"`
		Probability float64 `json:"probability"`
		Margin      float64 `json:"margin"`
	} `json:"decisions"`
}

// JevDecisionModel invokes `jev-decide decide --provider <provider> <req.json>`.
// The provider is explicit (default "typesafe") so an unset CLI default never
// turns a decision into a billing error.
type JevDecisionModel struct {
	Bin      string
	Provider string
	Timeout  time.Duration
}

func (j JevDecisionModel) Name() string {
	if strings.TrimSpace(j.Bin) == "" {
		return "jev (missing)"
	}
	provider := strings.TrimSpace(j.Provider)
	if provider == "" {
		provider = "typesafe"
	}
	return "jev:" + provider
}

func (j JevDecisionModel) Decide(ctx context.Context, req DecisionRequest) (Verdict, error) {
	if strings.TrimSpace(j.Bin) == "" {
		return Verdict{}, ErrNoDecisionModel
	}
	provider := strings.TrimSpace(j.Provider)
	if provider == "" {
		provider = "typesafe"
	}
	body, err := json.Marshal(req.ToPayload())
	if err != nil {
		return Verdict{}, fmt.Errorf("encode decision request: %w", err)
	}
	dir, err := os.MkdirTemp("", "router-decide-")
	if err != nil {
		return Verdict{}, fmt.Errorf("decision temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "request.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return Verdict{}, fmt.Errorf("write decision request: %w", err)
	}

	timeout := j.Timeout
	if timeout <= 0 {
		timeout = DefaultDecisionTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, j.Bin, "decide", "--provider", provider, path)
	var stderr lineBuffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()

	var exitErr *exec.ExitError
	needsReview := false
	if err != nil {
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			return Verdict{}, fmt.Errorf("jev: %v: %s", err, truncate(stderr.String(), 300))
		}
		needsReview = true
	}

	v, err := parseDecisionResponse(out)
	if err != nil {
		return Verdict{}, err
	}
	if needsReview {
		v.Status = "needs_review"
	}
	v.Model = j.Name()
	return v, nil
}

// HTTPDecisionModel sends a stateless JSON DecisionRequest to a dedicated
// decision endpoint under the 14,336-byte wire envelope cap.
type HTTPDecisionModel struct {
	Endpoint     string
	APIKey       string
	APIKeyHeader string
	Timeout      time.Duration
	Client       *http.Client
}

func (h HTTPDecisionModel) Name() string {
	if strings.TrimSpace(h.Endpoint) == "" {
		return "http-decision (unconfigured)"
	}
	return "http-decision"
}

func (h HTTPDecisionModel) Decide(ctx context.Context, req DecisionRequest) (Verdict, error) {
	endpoint := strings.TrimSpace(h.Endpoint)
	if endpoint == "" {
		return Verdict{}, ErrNoDecisionModel
	}
	payload, err := json.Marshal(req.ToPayload())
	if err != nil {
		return Verdict{}, fmt.Errorf("encode http decision request: %w", err)
	}
	header := strings.TrimSpace(h.APIKeyHeader)
	if header == "" {
		header = "Authorization"
	}
	if len(payload)+len(endpoint)+len(header)+len(h.APIKey)+512 > MaxEnvelopeBytes {
		return Verdict{}, fmt.Errorf("%w: decision payload=%d bytes", ErrBudgetExceeded, len(payload))
	}
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = DefaultDecisionTimeout
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return Verdict{}, fmt.Errorf("build http decision request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if h.APIKey != "" {
		httpReq.Header.Set(header, h.APIKey)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return Verdict{}, fmt.Errorf("http decision: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Verdict{}, fmt.Errorf("read http decision response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Verdict{}, fmt.Errorf("http decision status %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	v, err := parseDecisionResponse(raw)
	if err != nil {
		return Verdict{}, err
	}
	v.Model = h.Name()
	return v, nil
}

func parseDecisionResponse(raw []byte) (Verdict, error) {
	var jev jevWireResponse
	if err := json.Unmarshal(raw, &jev); err == nil && len(jev.Decisions) > 0 {
		lane, ok := jev.Decisions["lane"]
		if !ok {
			return Verdict{}, fmt.Errorf("decision response carried no lane: %s", truncate(string(raw), 200))
		}
		return Verdict{
			Status:      lane.Status,
			Pick:        lane.Value,
			Probability: lane.Probability,
			Margin:      lane.Margin,
		}, nil
	}
	var direct Verdict
	if err := json.Unmarshal(raw, &direct); err != nil {
		return Verdict{}, fmt.Errorf("parse decision response: %w: %s", err, truncate(string(raw), 200))
	}
	if strings.TrimSpace(direct.Pick) == "" || strings.TrimSpace(direct.Status) == "" {
		return Verdict{}, fmt.Errorf("decision response missing status or pick: %s", truncate(string(raw), 200))
	}
	return direct, nil
}

// FixedDecisionModel returns a predetermined verdict (useful for tests and
// dry-run diagnostics).
type FixedDecisionModel struct {
	Label       string
	Review      bool
	Probability float64
	Margin      float64
}

func (FixedDecisionModel) Name() string { return "fixed" }

func (f FixedDecisionModel) Decide(_ context.Context, _ DecisionRequest) (Verdict, error) {
	status := "selected"
	if f.Review {
		status = "needs_review"
	}
	return Verdict{
		Status:      status,
		Pick:        f.Label,
		Probability: f.Probability,
		Margin:      f.Margin,
		Model:       "fixed",
	}, nil
}

// RuleDecisionModel is a deterministic zero-latency local decision model for
// offline/mock operation without an external decision server or inference engine.
type RuleDecisionModel struct {
	DefaultProbability float64
	DefaultMargin      float64
}

func (RuleDecisionModel) Name() string { return "local-rule" }

func (r RuleDecisionModel) Decide(_ context.Context, req DecisionRequest) (Verdict, error) {
	if len(req.Choices) == 0 {
		return Verdict{}, fmt.Errorf("local-rule decision needs choices")
	}
	prob := r.DefaultProbability
	if prob <= 0 {
		prob = 0.95
	}
	margin := r.DefaultMargin
	if margin <= 0 {
		margin = 0.90
	}
	return Verdict{
		Status:      "selected",
		Pick:        req.Choices[0].Label,
		Probability: prob,
		Margin:      margin,
		Model:       "local-rule",
	}, nil
}
