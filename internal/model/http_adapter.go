package model

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"pancakes-harness/internal/assembler"
	"pancakes-harness/internal/modelhttp"
)

type HTTPConfig struct {
	Endpoint     string
	APIKey       string
	APIKeyHeader string
	Timeout      time.Duration
	ExtraHeaders map[string]string
}

type HTTPAdapter struct {
	cfg    HTTPConfig
	client *http.Client
}

func NewHTTPAdapter(cfg HTTPConfig) *HTTPAdapter {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	header := strings.TrimSpace(cfg.APIKeyHeader)
	if header == "" {
		cfg.APIKeyHeader = "Authorization"
	}
	return &HTTPAdapter{
		cfg:    cfg,
		client: &http.Client{Timeout: timeout},
	}
}

func (a *HTTPAdapter) Name() string { return "http" }

func (a *HTTPAdapter) request(ctx context.Context, packet []byte) (*http.Request, error) {
	if strings.TrimSpace(a.cfg.Endpoint) == "" {
		return nil, fmt.Errorf("%w: endpoint is required", ErrAdapterCallFailed)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.Endpoint, bytes.NewReader(packet))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAdapterCallFailed, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range a.cfg.ExtraHeaders {
		httpReq.Header.Set(k, v)
	}
	if a.cfg.APIKey != "" {
		httpReq.Header.Set(a.cfg.APIKeyHeader, a.cfg.APIKey)
	}

	return httpReq, nil
}

func (a *HTTPAdapter) PacketBudget() assembler.Budget {
	return httpPacketBudget(a.request)
}

func (a *HTTPAdapter) StatelessCall(ctx context.Context, req Request) ([]byte, error) {
	httpReq, err := a.request(ctx, req.Packet)
	if err != nil {
		return nil, err
	}
	resp, err := modelhttp.Do(a.client, httpReq)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAdapterCallFailed, err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAdapterCallFailed, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: status=%d", ErrAdapterCallFailed, resp.StatusCode)
	}
	return payload, nil
}

func httpPacketBudget(build func(context.Context, []byte) (*http.Request, error)) assembler.Budget {
	return assembler.Budget{MeasureHTTP: func(packet []byte) (assembler.Measurement, error) {
		req, err := build(context.Background(), packet)
		if err != nil {
			return assembler.Measurement{}, err
		}
		defer req.Body.Close()
		return modelhttp.Measure(req)
	}}
}
