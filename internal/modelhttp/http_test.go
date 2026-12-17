package modelhttp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"pancakes-harness/internal/assembler"
)

func TestTransportConnectionCloseBudget(t *testing.T) {
	var received atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var wire strings.Builder
		fmt.Fprintf(&wire, "%s %s %s\r\nHost: %s\r\n", req.Method, req.RequestURI, req.Proto, req.Host)
		req.Header.Write(&wire)
		body, _ := io.ReadAll(req.Body)
		received.Store(int64(wire.Len() + 2 + len(body)))
	}))
	defer upstream.Close()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	call := func(size int) error {
		req, err := http.NewRequest(http.MethodPost, upstream.URL, strings.NewReader(strings.Repeat("1", size)))
		if err != nil {
			t.Fatal(err)
		}
		res, err := Do(client, req)
		if res != nil {
			res.Body.Close()
		}
		return err
	}
	if err := call(11000); err != nil {
		t.Fatal(err)
	}
	size := 11000 + assembler.MaxEnvelopeBytes - int(received.Load())
	if err := call(size); err != nil || received.Load() != assembler.MaxEnvelopeBytes {
		t.Fatalf("exact limit: %d bytes, %v", received.Load(), err)
	}
	if err := call(size+1); !errors.Is(err, ErrBudgetExceeded) || received.Load() != assembler.MaxEnvelopeBytes {
		t.Fatalf("over limit: %d bytes, %v", received.Load(), err)
	}
}

func TestProxyEnvelope(t *testing.T) {
	// Go caches environment proxy settings on first use. Use a fresh process
	// so the test is independent of other clients and the developer's proxy.
	if os.Getenv("HARNESS_TEST_PROXY_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestProxyEnvelope$")
		cmd.Env = append(os.Environ(), "HARNESS_TEST_PROXY_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("proxy fixture: %v\n%s", err, out)
		}
		return
	}
	const endpoint = "http://model.invalid/v1/inference?q=test"
	var calls atomic.Int32
	var received atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.RequestURI != endpoint || r.Header.Get("Proxy-Authorization") == "" {
			t.Error("missing absolute request target or proxy authorization")
		}
		var wire strings.Builder
		fmt.Fprintf(&wire, "%s %s %s\r\nHost: %s\r\n", r.Method, r.RequestURI, r.Proto, r.Host)
		r.Header.Write(&wire)
		body, _ := io.ReadAll(r.Body)
		received.Store(int64(wire.Len() + 2 + len(body)))
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	addr, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	addr.User = url.User("fixture")
	t.Setenv("HTTP_PROXY", addr.String())
	t.Setenv("HTTPS_PROXY", addr.String())
	t.Setenv("NO_PROXY", "direct.invalid")
	t.Setenv("no_proxy", "")
	t.Setenv("REQUEST_METHOD", "")
	if defaultTransport.Proxy == nil {
		t.Fatal("model transport ignores HTTP_PROXY")
	}
	for target, wantProxy := range map[string]bool{"https://model.invalid": true, "http://direct.invalid": false} {
		req, err := http.NewRequest(http.MethodPost, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := defaultTransport.Proxy(req)
		if err != nil || (got != nil) != wantProxy {
			t.Fatalf("unexpected proxy selection for %s", target)
		}
	}
	call := func(padding int, explicitAuth bool) (int, error) {
		req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"text":"`+strings.Repeat("x", padding)+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		if explicitAuth {
			req.Header.Set("Proxy-Authorization", "fixture")
		}
		m, err := Measure(req)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := Do(&http.Client{}, req)
		if resp != nil {
			resp.Body.Close()
		}
		return m.EnvelopeBytes, err
	}
	for _, explicitAuth := range []bool{false, true} {
		before := calls.Load()
		size, err := call(11000, explicitAuth)
		if err != nil || int(received.Load()) != size {
			t.Fatalf("explicit auth %t: proxy received %d, measured %d, err %v", explicitAuth, received.Load(), size, err)
		}
		padding := 11000 + assembler.MaxEnvelopeBytes - size
		if _, err := call(padding, explicitAuth); err != nil || received.Load() != assembler.MaxEnvelopeBytes {
			t.Fatalf("exact limit: %d, %v", received.Load(), err)
		}
		if _, err := call(padding+1, explicitAuth); !errors.Is(err, ErrBudgetExceeded) || calls.Load() != before+2 {
			t.Fatalf("over limit: %d calls, %v", calls.Load(), err)
		}
	}
}
