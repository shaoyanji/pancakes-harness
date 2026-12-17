package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pancakes-harness/internal/assembler"
	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/consult"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/server"
	"pancakes-harness/internal/tools"
)

func TestRPCModelTransport(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "rpc")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	prompt := strings.Repeat("界", 6000)
	sizes := make(chan int, 2)
	go func() {
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			var call struct {
				JSONRPC string
				Method  string
				ID      int
				Params  json.RawMessage
			}
			if err := json.NewDecoder(conn).Decode(&call); err != nil ||
				call.JSONRPC != "2.0" || call.Method != "model.statelessCall" || call.ID != 1 ||
				!bytes.Contains(call.Params, []byte(prompt)) {
				t.Errorf("invalid RPC request, packet bytes %d, error %v", len(call.Params), err)
				return
			}
			sizes <- len(call.Params)
			fmt.Fprintln(conn, `{"jsonrpc":"2.0","id":1,"result":{"decision":"answer","answer":"ok"}}`)
		}
	}()
	getenv := func(string) string { return "" }
	flags := []string{"-model-mode", "rpc", "-model-endpoint", socket}
	var out, stderr bytes.Buffer
	if run(append(flags, prompt), nil, &out, &stderr, getenv) != 0 || !strings.Contains(out.String(), "answer: ok") {
		t.Fatalf("one-shot failed: %s", stderr.String())
	}
	if size := <-sizes; size <= assembler.MaxEnvelopeBytes || !strings.Contains(out.String(), fmt.Sprintf("envelope_bytes: %d", size)) {
		t.Fatalf("incorrect packet size %d: %s", size, out.String())
	}
	t.Log(out.String())

	cfg, err := parseServeConfig(append(flags, "-rpc-packet-bytes", "20000"), getenv)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := buildAdapter(cfg.launcher)
	if err != nil {
		t.Fatal(err)
	}
	api, err := server.New(server.Config{Backend: backend.NewMemoryBackend(), ModelAdapter: adapter, ToolRunner: tools.NewRunner(nil)})
	if err != nil {
		t.Fatal(err)
	}
	body := strings.NewReader(`{"session_id":"rpc","branch_id":"main","refs":["branch:head"],"task":"` + prompt + `"}`)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/agent-call", body))
	var result struct {
		EnvelopeBytes int `json:"envelope_bytes"`
		Trace         struct {
			Manifest consult.Manifest `json:"consult_manifest"`
		} `json:"trace"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Trace.Manifest.ByteBudget != 20000 {
		t.Fatalf("consult status %d, budget %d", rec.Code, result.Trace.Manifest.ByteBudget)
	}
	if size := <-sizes; size != result.EnvelopeBytes || size > 20000 {
		t.Fatalf("consult packet %d reported %d", size, result.EnvelopeBytes)
	}
}

func TestRPCModeRequiresLocalEndpointAndPositiveLimit(t *testing.T) {
	for _, endpoint := range []string{"", "https://example.org", "relative.sock"} {
		if _, err := model.NewRPCAdapter(endpoint, model.DefaultRPCPacketBytes, time.Second); err == nil {
			t.Errorf("accepted %q", endpoint)
		}
	}
	if _, err := model.NewRPCAdapter("/tmp/example.sock", 0, time.Second); err == nil {
		t.Fatal("accepted zero RPC limit")
	}
}
