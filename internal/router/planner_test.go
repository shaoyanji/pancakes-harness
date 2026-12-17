package router

import (
	"strings"
	"testing"
)

func TestPlannerRejectsAmbiguousAndUnavailableSteps(t *testing.T) {
	tools := map[string]string{"lookup": "find fact"}
	for _, raw := range []string{
		`{}`, `{"answer":"  "}`, `{"answer":"a","recall":"x"}`, `{"answer":"a"}{}`,
		`{"tool":"lookup","args":{}}`, `{"tool":"other","task":"x"}`, `{"tool":"lookup"}`,
		`{"tool":"lookup","task":"x","p":1.1}`, `{"answer":"x","return_summary":true}`,
		`{"recall":"x","note":"` + strings.Repeat("x", 257) + `"}`, `{"direct":true}`,
	} {
		if _, err := parseInstruction(raw, PlanInput{}, tools); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, in := range []PlanInput{{RouteOnly: true}, {LastStep: true}} {
		if _, err := parseInstruction(`{"recall":"x"}`, in, tools); err == nil {
			t.Error("accepted unavailable recall")
		}
	}
}
