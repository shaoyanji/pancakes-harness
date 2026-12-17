package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pancakes-harness/internal/hermes"
)

func TestSingleReadJevAndLocal(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "jev-decide")
	script := `#!/bin/sh
set -eu
[ "$1" = decide ] && [ "$3" = typesafe ] || exit 1
grep -q 'hostname' "$4" || exit 1
if grep -Eq 'publish|properties|style' "$4"; then exit 1; fi
echo '{"status":"selected","pick":"c1","probability":0.97,"margin":0.8}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	caller := &recordingCaller{ToolCaller: StaticToolCaller{Call: ProposedCall{Tool: "hostname"}, OK: true}}
	r := New(Config{
		Planner:       hermes.NewForTest("http://127.0.0.1:0"),
		DecisionModel: JevDecisionModel{Bin: bin},
		Preferences:   Preferences{{"*", "style"}},
		Catalog:       Catalog{Tools: []ToolSpec{{Name: "publish", Description: "write"}, {Name: "hostname", Description: "host", ReadOnly: true, Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}},
		ToolCaller:    caller,
		Policy:        Policy{AllowWrite: true},
	})
	for _, tc := range []struct {
		question, model string
		action          Action
	}{
		{"get hostname", "jev:typesafe", ActionExecuteTool},
		{"/tool hostname get hostname", "local", ActionExecuteTool},
		{"/tool publish write", "local", ActionDecline},
		{"/tool hostname", "local", ActionDecline},
		{"/tool", "local", ActionDecline},
	} {
		step, err := r.Next(context.Background(), PlanInput{RouteInput: RouteInput{Question: tc.question}})
		if err != nil || step.Decision.Action != tc.action || step.Decision.DecisionModel != tc.model || step.Attempts != 0 || step.StyleDigest != "" {
			t.Fatalf("%s: %+v %v", tc.question, step, err)
		}
	}
	if caller.calls != 2 || caller.question != "get hostname" {
		t.Fatalf("unexpected bindings: %+v", caller)
	}
}

func TestUncertainReadUsesReasoningWithSelectedStyle(t *testing.T) {
	const style = "Keep answers brief.\nUse a warm palette."
	dir := t.TempDir()
	var prefs Preferences
	for _, item := range []struct{ name, contents string }{
		{"user.md", "# private\n- [style:*] Keep answers brief.\n- [style:art] no substring matches"},
		{"design.md", "- [style:Chart] Use a warm palette.\n- [style:chart] " + strings.Repeat("雪", 85)},
	} {
		path := filepath.Join(dir, item.name)
		if err := os.WriteFile(path, []byte(item.contents), 0600); err != nil {
			t.Fatal(err)
		}
		if err := prefs.Load(path); err != nil {
			t.Fatal(err)
		}
	}
	if got := prefs.selectStyle("CHART!"); got != style {
		t.Fatalf("selected %q", got)
	}
	if got := prefs.selectStyle("charting"); got != "Keep answers brief." {
		t.Fatalf("selected %q", got)
	}
	bad := filepath.Join(dir, "bad.md")
	if err := os.WriteFile(bad, []byte("- [style:*] "+strings.Repeat("雪", 86)), 0600); err != nil {
		t.Fatal(err)
	}
	if prefs.Load(bad) == nil {
		t.Fatal("accepted oversized guidance")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) != 1 {
			t.Error("expected one message")
			return
		}
		prompt := input.Messages[0].Content
		if strings.Contains(prompt, `"direct"`) {
			if strings.Contains(prompt, "style") {
				t.Error("route-only request contained preferences")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"direct\":true}"}}]}`)
			return
		}
		if !strings.Contains(prompt, `"style":"Keep answers brief.\nUse a warm palette."`) || strings.Contains(prompt, "private") {
			t.Errorf("unexpected planner prompt %s", prompt)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"answer\":\"amber\"}"}}]}`)
	}))
	defer upstream.Close()
	caller := &recordingCaller{ToolCaller: StaticToolCaller{}}
	for _, model := range []DecisionModel{
		FixedDecisionModel{Label: "c0", Probability: 1, Margin: 1},
		FixedDecisionModel{Label: "c1", Probability: 0.2, Margin: 0.1},
		FixedDecisionModel{Label: "c1", Review: true, Probability: 1, Margin: 1},
		FixedDecisionModel{Label: "c9", Probability: 1, Margin: 1},
		JevDecisionModel{}, // Optional jev-decide binary missing.
		HTTPDecisionModel{Endpoint: "://invalid"},
	} {
		r := New(Config{Planner: hermes.NewForTest(upstream.URL), Preferences: prefs, DecisionModel: model, ToolCaller: caller,
			Catalog: Catalog{Tools: []ToolSpec{{Name: "read", ReadOnly: true}}}})
		in := RouteInput{Question: "choose a chart color and explain"}
		step, err := r.Next(context.Background(), PlanInput{RouteInput: in})
		if err != nil || step.Answer != "amber" || step.Attempts != 1 || step.StyleDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(style))) {
			t.Fatalf("%+v %v", step, err)
		}
		if rd, err := r.Route(context.Background(), in); err != nil || rd.Action != ActionDirectInference {
			t.Fatalf("%+v %v", rd, err)
		}
	}
	if caller.calls != 0 {
		t.Fatal("bound an uncertain read")
	}
}
