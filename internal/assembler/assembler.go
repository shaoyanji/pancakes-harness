package assembler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Budget defaults to the HTTP envelope. Only a non-HTTP adapter supplies
// a positive RPC packet limit, which applies to the selected JSON alone.
type Budget struct {
	RPCPacketBytes int
	// MeasureHTTP accounts for adapter-specific framing such as Ollama's
	// schema and quoted packet before deciding whether to compact.
	MeasureHTTP func([]byte) (Measurement, error)
}

func (b Budget) Limit() int {
	if b.RPCPacketBytes > 0 {
		return b.RPCPacketBytes
	}
	return MaxEnvelopeBytes
}

func Assemble(req Request) (Result, error) {
	return Budget{}.Assemble(req)
}

func (b Budget) Assemble(req Request) (Result, error) {
	normalized := normalizeRequest(req)
	body := normalized.Body
	body.CompactStage = 0
	externalBytes := len(body.ExternalContext)
	status := "omitted"
	if externalBytes > 0 {
		status = "included"
	}

	measurement := Measurement{BodyBudgetBytes: b.Limit()}
	if b.RPCPacketBytes <= 0 && b.MeasureHTTP == nil {
		measurement.HeaderBytes = measureHeaders(normalized.Headers)
		measurement.RequestLineBytes = len(normalized.Method) + 1 + len(normalized.Path) + len(" HTTP/1.1\r\n")
		measurement.BodyBudgetBytes = max(0, MaxEnvelopeBytes-SafetyMarginBytes-measurement.RequestLineBytes-measurement.HeaderBytes)
	}

	for {
		data, size, err := marshalDeterministicBody(body)
		if err != nil {
			return Result{}, err
		}
		measurement.BodyBytes = size
		measurement.EnvelopeBytes = measurement.RequestLineBytes + measurement.HeaderBytes + size
		if b.MeasureHTTP != nil {
			measurement, err = b.MeasureHTTP(data)
			if err != nil {
				return Result{}, err
			}
		}
		result := Result{
			BodyJSON:              data,
			Stage:                 body.CompactStage,
			Body:                  body,
			ExternalContextStatus: status,
			ExternalContextBytes:  externalBytes,
			Measurement:           measurement,
		}
		if measurement.BodyBytes <= measurement.BodyBudgetBytes && measurement.EnvelopeBytes <= b.Limit() {
			return result, nil
		}
		if body.ExternalContext != "" {
			body.ExternalContext = ""
			status = "dropped_budget"
			continue
		}
		if body.CompactStage == 7 {
			return result, ErrPacketRejectedBudget
		}
		body.CompactStage++
		body = applyCompactionStage(body, body.CompactStage)
	}
}

func normalizeRequest(req Request) Request {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = "POST"
	}
	path := strings.TrimSpace(req.Path)
	if path == "" {
		path = "/v1/responses"
	}

	headers := append([]Header(nil), req.Headers...)
	sort.Slice(headers, func(i, j int) bool {
		if headers[i].Name == headers[j].Name {
			return headers[i].Value < headers[j].Value
		}
		return headers[i].Name < headers[j].Name
	})

	body := cloneBody(req.Body)
	body.ExternalContext = strings.TrimSpace(body.ExternalContext)
	sort.Slice(body.WorkingSet, func(i, j int) bool {
		if body.WorkingSet[i].FrontierOrdinal == body.WorkingSet[j].FrontierOrdinal {
			return body.WorkingSet[i].ID < body.WorkingSet[j].ID
		}
		return body.WorkingSet[i].FrontierOrdinal < body.WorkingSet[j].FrontierOrdinal
	})
	sort.Strings(body.Frontier)
	sort.Strings(body.Debug)
	sort.Strings(body.Provenance)
	sort.Slice(body.Constraints, func(i, j int) bool {
		if body.Constraints[i].Name == body.Constraints[j].Name {
			return body.Constraints[i].Value < body.Constraints[j].Value
		}
		return body.Constraints[i].Name < body.Constraints[j].Name
	})

	for i := range body.WorkingSet {
		if body.WorkingSet[i].Kind == "tool.result" {
			body.WorkingSet[i] = normalizeToolResultItem(body.WorkingSet[i])
		}
		if body.WorkingSet[i].BlobRef != "" && len(body.WorkingSet[i].Text) > LargeTextInlineThresholdBytes {
			body.WorkingSet[i].Text = ""
		}
	}

	return Request{
		Method:  method,
		Path:    path,
		Headers: headers,
		Body:    body,
	}
}

func cloneBody(in PacketBody) PacketBody {
	out := in
	out.WorkingSet = append([]WorkingItem(nil), in.WorkingSet...)
	out.Frontier = append([]string(nil), in.Frontier...)
	out.Debug = append([]string(nil), in.Debug...)
	out.Provenance = append([]string(nil), in.Provenance...)
	out.Constraints = append([]Constraint(nil), in.Constraints...)
	return out
}

func measureHeaders(headers []Header) int {
	total := 0
	for _, h := range headers {
		total += len(h.Name) + len(": ") + len(h.Value) + len("\r\n")
	}
	total += len("\r\n")
	return total
}

func marshalDeterministicBody(body PacketBody) ([]byte, int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal deterministic body: %w", err)
	}
	return b, len(b), nil
}

func applyCompactionStage(body PacketBody, stage int) PacketBody {
	out := cloneBody(body)

	switch stage {
	case 1:
		// remove debug fields
		out.Debug = nil
	case 2:
		// drop non-essential provenance
		filteredItems := make([]WorkingItem, 0, len(out.WorkingSet))
		for _, item := range out.WorkingSet {
			if !item.ProvenanceRequired {
				item.Provenance = ""
			}
			filteredItems = append(filteredItems, item)
		}
		out.WorkingSet = filteredItems
		out.Provenance = nil
	case 3:
		// replace raw excerpts with summary refs
		for i := range out.WorkingSet {
			if out.WorkingSet[i].SummaryRef != "" {
				out.WorkingSet[i].Text = ""
			}
		}
	case 4:
		// collapse multiple deltas into a checkpoint summary
		if out.CheckpointSummaryRef != "" && len(out.WorkingSet) > 1 {
			out.WorkingSet = []WorkingItem{
				{
					ID:         "checkpoint",
					Kind:       "summary.checkpoint",
					SummaryRef: out.CheckpointSummaryRef,
				},
			}
		}
	case 5:
		// shrink working set to newest unresolved frontier
		if len(out.WorkingSet) > 1 {
			newestIdx := 0
			for i := 1; i < len(out.WorkingSet); i++ {
				if out.WorkingSet[i].FrontierOrdinal > out.WorkingSet[newestIdx].FrontierOrdinal {
					newestIdx = i
				}
			}
			out.WorkingSet = []WorkingItem{out.WorkingSet[newestIdx]}
		}
	case 6:
		// replace large text with blob refs only
		for i := range out.WorkingSet {
			if out.WorkingSet[i].BlobRef != "" {
				out.WorkingSet[i].Text = ""
			}
		}
	case 7:
		// final hard failure (no mutation, caller rejects)
	default:
	}

	return out
}

func BodyContainsText(payload []byte, text string) bool {
	return bytes.Contains(payload, []byte(text))
}

func normalizeToolResultItem(item WorkingItem) WorkingItem {
	if item.SummaryRef != "" {
		item.Text = ""
		return item
	}
	if len(item.Text) > ToolResultExcerptBytes {
		item.Text = item.Text[:runeBoundary(item.Text, ToolResultExcerptBytes)]
	}
	return item
}

// runeBoundary returns the largest index <= n that does not split a UTF-8 rune.
func runeBoundary(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}
