package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/hermes"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/router"
	"pancakes-harness/internal/tools"
)

type exchange struct {
	want, reject, reply string
}

func plannerServer(t *testing.T, db *backend.MemoryBackend, steps ...exchange) http.Handler {
	t.Helper()
	return plannerWithCaller(t, db, router.ReplayToolCaller{Path: filepath.Join("..", "vox", "testdata", "needle-hostname.json")}, steps...)
}

func plannerWithCaller(t *testing.T, db *backend.MemoryBackend, caller router.ToolCaller, steps ...exchange) http.Handler {
	t.Helper()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1
		if n >= len(steps) {
			t.Errorf("unexpected planner call %d", n)
			http.Error(w, "too many calls", 500)
			return
		}
		step := steps[n]
		var req struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 {
			t.Errorf("invalid stateless request %v", err)
			return
		}
		prompt := req.Messages[0].Content
		if strings.Contains(prompt, "unbound_tool") && step.want != "unbound_tool" {
			t.Error("unbound capability advertised for execution")
		}
		if !strings.Contains(prompt, step.want) || (step.reject != "" && strings.Contains(prompt, step.reject)) {
			t.Errorf("step %d unexpected projection %s", n, prompt)
		}
		for _, private := range []string{"sibling-only", "noise", "raw-payload", "SCHEMA", "debug-only"} {
			if strings.Contains(prompt, private) {
				t.Errorf("step %d leaked %s", n, private)
			}
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, strconv.Quote(step.reply))
	}))
	t.Cleanup(func() {
		upstream.Close()
		if int(calls.Load()) != len(steps) {
			t.Errorf("got %d calls, want %d", calls.Load(), len(steps))
		}
	})
	// Replay a real Needle response and exercise the normal JSON subprocess protocol.
	runner := tools.NewRunner(map[string]tools.CommandSpec{"host_name": {
		Path: "python3", Args: []string{"-I", "-c", `import json,sys
r=json.load(sys.stdin)
print(json.dumps(dict(ok=True, call_id=r["call_id"], result={"raw":"raw-payload"}, summary="fern",artifacts=[])))`},
	}})
	route := router.New(router.Config{
		Planner:    hermes.NewForTest(upstream.URL),
		ToolCaller: caller,
		Catalog: router.Catalog{Tools: []router.ToolSpec{
			{Name: "host_name", Description: "hostname", ReadOnly: true, Parameters: json.RawMessage(`{"description":"SCHEMA"}`)},
			{Name: "unbound_tool"},
		}},
	})
	s, err := New(Config{Backend: db, Router: route, ToolRunner: runner, ModelAdapter: model.MockAdapter{
		CallFunc: func(context.Context, model.Request) ([]byte, error) {
			t.Fatal("planner fell through to main inference")
			return nil, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

const hostStep = `{"tool":"host_name","task":"what is this machines hostname","p":0.95,"margin":0.8}`

func TestHermesSQLChain(t *testing.T) {
	ctx := context.Background()
	db := backend.NewMemoryBackend()
	add := func(id, branch, kind, text string) {
		t.Helper()
		if err := db.AppendEvent(ctx, eventlog.Event{
			ID: id, SessionID: "s", BranchID: branch, TS: time.Now(), Kind: kind, Meta: map[string]any{"text": text},
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("alias", "main", eventlog.KindTurnAgent, "Atlas has code cobalt")
	add("owner", "main", eventlog.KindTurnUser, "cobalt belongs to Ada")
	add("private", "other", eventlog.KindTurnUser, "Atlas sibling-only")
	add("debug", "main", eventlog.KindRouterDecision, "Atlas debug-only")
	for i := 0; i < 1000; i++ {
		add(strconv.Itoa(i), "main", eventlog.KindTurnUser, fmt.Sprintf("noise %d", i))
	}

	h := plannerServer(t, db,
		exchange{"Atlas", "cobalt", `{"recall":"Atlas"}`},
		exchange{"code cobalt", "Ada", `{"recall":"cobalt belongs"}`},
		exchange{"belongs to Ada", "fern", strings.Replace(hostStep, "{", `{"note":"owner Ada",`, 1)},
		exchange{"owner Ada", "cobalt", `{"answer":"Ada on fern"}`},
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/agent-call", strings.NewReader(`{"session_id":"s","branch_id":"main","task":"Atlas owner and current hostname","allow_tools":true}`)))
	var result agentCallResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 200 || result.Answer != "Ada on fern" || result.Trace.PacketEventID == "" || result.Trace.ResponseEventID == "" {
		t.Fatalf("consult: %d %s", rec.Code, rec.Body)
	}
	events, err := db.ListEventsByBranch(ctx, "s", "main")
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	var actions []string
	for _, e := range events {
		switch e.Kind {
		case eventlog.KindPacketSent:
			size, _ := strconv.Atoi(e.Meta["envelope_bytes"].(string))
			if size == 0 || size > 1024 || e.Meta["attempts"] != 1 || e.Meta["total_envelope_bytes"] != size {
				t.Fatalf("oversized or repeated %+v", e)
			}
			sizes = append(sizes, size)
		case eventlog.KindRouterDecision:
			if e.ID != "debug" {
				actions = append(actions, e.Meta["action"].(string))
			}
		}
	}
	if len(sizes) != 4 || sizes[3] != result.EnvelopeBytes || strings.Join(actions, ",") != "recall,recall,execute_tool,answer" {
		t.Fatalf("receipts %v, actions %v", sizes, actions)
	}
	t.Logf("1000 unrelated turns, planner HTTP envelopes %v bytes", sizes)
}

func TestHermesTurnSharesRequestLimitAcrossStepsAndFallbacks(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, "busy", 429)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"recall\":\"Atlas\"}"}}]}`)
		case 3:
			var input struct{ Messages []struct{ Content string } }
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) != 1 || !strings.Contains(input.Messages[0].Content, "Atlas is blue") || strings.Contains(input.Messages[0].Content, `"recall"`) {
				t.Errorf("expected final decision with evidence: %+v", input)
			}
			http.Error(w, "busy", 429)
		default:
			t.Error("exceeded attempt limit")
		}
	}))
	defer upstream.Close()
	db := backend.NewMemoryBackend()
	ctx := context.Background()
	if err := db.AppendEvent(ctx, eventlog.Event{ID: "fact", SessionID: "s", BranchID: "main", Kind: eventlog.KindTurnUser, TS: time.Now(), Meta: map[string]any{"text": "Atlas is blue"}}); err != nil {
		t.Fatal(err)
	}
	route := router.New(router.Config{Planner: hermes.NewForTest(upstream.URL, upstream.URL), MaxRequests: 3})
	s, err := New(Config{Backend: db, Router: route, ModelAdapter: model.MockAdapter{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/turn", strings.NewReader(`{"session_id":"s","text":"Atlas color?"}`)))
	if rec.Code != 200 || calls.Load() != 3 || !strings.Contains(rec.Body.String(), "Hermes request limit reached") {
		t.Fatalf("%d attempts, %d %s", calls.Load(), rec.Code, rec.Body)
	}
	events, err := db.ListEventsBySession(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	var attempts []int
	responses := 0
	for _, e := range events {
		switch e.Kind {
		case eventlog.KindPacketSent:
			attempts = append(attempts, e.Meta["attempts"].(int))
		case eventlog.KindResponseReceived:
			responses++
		}
	}
	if !slices.Equal(attempts, []int{2, 1}) || responses != 1 {
		t.Fatalf("attempt receipts %v, successful responses %d", attempts, responses)
	}
}

// The fixture returns "fern" for every machine. Distinct targets still
// require separate checks even when their reported hostnames coincide.
type machineCaller struct{}

func (machineCaller) Name() string { return "machine" }

func (machineCaller) Propose(_ context.Context, task string, _ router.Catalog) (router.ProposedCall, bool, error) {
	return router.ProposedCall{Tool: "host_name", Args: map[string]string{"machine": task}}, true, nil
}

func TestHermesEqualSummariesForDistinctTargets(t *testing.T) {
	db := backend.NewMemoryBackend()
	lookup := func(machine string) string {
		return strings.Replace(hostStep, "what is this machines hostname", machine, 1)
	}
	h := plannerWithCaller(t, db, machineCaller{},
		exchange{"host_name", "", lookup("alpha")},
		exchange{"host_name: fern", "", lookup("beta")},
		exchange{`"tools"`, "", lookup("gamma")},
		exchange{"host_name: fern", `"tools"`, `{"answer":"all fern"}`},
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/turn", strings.NewReader(`{"session_id":"s","text":"Check hostnames for alpha, beta and gamma"}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "all fern") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestHermesStopsWhenDifferentLookupsReturnSameEvidence(t *testing.T) {
	db := backend.NewMemoryBackend()
	err := db.AppendEvent(context.Background(), eventlog.Event{
		ID: "fact", SessionID: "s", BranchID: "main", Kind: eventlog.KindTurnUser, TS: time.Now(),
		Meta: map[string]any{"text": "Atlas is cobalt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := plannerServer(t, db,
		exchange{"Atlas", "", `{"recall":"Atlas"}`},
		exchange{"Atlas is cobalt", "", `{"recall":"cobalt"}`},
		exchange{"Atlas is cobalt", `"recall"`, `{"answer":"cobalt"}`},
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/turn", strings.NewReader(`{"session_id":"s","text":"Atlas color?"}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "cobalt") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestHermesExecutionBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name, path, body, want string
		steps                  []exchange
		tools                  int
	}{
		{"route only", "/v1/route", `{"question":"hostname"}`, "execute_tool", []exchange{{"unbound_tool", "", hostStep}}, 0},
		{"disabled", "/v1/agent-call", `{"session_id":"s","branch_id":"main","task":"hostname","allow_tools":false}`, "unavailable", []exchange{{"hostname", "host_name", `{"answer":"unavailable"}`}}, 0},
		{"summary", "/v1/turn", `{"session_id":"s","text":"hostname"}`, "fern", []exchange{{"host_name", "", strings.Replace(hostStep, "{", `{"return_summary":true,`, 1)}}, 1},
		{"repeat", "/v1/turn", `{"session_id":"s","text":"hostname"}`, "repeated lookup stopped", []exchange{{"host_name", "", hostStep}, {"host_name: fern", "", hostStep}}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := backend.NewMemoryBackend()
			h := plannerServer(t, db, tt.steps...)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", tt.path, strings.NewReader(tt.body)))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), tt.want) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			events, _ := db.ListEventsBySession(context.Background(), "s")
			requests := 0
			for _, e := range events {
				if e.Kind == eventlog.KindToolRequest {
					requests++
				}
			}
			if requests != tt.tools {
				t.Fatalf("tool calls %d", requests)
			}
		})
	}
}

func TestExternalRecallReceipts(t *testing.T) {
	db := backend.NewMemoryBackend()
	h := plannerServer(t, db, exchange{"held locally", "violet", `{"recall":"violet"}`}, exchange{"violet", "", `{"answer":"matched"}`})
	body, _ := json.Marshal(agentCallRequest{SessionID: "s", BranchID: "main", Task: "find color", ExternalContext: strings.Repeat("filler\n", 200) + "violet"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/agent-call", strings.NewReader(string(body))))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	events, err := db.ListEventsBySession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	var digestID string
	for _, e := range events {
		if e.Kind == eventlog.KindPacketContext && e.Meta["sha256"] == fmt.Sprintf("%x", sha256.Sum256([]byte("violet"))) {
			digestID = e.ID
		}
		if e.Kind == eventlog.KindPacketSent && digestID != "" && slices.Contains(e.Refs, digestID) {
			return
		}
	}
	t.Fatal("packet omitted durable external reference")
}

func TestHermesFailedChainReceipts(t *testing.T) {
	db := backend.NewMemoryBackend()
	h := plannerServer(t, db, exchange{"hostname", "", "invalid planner reply"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/turn", strings.NewReader(`{"session_id":"s","text":"hostname"}`)))
	if rec.Code != 500 {
		t.Fatalf("expected provider failure, got %d", rec.Code)
	}
	events, err := db.ListEventsBySession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if e.Kind == eventlog.KindPacketSent && (e.Meta["attempts"] != 1 || e.Meta["total_envelope_bytes"].(int) <= 0) {
			t.Fatalf("missing attempt accounting: %+v", e.Meta)
		}
	}
	if !slices.Equal(kinds, []string{eventlog.KindTurnUser, eventlog.KindPacketSent, eventlog.KindRouterDecision}) ||
		events[2].Meta["status"] != "failed" {
		t.Fatalf("failed planner receipts: %+v", events)
	}
}

func TestHermesBindingFailureReceipts(t *testing.T) {
	db := backend.NewMemoryBackend()
	h := plannerWithCaller(t, db, router.StaticToolCaller{Err: router.ErrBudgetExceeded}, exchange{"host_name", "", hostStep})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/turn", strings.NewReader(`{"session_id":"s","text":"hostname"}`)))
	if rec.Code != 500 {
		t.Fatalf("expected binding failure, got %d", rec.Code)
	}
	events, err := db.ListEventsBySession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	want := []string{eventlog.KindTurnUser, eventlog.KindPacketSent, eventlog.KindResponseReceived, eventlog.KindRouterDecision, eventlog.KindPacketRejected}
	if !slices.Equal(kinds, want) {
		t.Fatalf("receipts %v", kinds)
	}
}
