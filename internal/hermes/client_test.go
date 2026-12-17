package hermes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"pancakes-harness/internal/assembler"
)

const success = `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`

// Redirect every entry to the fixture and isolate it from the process's keys.
func fixture(t *testing.T, allowPaid bool, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := New(allowPaid)
	for i, p := range client.providers {
		if p.keyEnv != "" {
			t.Setenv(p.keyEnv, "")
		}
		client.providers[i].baseURL = server.URL + "/v1"
	}
	return client
}

func TestFallbackOrder(t *testing.T) {
	providers := fallbackProviders()
	var names []string
	for _, p := range providers {
		names = append(names, p.name)
		if p.stream != (p.name == "openference") || p.paid != (p.name == "sail" || p.name == "hiapi") || (p.keyEnv == "") != (p.model == "free-ai") {
			t.Errorf("unexpected provider configuration for %s", p.name)
		}
	}
	want := "orcarouter openference runcrate lebrel explabs tokenrouter nvidia openrouter aihubmix infron infron cheapllm crowllm crowllm crowllm nous infron apisfreellm sail hiapi"
	if strings.Join(names, " ") != want {
		t.Errorf("unexpected fallback order %v", names)
	}
}

func TestFallbackAndOpenference(t *testing.T) {
	client := fixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string
			Messages []struct{ Role, Content string }
			Stream   bool
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "pick one" {
			t.Error("expected one stateless user message")
		}
		switch body.Model {
		case "deepseek/deepseek-v4.1-flash-free":
			if body.Stream || r.Header.Get("Authorization") != "Bearer first-test-key" {
				t.Error("incorrect first request")
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"invalid"}}]}`)
		case "DeepSeek-V4.1-Flash-1017-Free":
			if !body.Stream || r.Header.Get("Authorization") != "Bearer second-test-key" {
				t.Error("incorrect stream request")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, ": keepalive")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"role":"assistant"}}]}`)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"rea"}}]}`)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"d"}}]}`)
			fmt.Fprintln(w, "data: [DONE]")
		default:
			t.Error("unexpected provider")
		}
	})
	t.Setenv("ORCAROUTER_API_KEY", "first-test-key")
	t.Setenv("OPENFERENCE_API_KEY", "second-test-key")
	result, err := client.Complete(context.Background(), "pick one", func(s string) error {
		if s != "read" {
			return errors.New("invalid decision")
		}
		return nil
	})
	if err != nil || result.Content != "read" || result.Provider != "openference" || result.Attempts != 2 || result.TotalBytes <= result.EnvelopeBytes {
		t.Fatalf("unexpected fallback result %+v, %v", result, err)
	}
}

func TestCredentialAndPaidGates(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			var calls atomic.Int32
			client := fixture(t, allow, func(w http.ResponseWriter, r *http.Request) {
				i := calls.Add(1) - 1
				want := []string{"Bearer nvidia-test", "Bearer router-test", "Bearer nous-test", "", "Bearer sail-test", "Bearer hiapi-test"}
				if i >= int32(len(want)) || r.Header.Get("Authorization") != want[i] || r.Header.Get("X-HiAPI-Promotion") != "" {
					t.Errorf("unexpected credentials on request %d", i)
				}
				switch i {
				case 0:
					http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
				case 1:
					io.WriteString(w, success+strings.Repeat(" ", maxResponseBytes))
				case 2:
					io.WriteString(w, `{"error":{"message":"private"},"choices":[{"message":{"content":"ok"}}]}`)
				case 3:
					io.WriteString(w, `{"choices":[{"message":{"content":"partial"},"finish_reason":"length"}]}`)
				case 4:
					http.Error(w, "private", 429)
				default:
					io.WriteString(w, success)
				}
			})
			t.Setenv("NVIDIA_API_KEY", "nvidia-test")
			t.Setenv("OPENROUTER_API_KEY", "router-test")
			t.Setenv("NOUS_API_KEY", "nous-test")
			t.Setenv("SAIL_API_KEY", "sail-test")
			t.Setenv("HIAPI_API_KEY", "hiapi-test")
			result, err := client.Complete(context.Background(), "pick", nil)
			if allow {
				if err != nil || result.Content != "ok" || result.Provider != "hiapi" || result.Attempts != 6 {
					t.Fatalf("paid fallback: %+v %v", result, err)
				}
			} else if err == nil || result.Model != "free-ai" || result.Attempts != 4 || strings.Contains(err.Error(), "private") {
				t.Fatalf("free fallback: %+v %v", result, err)
			}
			if int(calls.Load()) != result.Attempts {
				t.Error("unexpected extra exchange")
			}
		})
	}
}

func TestAttemptBudgetIncludesFailedProviders(t *testing.T) {
	var calls atomic.Int32
	client := fixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "try next", 429)
			return
		}
		io.WriteString(w, success)
	})
	t.Setenv("NVIDIA_API_KEY", "test")
	t.Setenv("OPENROUTER_API_KEY", "test")
	result, err := client.CompleteWithin(context.Background(), "pick", 2, func(string) error {
		return errors.New("invalid decision")
	})
	if !errors.Is(err, ErrAttemptLimit) || calls.Load() != 2 || result.Attempts != 2 || result.TotalBytes <= result.EnvelopeBytes {
		t.Fatalf("attempt budget: %+v, calls=%d, err=%v", result, calls.Load(), err)
	}
}

func TestEnvelopeBoundary(t *testing.T) {
	var calls atomic.Int32
	var received atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.Proto != "HTTP/1.1" || !strings.Contains(string(body), "<&>") {
			t.Error("unexpected framing or HTML escaping")
		}
		var wire strings.Builder
		fmt.Fprintf(&wire, "%s %s %s\r\nHost: %s\r\n", r.Method, r.RequestURI, r.Proto, r.Host)
		if err := r.Header.Write(&wire); err != nil {
			t.Error(err)
		}
		received.Store(int64(wire.Len() + 2 + len(body)))
		io.WriteString(w, success)
	}))
	defer server.Close()
	client := NewForTest(server.URL + "/v1")
	client.providers[0].keyEnv = "TEST_HERMES_KEY"
	t.Setenv("TEST_HERMES_KEY", strings.Repeat("z", 60))
	// Five-digit body lengths keep Content-Length the same width.
	prompt := "<&>雪\n\"" + strings.Repeat("a", 11000)
	result, err := client.Complete(context.Background(), prompt, nil)
	if err != nil || result.EnvelopeBytes != int(received.Load()) {
		t.Fatalf("measured %d, received %d, err %v", result.EnvelopeBytes, received.Load(), err)
	}
	prompt += strings.Repeat("b", assembler.MaxEnvelopeBytes-result.EnvelopeBytes)
	result, err = client.Complete(context.Background(), prompt, nil)
	if err != nil || received.Load() != 14336 || result.EnvelopeBytes != 14336 {
		t.Fatalf("exact limit: %+v %v", result, err)
	}
	result, err = client.Complete(context.Background(), prompt+"x", nil)
	if !errors.Is(err, ErrBudgetExceeded) || calls.Load() != 2 || result.Attempts != 0 {
		t.Fatalf("over limit: %+v %v", result, err)
	}
}

func TestOversizedCredentialsSkipOnlyThatProvider(t *testing.T) {
	client := fixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("oversized credential reached the wire")
		}
		io.WriteString(w, success)
	})
	t.Setenv("ORCAROUTER_API_KEY", strings.Repeat("z", assembler.MaxEnvelopeBytes))
	result, err := client.Complete(context.Background(), "pick", nil)
	if err != nil || result.Attempts != 1 || result.Model != "free-ai" || result.EnvelopeBytes > 256 {
		t.Fatalf("expected one compact keyless request: %+v %v", result, err)
	}
}

func TestRejectedResponsesStayPrivate(t *testing.T) {
	client := fixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			io.WriteString(w, `{"choices":[{"message":{"content":"private-key"}}]}`)
			return
		}
		io.WriteString(w, success)
	})
	t.Setenv("ORCAROUTER_API_KEY", "private-key")
	result, err := client.Complete(context.Background(), "private prompt", func(s string) error {
		if s != "ok" {
			t.Error("key exposed to validator")
		}
		return errors.New("private validator details")
	})
	if err == nil || result.Content != "" || strings.Contains(err.Error(), "private") {
		t.Fatal("rejected content or private details escaped")
	}
}

func TestStreamRejectsIncompleteOutput(t *testing.T) {
	parse := func(s string) string {
		return streamContent(&io.LimitedReader{R: strings.NewReader(s), N: maxResponseBytes + 1})
	}
	delta := `data: {"choices":[{"delta":{"content":"read"}}]}` + "\n"
	oversized := strings.Repeat(":", maxResponseBytes) + "\ndata: [DONE]"
	for _, ending := range []string{"", "data: invalid", `data: {"error":"bad"}`, `data: {"choices":[{"finish_reason":"length"}]}`, oversized} {
		if parse(delta+ending) != "" {
			t.Error("accepted incomplete response")
		}
	}
	if parse(delta+`data: {"choices":[{"finish_reason":"stop"}]}`) != "read" {
		t.Error("expected complete response")
	}
}

func TestCancelStopsChain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := fixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		cancel()
	})
	t.Setenv("ORCAROUTER_API_KEY", "first-test-key")
	result, err := client.Complete(ctx, "pick", nil)
	if !errors.Is(err, context.Canceled) || result.Attempts != 1 {
		t.Fatalf("unexpected cancellation: %+v %v", result, err)
	}
}
