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
	packets := make(chan json.RawMessage, 3)
	go func() {
		for range 3 {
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
			packets <- call.Params
			fmt.Fprintln(conn, `{"jsonrpc":"2.0","id":1,"result":{"decision":"answer","answer":"ok"}}`)
		}
	}()
	getenv := func(string) string { return "" }
	flags := []string{"-model-mode", "rpc", "-model-endpoint", socket}
	var out, stderr bytes.Buffer
	if run(append(flags, prompt), nil, &out, &stderr, getenv) != 0 || !strings.Contains(out.String(), "answer: ok") {
		t.Fatalf("one-shot failed: %s", stderr.String())
	}
	if size := len(<-packets); size <= assembler.MaxEnvelopeBytes || !strings.Contains(out.String(), fmt.Sprintf("envelope_bytes: %d", size)) {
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
	type response struct {
		EnvelopeBytes int `json:"envelope_bytes"`
		Trace         struct {
			Manifest consult.Manifest `json:"consult_manifest"`
		} `json:"trace"`
	}
	consultTurn := func(task string) (consult.Manifest, assembler.PacketBody) {
		t.Helper()
		body := strings.NewReader(`{"session_id":"rpc","branch_id":"main","refs":["branch:head"],"task":"` + task + `"}`)
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/agent-call", body))
		var result response
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Trace.Manifest.ByteBudget != 20000 {
			t.Fatalf("consult status %d, budget %d", rec.Code, result.Trace.Manifest.ByteBudget)
		}
		raw := <-packets
		if len(raw) != result.EnvelopeBytes || len(raw) > 20000 {
			t.Fatalf("consult packet %d reported %d", len(raw), result.EnvelopeBytes)
		}
		var packet assembler.PacketBody
		if err := json.Unmarshal(raw, &packet); err != nil {
			t.Fatal(err)
		}
		return result.Trace.Manifest, packet
	}
	consultTurn(prompt)
	manifest, packet := consultTurn(prompt + " follow-up")
	if packet.CompactStage != 5 || len(packet.WorkingSet) != 1 {
		t.Fatalf("expected one item after compaction, stage %d", packet.CompactStage)
	}
	sent := packet.WorkingSet[0]
	if len(manifest.SelectedItems) != 1 || manifest.SelectedItems[0].ID != sent.ID || manifest.SelectedItems[0].Bytes != len(sent.Text) {
		t.Fatalf("receipt lists %d items, expected only %s", len(manifest.SelectedItems), sent.ID)
	}
	selection := manifest.Selection
	if selection == nil || !selection.BudgetPressure || len(selection.Included) != 1 || selection.Included[0].ID != sent.ID {
		t.Fatalf("selection did not match compacted packet: %+v", selection)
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
