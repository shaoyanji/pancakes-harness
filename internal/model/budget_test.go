package model

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pancakes-harness/internal/assembler"
	"pancakes-harness/internal/modelhttp"
)

func TestRPCRejectsOversizeBeforeDialAndMismatchedReply(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "rpc")
	a, err := NewRPCAdapter(socket, 2, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{SessionID: "one", BranchID: "main", Packet: []byte("{} ")}
	if _, err := a.StatelessCall(context.Background(), req); !errors.Is(err, assembler.ErrPacketRejectedBudget) {
		t.Fatalf("oversized packet: %v", err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bufio.NewReader(conn).ReadBytes('\n')
		fmt.Fprintln(conn, `{"jsonrpc":"2.0","id":2,"result":{"decision":"answer","answer":"wrong"}}`)
	}()
	req.Packet = []byte("{}")
	if _, err := Execute(context.Background(), a, req); !errors.Is(err, ErrAdapterCallFailed) || !strings.Contains(err.Error(), "invalid response envelope") {
		t.Fatalf("unexpected response: %v", err)
	}
}

func TestHTTPModelWireLimit(t *testing.T) {
	var calls atomic.Int32
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var wire strings.Builder
		fmt.Fprintf(&wire, "%s %s %s\r\nHost: %s\r\n", r.Method, r.RequestURI, r.Proto, r.Host)
		if err := r.Header.Write(&wire); err != nil {
			t.Error(err)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		received.Store(int64(wire.Len() + 2 + len(body)))
		io.WriteString(w, `{"decision":"answer","answer":"ok"}`)
	}))
	defer srv.Close()
	a := NewHTTPAdapter(HTTPConfig{
		Endpoint:     srv.URL + "/a path?q=1",
		APIKey:       strings.Repeat("k", 500),
		ExtraHeaders: map[string]string{"X-Extra": strings.Repeat("h", 800)},
	})
	req := Request{Packet: []byte(`{"text":"` + strings.Repeat("x", 11000) + `"}`)}
	m, err := BudgetFor(a).MeasureHTTP(req.Packet)
	if err != nil {
		t.Fatal(err)
	}
	req.Packet = append(req.Packet, []byte(strings.Repeat(" ", assembler.MaxEnvelopeBytes-m.EnvelopeBytes))...)
	if _, err := a.StatelessCall(context.Background(), req); err != nil || received.Load() != assembler.MaxEnvelopeBytes {
		t.Fatalf("exact fit: received %d bytes, error %v", received.Load(), err)
	}
	req.Packet = append(req.Packet, ' ')
	if _, err := a.StatelessCall(context.Background(), req); !errors.Is(err, modelhttp.ErrBudgetExceeded) || calls.Load() != 1 {
		t.Fatalf("oversize: calls %d, error %v", calls.Load(), err)
	}
}

func TestOllamaCompactsWrappedBodyBeforeSending(t *testing.T) {
	a := NewOllamaAdapter(OllamaConfig{Endpoint: "http://local.test", Model: "small"})
	a.client = newOllamaTestClient(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("oversize Ollama request reached transport")
	}))
	input := assembler.Request{Body: assembler.PacketBody{
		WorkingSet: []assembler.WorkingItem{{Text: strings.Repeat(`"`, 5200), SummaryRef: "summary://one"}},
	}}
	unwrapped, err := assembler.Assemble(input)
	if err != nil || unwrapped.Stage != 0 {
		t.Fatal("fixture must fit before wrapping")
	}
	_, err = a.StatelessCall(context.Background(), Request{Packet: unwrapped.BodyJSON})
	if !errors.Is(err, modelhttp.ErrBudgetExceeded) {
		t.Fatalf("expected final wire guard, got %v", err)
	}
	packet, err := BudgetFor(a).Assemble(input)
	if err != nil || packet.Stage != 3 || packet.Measurement.BodyBytes <= len(packet.BodyJSON) || packet.Measurement.EnvelopeBytes > assembler.MaxEnvelopeBytes {
		t.Fatalf("wrapped packet stage %d, measurement %+v, error %v", packet.Stage, packet.Measurement, err)
	}
}

func TestHTTPModelNoRedirectReplay(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/retry", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	a := NewHTTPAdapter(HTTPConfig{Endpoint: srv.URL})
	_, err := a.StatelessCall(context.Background(), Request{Packet: []byte("{}")})
	if !errors.Is(err, ErrAdapterCallFailed) || calls.Load() != 1 {
		t.Fatalf("calls %d, error %v", calls.Load(), err)
	}
}
