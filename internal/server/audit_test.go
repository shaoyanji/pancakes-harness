package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/tools"
)

// Each request builds its own runtime.Session, whose event ID counter starts at
// the session's event count. Concurrent requests on different branches of one
// session must therefore be serialized or they mint duplicate event IDs.
func TestConcurrentTurnsOnDifferentBranchesOfOneSessionDoNotCollide(t *testing.T) {
	t.Parallel()

	a := model.MockAdapter{
		NameValue: "mock-slow",
		CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
			time.Sleep(50 * time.Millisecond)
			return []byte(`{"decision":"answer","answer":"ok"}`), nil
		},
	}
	srv := newCustomTestServer(t, backend.NewMemoryBackend(), a, tools.NewRunner(nil))

	var wg sync.WaitGroup
	codes := make([]int, 6)
	bodies := make([]string, 6)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var req *http.Request
			if i%3 == 2 {
				// Fork shares the same session and mints event IDs as well.
				req = httptest.NewRequest(http.MethodPost, "/v1/branch/fork", strings.NewReader(`{"session_id":"s-collide","parent_branch_id":"main","child_branch_id":"fork-`+string(rune('a'+i))+`"}`))
			} else {
				req = httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"session_id":"s-collide","branch_id":"b`+string(rune('a'+i))+`","text":"hi"}`))
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			codes[i], bodies[i] = rec.Code, rec.Body.String()
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("request %d: status %d body=%s", i, code, bodies[i])
		}
	}
}

func TestRequestBodyTooLargeReturns413(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, backend.NewMemoryBackend())
	for _, path := range []string{"/v1/turn", "/v1/agent-call", "/v1/branch/fork", "/v1/dream"} {
		big := `{"session_id":"` + strings.Repeat("a", (1<<20)+1) + `","text":"x"}`
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(big))))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: got %d want 413 body=%.120s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestDreamChunkedBodyIsDecoded(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, backend.NewMemoryBackend())
	req := httptest.NewRequest(http.MethodPost, "/v1/dream", strings.NewReader(`{"bogus":1}`))
	req.ContentLength = -1 // chunked: length unknown
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d want 400 (invalid body must not be ignored) body=%s", rec.Code, rec.Body.String())
	}
}
