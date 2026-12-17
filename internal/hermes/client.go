// Package hermes sends one stateless message at a time through the pinned
// Hermes fallback chain.
package hermes

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"pancakes-harness/internal/assembler"
)

const maxResponseBytes = 128 << 10

var ErrBudgetExceeded = errors.New("hermes request exceeds 14336-byte envelope budget")
var ErrAttemptLimit = errors.New("Hermes request limit reached")

type Result struct {
	Content, Model, Provider string
	EnvelopeBytes            int // Size of the last attempted request, including HTTP framing.
	Attempts                 int // Excludes skipped providers and oversized requests.
	TotalBytes               int // Sum of outbound envelope sizes across attempts.
}

type Client struct {
	providers []provider
	allowPaid bool
}

// Keep the actual HTTP/1.1 serialization identical to Request.Write. No proxy
// rewriting, HTTP/2 negotiation, or injected Accept-Encoding header. RoundTrip
// performs just one exchange and never follows a redirect.
var transport = &http.Transport{
	TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{},
	DisableCompression:     true,
	MaxResponseHeaderBytes: 32 << 10,
	IdleConnTimeout:        30 * time.Second,
}

func New(allowPaid bool) *Client {
	return &Client{providers: fallbackProviders(), allowPaid: allowPaid}
}

// NewForTest uses keyless fixture endpoints in the supplied fallback order.
func NewForTest(baseURLs ...string) *Client {
	client := &Client{}
	for _, baseURL := range baseURLs {
		client.providers = append(client.providers, provider{name: "apisfreellm", model: "free-ai", baseURL: strings.TrimRight(baseURL, "/")})
	}
	return client
}

// Complete tries eligible providers in order. Only a nonempty response accepted
// by validate is returned. Provider bodies and validation errors can include
// private data, so failures are reported without their underlying text.
func (c *Client) Complete(ctx context.Context, prompt string, validate func(string) error) (Result, error) {
	return c.CompleteWithin(ctx, prompt, len(c.providers), validate)
}

// CompleteWithin charges the caller's budget only for actual provider attempts.
func (c *Client) CompleteWithin(ctx context.Context, prompt string, limit int, validate func(string) error) (Result, error) {
	var result Result
	if len(prompt) > assembler.MaxEnvelopeBytes {
		return result, ErrBudgetExceeded
	}
	if !utf8.ValidString(prompt) || strings.TrimSpace(prompt) == "" {
		return result, errors.New("invalid hermes prompt")
	}

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	overBudget := false
	for _, p := range c.providers {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if result.Attempts >= limit {
			return result, ErrAttemptLimit
		}
		if p.paid && !c.allowPaid {
			continue
		}
		var key string
		if p.keyEnv != "" {
			key = strings.TrimSpace(os.Getenv(p.keyEnv))
			if key == "" || strings.ContainsAny(key, "\r\n") {
				continue
			}
		}

		req, size, err := p.request(ctx, prompt, key)
		if err != nil {
			continue
		}
		if size > assembler.MaxEnvelopeBytes {
			overBudget = true
			continue // A shorter model name or authorization header may fit.
		}
		result.Provider, result.Model = p.name, p.model
		result.EnvelopeBytes = size
		result.TotalBytes += size
		result.Attempts++
		content := exchange(req, p.stream)
		if content == "" || (key != "" && strings.Contains(content, key)) {
			continue
		}
		if validate != nil && validate(content) != nil {
			continue
		}
		result.Content = content
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if overBudget && result.Attempts == 0 {
		return result, ErrBudgetExceeded
	}
	if result.Attempts >= limit {
		return result, ErrAttemptLimit
	}
	return result, errors.New("hermes fallback chain exhausted")
}

func (p provider) request(ctx context.Context, prompt, key string) (*http.Request, int, error) {
	payload := map[string]any{
		"model":      p.model,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
		"max_tokens": 512,
	}
	if p.stream {
		payload["stream"] = true
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, 0, err
	}
	data := bytes.TrimSuffix(body.Bytes(), []byte("\n"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", "")
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	var wire bytes.Buffer
	if err := req.Write(&wire); err != nil {
		return nil, 0, err
	}
	// Write consumed and closed the body. Replay the exact same bytes.
	req.Body, err = req.GetBody()
	return req, wire.Len(), err
}

func exchange(req *http.Request, stream bool) string {
	ctx, cancel := context.WithTimeout(req.Context(), 12*time.Second)
	defer cancel()
	resp, err := transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	limited := &io.LimitedReader{R: resp.Body, N: maxResponseBytes + 1}
	if stream {
		return streamContent(limited)
	}
	raw, err := io.ReadAll(limited)
	if err != nil || len(raw) > maxResponseBytes || !utf8.Valid(raw) {
		return ""
	}
	var reply completion
	if json.Unmarshal(raw, &reply) != nil || reply.Error != nil || len(reply.Choices) != 1 {
		return ""
	}
	choice := reply.Choices[0]
	if choice.FinishReason != "" && choice.FinishReason != "stop" {
		return ""
	}
	return strings.TrimSpace(choice.Message.Content)
}

type completion struct {
	Error   any `json:"error"`
	Choices []struct {
		Message, Delta struct{ Content string }
		FinishReason   string `json:"finish_reason"`
	} `json:"choices"`
}

// Openference sends OpenAI-style SSE data lines. Never return a partial
// decision from a broken stream or one terminated by a token limit.
func streamContent(raw *io.LimitedReader) string {
	var content strings.Builder
	lines := bufio.NewScanner(raw)
	lines.Buffer(nil, maxResponseBytes)
	for lines.Scan() {
		if raw.N == 0 || !utf8.Valid(lines.Bytes()) {
			return ""
		}
		data, ok := bytes.CutPrefix(lines.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if bytes.Equal(data, []byte("[DONE]")) {
			return strings.TrimSpace(content.String())
		}
		var chunk completion
		if json.Unmarshal(data, &chunk) != nil || chunk.Error != nil || len(chunk.Choices) > 1 {
			return ""
		}
		if len(chunk.Choices) == 0 {
			continue // Usage-only event.
		}
		choice := chunk.Choices[0]
		content.WriteString(choice.Delta.Content)
		switch choice.FinishReason {
		case "stop":
			return strings.TrimSpace(content.String())
		case "":
		default:
			return ""
		}
	}
	return ""
}
