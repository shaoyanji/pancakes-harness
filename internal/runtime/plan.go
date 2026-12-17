package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"pancakes-harness/internal/audit"
	"pancakes-harness/internal/egress"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/recall"
	"pancakes-harness/internal/router"
)

const maxObservationBytes = 1024

// runPlan keeps prior turns and tool payloads on the spine. Each completion
// replaces the visible evidence, even when the same provider wins twice.
func (s *Session) runPlan(ctx context.Context, user eventlog.Event, external string, tracker *audit.Tracker) (TurnResult, error) {
	branch := user.BranchID
	in := router.PlanInput{
		RouteInput: router.RouteInput{Question: readMetaString(user.Meta, "text"), State: external},
		HasTool:    s.toolRunner.HasTool,
	}
	if len(external) > maxObservationBytes {
		in.State = "External context held locally. Use recall to search it."
	}
	out := TurnResult{SessionID: s.id, BranchID: branch, SelectionExplanation: &egress.Explanation{}}
	inputs := []egress.Selected{{ID: user.ID, Kind: user.Kind, Text: in.Question, Include: true, Class: egress.ClassPassthrough, Reason: egress.ReasonRecentTurn}}
	seen := make(map[string]bool)
	recalled := make(map[string]bool)
	var index *recall.Index

	for n := 1; n <= s.maxReasoningTurns; n++ {
		in.LastStep = in.LastStep || n == s.maxReasoningTurns
		started := time.Now()
		step, err := s.router.Next(ctx, in)
		s.observeLatency("router_latency_ms", time.Since(started))
		if err != nil {
			// Retain attempted requests even when planning or binding fails.
			if step.EnvelopeBytes > 0 {
				if step.Decision.Verdict.Status != "failed" {
					step.Decision.Reason = "tool binding failed"
				}
				out.PacketEnvelopeBytes = step.EnvelopeBytes
				// A turn timeout stops inference, but the local failure receipt
				// still needs a bounded opportunity to reach the event log.
				receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
				persistErr := s.recordStep(receiptCtx, branch, n, step, inputs)
				cancel()
				if persistErr != nil {
					return out, errors.Join(err, persistErr)
				}
			}
			if errors.Is(err, router.ErrBudgetExceeded) {
				s.incPacketBudgetRejection()
				if persistErr := s.planEvent(ctx, branch, eventlog.KindPacketRejected, nil, map[string]any{"reason": err.Error()}); persistErr != nil {
					return out, persistErr
				}
				return out, ErrPacketBudgetRejected
			}
			return out, err
		}

		rd := &step.Decision
		in.AttemptsUsed += step.Attempts
		if key := operationKey(step); key != "" {
			if seen[key] {
				rd.Action, rd.Reason = router.ActionEscalate, "repeated lookup stopped"
			}
			seen[key] = true
		}

		out.RouteDecision = rd
		out.PacketEnvelopeBytes = step.EnvelopeBytes
		if step.Attempts > 0 {
			s.observeEnvelopeBytes(step.EnvelopeBytes)
		}
		if err := s.recordStep(ctx, branch, n, step, inputs); err != nil {
			return out, err
		}
		if tracker != nil && step.Attempts > 0 {
			tracker.RecordTurn(ctx, step.TotalBytes/4, 0, s.appendAuditEvent)
		}
		out.Selected = inputs
		out.SelectionExplanation.Included = nil
		for _, sel := range inputs {
			out.SelectionExplanation.Included = append(out.SelectionExplanation.Included, egress.ItemReason{ID: sel.ID, Kind: sel.Kind, Reason: sel.Reason, Class: sel.Class})
		}
		// Reset the projection. Inputs for earlier steps remain in their
		// packet receipts, never in the next provider request.
		inputs = []egress.Selected{inputs[0]}
		in.Note, in.Observation, in.State = step.Note, nil, ""
		switch rd.Action {
		case router.ActionRecall:
			if index == nil {
				index, err = s.recallIndex(ctx, user, external)
				if err != nil {
					return out, err
				}
				defer index.Close()
			}
			facts, err := index.Search(ctx, step.Query)
			if err != nil {
				return out, err
			}
			// A new query may return only previously seen facts. For tools,
			// operationKey already distinguishes calls by their bound arguments.
			in.LastStep = true
			for _, fact := range facts {
				if !recalled[fact.Text] {
					recalled[fact.Text] = true
					in.LastStep = false
				}
				// External lines live only in the temporary index. Reference a
				// durable digest of the selected line without storing the input.
				if line, ok := strings.CutPrefix(fact.ID, user.ID+".context."); ok {
					fact.Kind = eventlog.KindPacketContext
					fact.ID = s.nextEventID(fact.Kind)
					receipt := eventlog.Event{
						ID: fact.ID, SessionID: s.id, BranchID: branch, TS: time.Now().UTC(),
						Kind: fact.Kind, Refs: []string{user.ID},
						Meta: map[string]any{"line": line, "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(fact.Text)))},
					}
					if err := s.backendAppendEvent(ctx, receipt); err != nil {
						return out, err
					}
				}
				in.Observation = append(in.Observation, fact.Kind+": "+fact.Text)
				inputs = append(inputs, egress.Selected{ID: fact.ID, Kind: fact.Kind, Text: fact.Text, Include: true, Class: egress.ClassPassthrough, Reason: egress.ReasonBranchLocality})
			}
			if len(facts) == 0 {
				in.Observation = []string{"No matching compact facts."}
			}
		case router.ActionExecuteTool:
			call := rd.ToolCall
			result, err := s.executeTool(ctx, branch, model.ToolCall{Tool: call.Tool, Args: call.Arguments()})
			if err != nil {
				return out, err
			}
			if result.Kind == eventlog.KindToolFailure {
				if step.Attempts == 0 {
					out.Decision, out.Answer = "decline", call.Tool+" failed: "+readMetaString(result.Meta, "error_type")
					return out, nil
				}
				in.Observation = []string{call.Tool + " failed: " + readMetaString(result.Meta, "error_type")}
				in.LastStep = true
				continue
			}
			// File reads can contain significant indentation or whitespace-only lines.
			summary := readMetaString(result.Meta, "summary")
			if summary == "" || len(summary) > maxObservationBytes {
				if step.Attempts == 0 {
					out.Decision, out.Answer = "escalate", call.Tool+" returned no compact summary"
					return out, nil
				}
				in.Observation = []string{call.Tool + " completed; no compact summary available"}
				in.LastStep = true
				continue
			}
			if step.ReturnSummary {
				return s.finishPlan(ctx, out, summary)
			}
			in.Observation = []string{call.Tool + ": " + summary}
			inputs = append(inputs, egress.Selected{ID: result.ID, Kind: result.Kind, Text: summary, Include: true, Class: egress.ClassSummaryOnly, Reason: egress.ReasonToolResult})
		case router.ActionAnswer:
			return s.finishPlan(ctx, out, step.Answer)
		default:
			out.Decision, out.Answer = string(rd.Action), rd.Reason
			return out, nil
		}
	}
	return out, ErrMaxReasoningTurns
}

func operationKey(step router.Step) string {
	if step.Decision.Action == router.ActionExecuteTool {
		call := step.Decision.ToolCall
		args, _ := json.Marshal(call.Arguments())
		return "tool:" + call.Tool + ":" + string(args)
	}
	if step.Query != "" {
		return "recall:" + strings.ToLower(strings.Join(strings.Fields(step.Query), " "))
	}
	return ""
}

// Build lazily on first recall, from the branch prefix before this turn.
// Large optional context stays in this turn's private index.
func (s *Session) recallIndex(ctx context.Context, user eventlog.Event, external string) (*recall.Index, error) {
	events, err := s.backendListEventsByBranch(ctx, s.id, user.BranchID)
	if err != nil {
		return nil, err
	}
	for i, e := range events {
		if e.ID == user.ID {
			events = events[:i:i]
			break
		}
	}
	if len(external) > maxObservationBytes {
		for n, line := range strings.Split(external, "\n") {
			events = append(events, eventlog.Event{
				SessionID: s.id, BranchID: user.BranchID, ID: user.ID + ".context." + strconv.Itoa(n),
				Kind: eventlog.KindTurnUser, Meta: map[string]any{"text": line},
			})
		}
	}
	return recall.New(ctx, s.id, user.BranchID, events)
}

func (s *Session) finishPlan(ctx context.Context, out TurnResult, answer string) (TurnResult, error) {
	agent := eventlog.Event{ID: s.nextEventID("turn.agent"), SessionID: s.id, BranchID: out.BranchID, TS: time.Now().UTC(), Kind: eventlog.KindTurnAgent, Meta: map[string]any{"text": answer}}
	if err := s.backendAppendEvent(ctx, agent); err != nil {
		return out, err
	}
	if s.memoryManager != nil {
		s.memoryManager.IndexEvent(agent)
	}
	s.recordTurnAndMaybeCompact(ctx, out.BranchID)
	out.Answer, out.Decision = answer, "answer"
	return out, nil
}

func (s *Session) planEvent(ctx context.Context, branch, kind string, refs []string, meta map[string]any) error {
	return s.backendAppendEvent(ctx, eventlog.Event{ID: s.nextEventID(kind), SessionID: s.id, BranchID: branch, TS: time.Now().UTC(), Kind: kind, Refs: refs, Meta: meta})
}

func (s *Session) recordStep(ctx context.Context, branch string, n int, step router.Step, items []egress.Selected) error {
	if step.Attempts == 0 {
		return s.recordRoute(ctx, branch, step.Decision, map[string]any{"step": n, "hermes_attempts": 0})
	}
	refs := make([]string, len(items))
	for i, item := range items {
		refs[i] = item.ID
	}
	meta := map[string]any{
		"adapter": "hermes", "step": n, "envelope_bytes": strconv.Itoa(step.EnvelopeBytes),
		"provider": step.Provider, "model": step.Decision.DecisionModel, "attempts": step.Attempts,
		"total_envelope_bytes": step.TotalBytes,
	}
	if step.StyleDigest != "" {
		meta["style_sha256"] = step.StyleDigest
	}
	if err := s.planEvent(ctx, branch, eventlog.KindPacketSent, refs, meta); err != nil {
		return err
	}
	switch step.Decision.Verdict.Status {
	case "exhausted", "failed":
		return s.recordRoute(ctx, branch, step.Decision, map[string]any{"step": n})
	}
	if err := s.planEvent(ctx, branch, eventlog.KindResponseReceived, nil, map[string]any{
		"adapter": "hermes", "decision": string(step.Decision.Action),
	}); err != nil {
		return err
	}
	return s.recordRoute(ctx, branch, step.Decision, map[string]any{"step": n, "query": step.Query, "return_summary": step.ReturnSummary})
}
