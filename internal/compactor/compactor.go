package compactor

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/modelhttp"
	"pancakes-harness/internal/summaries"
)

// Compactor is the public interface for context compaction.
// Implementations may use Gemini, a mock, or future backends.
type Compactor interface {
	// CompactContext reads events from the spine and produces a TokenAST.
	CompactContext(ctx context.Context, req CompactRequest) (CompactResponse, error)

	// Name identifies the compactor backend.
	Name() string
}

// CompactRequest holds the inputs for a compaction pass.
type CompactRequest struct {
	SessionID   string
	BranchID    string
	Events      []eventlog.Event
	BudgetBytes int // optional: if >0, compactor tries to stay under this
}

// CompactResponse holds the compaction output.
type CompactResponse struct {
	AST        TokenAST
	Checkpoint summaries.SummaryCheckpoint
	RawAST     []byte // serialized AST for blob storage
	Metrics    CompactMetrics
}

// CompactMetrics captures performance data about the compaction pass.
type CompactMetrics struct {
	InputEvents    int
	InputBytes     int
	OutputBytes    int
	CompressionPct float64
	InputTokens    int
	OutputTokens   int
	GeminiLatency  time.Duration
	TotalLatency   time.Duration
	ChunkCount     int // how many chunks the input was split into
	MergePass      bool
}

// MaxChunkEvents also bounds the work needed to measure a candidate batch.
const MaxChunkEvents = 200

// GeminiCompactor orchestrates the full compaction pipeline:
// events → (chunk if needed) → Gemini calls → parse ASTs → merge → validate → checkpoint.
type GeminiCompactor struct {
	adapter *GeminiAdapter
}

// NewGeminiCompactor creates a compactor backed by Gemini structured output.
func NewGeminiCompactor(cfg GeminiConfig) *GeminiCompactor {
	return &GeminiCompactor{
		adapter: NewGeminiAdapter(cfg),
	}
}

// Name returns the compactor backend identifier.
func (c *GeminiCompactor) Name() string { return "gemini-flash" }

// CompactContext runs the full compaction pipeline with chunk-then-merge.
func (c *GeminiCompactor) CompactContext(ctx context.Context, req CompactRequest) (CompactResponse, error) {
	totalStart := time.Now()

	if len(req.Events) == 0 {
		return CompactResponse{}, ErrEmptyLeaf
	}

	// Serialize all events and measure input size
	serialized := make([]eventlog.SerializedEvent, 0, len(req.Events))
	inputBytes := 0
	for _, e := range req.Events {
		se := eventlog.SerializeForCompaction(e)
		serialized = append(serialized, se)
		inputBytes += len(se.Text) + len(se.Summary)
	}

	// Plan all input batches locally before spending a provider request.
	chunks, err := fitBatches(ctx, c.adapter, serialized, req.BranchID, BuildCompactionPrompt)
	if err != nil {
		return CompactResponse{}, fmt.Errorf("size compaction events: %w", err)
	}
	metrics := CompactMetrics{
		InputEvents: len(req.Events), InputBytes: inputBytes,
		ChunkCount: len(chunks), MergePass: len(chunks) > 1,
	}
	ast, err := c.compactChunkAndMerge(ctx, chunks, req.SessionID, req.BranchID, &metrics)
	if err != nil {
		return CompactResponse{}, err
	}
	ast.InputTokens = metrics.InputTokens
	ast.OutputTokens = metrics.OutputTokens

	// Serialize AST for blob storage
	rawAST, err := json.Marshal(ast)
	if err != nil {
		return CompactResponse{}, fmt.Errorf("marshal AST: %w", err)
	}
	ast.ByteReduction = inputBytes - len(rawAST)

	// Build summary checkpoint referencing this AST
	summaryID := fmt.Sprintf("gemini-compact-%s-%d", req.BranchID, time.Now().UnixNano())
	blobRef := fmt.Sprintf("blob://compact/%s/%s", req.SessionID, summaryID)

	var startEventID, endEventID string
	if len(req.Events) > 0 {
		startEventID = req.Events[0].ID
		endEventID = req.Events[len(req.Events)-1].ID
	}

	checkpoint := summaries.SummaryCheckpoint{
		SummaryID:    summaryID,
		BranchID:     req.BranchID,
		BasisEventID: endEventID,
		CoveredRange: summaries.CoveredRange{
			StartEventID: startEventID,
			EndEventID:   endEventID,
		},
		BlobRef:          blobRef,
		ByteEstimate:     len(rawAST),
		TokenEstimate:    ast.OutputTokens,
		FreshnessVersion: 1,
	}

	totalLatency := time.Since(totalStart)

	compressionPct := 0.0
	if inputBytes > 0 && len(rawAST) < inputBytes {
		compressionPct = (1.0 - float64(len(rawAST))/float64(inputBytes)) * 100
	}

	metrics.OutputBytes = len(rawAST)
	metrics.CompressionPct = compressionPct
	metrics.TotalLatency = totalLatency
	return CompactResponse{AST: ast, Checkpoint: checkpoint, RawAST: rawAST, Metrics: metrics}, nil
}

// fitBatches finds the largest chronological prefix that fits each request.
// Adding an event or summary only increases the encoded prompt length.
func fitBatches[T any](ctx context.Context, adapter *GeminiAdapter, items []T, branchID string,
	prompt func([]T, string) (string, string)) ([][]T, error) {
	var batches [][]T
	for len(items) > 0 {
		low, high := 0, min(len(items), MaxChunkEvents)
		n := high
		for low < high {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			system, user := prompt(items[:n], branchID)
			fits, err := adapter.fits(ctx, system, user)
			if err != nil {
				return nil, err
			}
			if fits {
				low = n
			} else {
				high = n - 1
			}
			n = (low + high + 1) / 2
		}
		if low == 0 {
			return nil, modelhttp.ErrBudgetExceeded
		}
		batches = append(batches, items[:low])
		items = items[low:]
	}
	return batches, nil
}

func (c *GeminiCompactor) compactPass(ctx context.Context, system, user, sessionID, branchID string, metrics *CompactMetrics) (TokenAST, error) {
	result, err := c.adapter.compact(ctx, system, user, sessionID, branchID)
	if err != nil {
		return TokenAST{}, err
	}
	metrics.InputTokens += result.InputTokens
	metrics.OutputTokens += result.OutputTokens
	metrics.GeminiLatency += result.Latency
	ast, err := ParseGeminiResponse(result.RawJSON, sessionID, branchID)
	if err != nil {
		return TokenAST{}, fmt.Errorf("parse AST: %w", err)
	}
	if err := ast.Validate(); err != nil {
		return TokenAST{}, fmt.Errorf("validate AST: %w", err)
	}
	return ast, nil
}

func (c *GeminiCompactor) compactChunkAndMerge(ctx context.Context, chunks [][]eventlog.SerializedEvent,
	sessionID, branchID string, metrics *CompactMetrics) (TokenAST, error) {
	summaries := make([]chunkSummary, 0, len(chunks))
	for i, chunk := range chunks {
		system, user := BuildCompactionPrompt(chunk, branchID)
		ast, err := c.compactPass(ctx, system, user, sessionID, branchID, metrics)
		if err != nil {
			return TokenAST{}, fmt.Errorf("chunk %d compaction: %w", i, err)
		}
		if len(chunks) == 1 {
			return ast, nil
		}
		summaries = append(summaries, summarizeChunk(ast, i, len(chunk)))
	}

	// Each level must reduce the number of summaries. Carry singletons
	// forward locally rather than paying to summarize them again.
	for len(summaries) > 1 {
		groups, err := fitBatches(ctx, c.adapter, summaries, branchID, buildMergePrompt)
		if err != nil {
			return TokenAST{}, fmt.Errorf("size merge: %w", err)
		}
		if len(groups) == len(summaries) {
			return TokenAST{}, fmt.Errorf("cannot combine summaries: %w", modelhttp.ErrBudgetExceeded)
		}
		next := make([]chunkSummary, 0, len(groups))
		for _, group := range groups {
			if len(group) == 1 {
				next = append(next, group[0])
				continue
			}
			system, user := buildMergePrompt(group, branchID)
			ast, err := c.compactPass(ctx, system, user, sessionID, branchID, metrics)
			if err != nil {
				return TokenAST{}, fmt.Errorf("merge pass: %w", err)
			}
			count := 0
			for _, summary := range group {
				count += summary.EventCount
				ast.EventCoverage = append(ast.EventCoverage, summary.EventCoverage...)
			}
			ast.EventCoverage = deduplicateStrings(ast.EventCoverage)
			if len(groups) == 1 {
				return ast, nil
			}
			next = append(next, summarizeChunk(ast, group[0].ChunkIndex, count))
		}
		summaries = next
	}
	return TokenAST{}, ErrEmptyLeaf
}

func summarizeChunk(ast TokenAST, index, count int) chunkSummary {
	root := ast.Leaves[ast.RootID]
	cs := chunkSummary{
		ChunkIndex: index, EventCount: count, RootSummary: root.Summary,
		Tags: root.Tags, Importance: root.Importance, EventCoverage: ast.EventCoverage,
	}
	for _, leaf := range ast.GetLeavesByDepth(2) {
		cs.Sections = append(cs.Sections, sectionSummary{
			ID: leaf.ID, Summary: leaf.Summary, Importance: leaf.Importance, Tags: leaf.Tags,
		})
	}
	return cs
}

// chunkSummary is a compact representation of one chunk's output for the merge pass.
type chunkSummary struct {
	ChunkIndex    int              `json:"chunk_index"`
	EventCount    int              `json:"event_count"`
	RootSummary   string           `json:"root_summary"`
	Tags          []string         `json:"tags,omitempty"`
	Importance    float64          `json:"importance"`
	EventCoverage []string         `json:"event_coverage"`
	Sections      []sectionSummary `json:"sections,omitempty"`
}

type sectionSummary struct {
	ID         string   `json:"id"`
	Summary    string   `json:"summary"`
	Importance float64  `json:"importance"`
	Tags       []string `json:"tags,omitempty"`
}

// buildMergePrompt creates the Gemini prompt for the merge pass.
// The merge pass takes chunk summaries and synthesizes a single root AST.
func buildMergePrompt(summaries []chunkSummary, branchID string) (systemPrompt, userPrompt string) {
	systemPrompt = `You are a conversation merge compactor. You receive summaries from multiple
compaction chunks of a single conversation. Your job is to synthesize them into
one unified MemoryLeaflet AST.

Rules:
1. Merge thematic clusters across chunks where topics overlap
2. Preserve chronological ordering
3. Deduplicate repeated themes
4. The root must cover ALL chunks — nothing can be lost
5. Summaries must capture essence, not just concatenate
6. Every leaf needs an importance score (0.0–1.0)
7. Tags should be 1–3 word descriptors
8. The output must be valid JSON matching the schema exactly.`

	// Serialize chunk summaries
	summaryLines := make([]string, 0, len(summaries))
	for _, cs := range summaries {
		line := fmt.Sprintf("Chunk %d (%d events): %s", cs.ChunkIndex, cs.EventCount, cs.RootSummary)
		if len(cs.Sections) > 0 {
			line += "\nSections:"
			for _, sec := range cs.Sections {
				line += fmt.Sprintf("\n  - %s (importance: %.1f): %s", sec.ID, sec.Importance, sec.Summary)
			}
		}
		if len(cs.Tags) > 0 {
			line += fmt.Sprintf("\nTags: %v", cs.Tags)
		}
		summaryLines = append(summaryLines, line)
	}
	summaryBlock := fmt.Sprintf("%s\n---\n", joinLines(summaryLines))

	userPrompt = fmt.Sprintf(`Branch: %s
Chunk summaries to merge (%d chunks):

%s

---

OUTPUT FORMAT (MANDATORY):
Return JSON matching this structure:
{
  "root": {
    "id": "root-0",
    "kind": "root",
    "summary": "...",
    "importance": 1.0,
    "children": [...]
  },
  "summary": "Unified distillation across all chunks",
  "metrics": {
    "themes_identified": N,
    "events_processed": N,
    "compression_ratio": 0.N,
    "confidence_score": 0.N
  }
}

Remember: Close with }`, branchID, len(summaries), summaryBlock)

	return systemPrompt, userPrompt
}

func joinLines(lines []string) string {
	result := ""
	for i, line := range lines {
		if i > 0 {
			result += "\n\n"
		}
		result += line
	}
	return result
}

// --- Mock compactor for testing ---

// MockCompactor implements Compactor for tests. Returns a fixed AST.
type MockCompactor struct {
	FixedAST *TokenAST
}

func (m *MockCompactor) Name() string { return "mock" }

func (m *MockCompactor) CompactContext(ctx context.Context, req CompactRequest) (CompactResponse, error) {
	if len(req.Events) == 0 {
		return CompactResponse{}, ErrEmptyLeaf
	}
	if m.FixedAST != nil {
		rawAST, _ := json.Marshal(m.FixedAST)
		return CompactResponse{
			AST:    *m.FixedAST,
			RawAST: rawAST,
			Metrics: CompactMetrics{
				InputEvents: len(req.Events),
			},
		}, nil
	}

	// Default: build a minimal AST from the events
	leaves := make(map[string]MemoryLeaf)
	var childIDs []string

	for i, e := range req.Events {
		leafID := fmt.Sprintf("leaf-%d", i)
		text := ""
		if e.Meta != nil {
			if t, ok := e.Meta["text"].(string); ok {
				text = t
			}
		}
		leaves[leafID] = MemoryLeaf{
			ID:         leafID,
			Kind:       LeafKindEvent,
			Depth:      0,
			ParentID:   "cluster-0",
			Summary:    truncate(text, 128),
			EventRefs:  []string{e.ID},
			Importance: 0.5,
			Timestamp:  e.TS.Format(time.RFC3339),
		}
		childIDs = append(childIDs, leafID)
	}

	leaves["cluster-0"] = MemoryLeaf{
		ID:         "cluster-0",
		Kind:       LeafKindCluster,
		Depth:      1,
		ParentID:   "section-0",
		ChildIDs:   childIDs,
		Summary:    fmt.Sprintf("%d events grouped", len(req.Events)),
		Importance: 0.7,
	}
	leaves["section-0"] = MemoryLeaf{
		ID:         "section-0",
		Kind:       LeafKindSection,
		Depth:      2,
		ParentID:   "root-0",
		ChildIDs:   []string{"cluster-0"},
		Summary:    "Main conversation section",
		Importance: 0.8,
	}
	leaves["root-0"] = MemoryLeaf{
		ID:         "root-0",
		Kind:       LeafKindRoot,
		Depth:      3,
		ChildIDs:   []string{"section-0"},
		Summary:    "Conversation root",
		Importance: 1.0,
	}

	ast := TokenAST{
		SessionID:   req.SessionID,
		BranchID:    req.BranchID,
		CompactedAt: time.Now().UTC().Format(time.RFC3339),
		ModelUsed:   "mock",
		RootID:      "root-0",
		Leaves:      leaves,
	}
	for _, e := range req.Events {
		ast.EventCoverage = append(ast.EventCoverage, e.ID)
	}

	rawAST, _ := json.Marshal(ast)
	return CompactResponse{
		AST:    ast,
		RawAST: rawAST,
		Metrics: CompactMetrics{
			InputEvents: len(req.Events),
			OutputBytes: len(rawAST),
		},
	}, nil
}
