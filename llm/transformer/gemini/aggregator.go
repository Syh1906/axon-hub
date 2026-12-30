package gemini

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// candidateAggregator is a helper struct to aggregate data for each candidate.
type candidateAggregator struct {
	index             int64
	parts             []*Part
	text              strings.Builder
	textPart          *Part
	finishReason      string
	groundingMetadata *GroundingMetadata
	groundingIndices  []int32
	citationMetadata  *CitationMetadata
}

func mergeCitations(dst, incoming []*Citation) []*Citation {
	for _, c := range incoming {
		if c != nil && !slices.ContainsFunc(dst, func(existing *Citation) bool { return *existing == *c }) {
			dst = append(dst, c)
		}
	}
	return dst
}

// AggregateStreamChunks aggregates Gemini streaming response chunks into a complete response.
// The output is always in Gemini format.
func AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	a := NewStreamAggregation()
	for _, ev := range chunks {
		a.Add(ctx, ev)
	}
	return a.Result()
}

type GeminiAggregation struct {
	seen                     bool
	usage                    *UsageMetadata
	cachedTokensReported     bool
	responseID, modelVersion string
	candidateAggs            map[int64]*candidateAggregator
}

func NewStreamAggregation() *GeminiAggregation {
	return &GeminiAggregation{candidateAggs: make(map[int64]*candidateAggregator)}
}
func (a *GeminiAggregation) Add(ctx context.Context, chunk *httpclient.StreamEvent) {

	// Skip empty or [DONE] events
	if chunk == nil || len(chunk.Data) == 0 || string(chunk.Data) == "[DONE]" {
		return
	}

	var geminiResp GenerateContentResponse
	if err := json.Unmarshal(chunk.Data, &geminiResp); err != nil {
		return
	}

	// Capture response ID and model version
	if a.responseID == "" && geminiResp.ResponseID != "" {
		a.responseID = geminiResp.ResponseID
	}

	if a.modelVersion == "" && geminiResp.ModelVersion != "" {
		a.modelVersion = geminiResp.ModelVersion
	}

	// Process each candidate
	for _, candidate := range geminiResp.Candidates {
		if candidate == nil {
			continue
		}

		candidateIndex := candidate.Index

		// Initialize candidate aggregator if it doesn't exist
		if _, ok := a.candidateAggs[candidateIndex]; !ok {
			a.candidateAggs[candidateIndex] = &candidateAggregator{
				index: candidateIndex,
			}
		}

		agg := a.candidateAggs[candidateIndex]

		// Process content parts
		if candidate.Content != nil {
			agg.appendParts(candidate.Content.Parts)
		}

		// Capture finish reason
		if candidate.FinishReason != "" && candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
			agg.finishReason = candidate.FinishReason
		}

		if candidate.GroundingMetadata != nil {
			agg.addGrounding(candidate.GroundingMetadata)
		}
		if cm := candidate.CitationMetadata; cm != nil {
			if agg.citationMetadata == nil {
				agg.citationMetadata = &CitationMetadata{}
			}
			dst := agg.citationMetadata
			dst.CitationSources = mergeCitations(dst.CitationSources, cm.CitationSources)
			dst.Citations = mergeCitations(dst.Citations, cm.Citations)
		}
	}

	// Extract usage information if present
	if geminiResp.UsageMetadata != nil {
		a.usage = geminiResp.UsageMetadata
		a.cachedTokensReported = DetectCachedTokensReported(chunk.Data, "usageMetadata")
	}

	a.seen = true
}

func (a *GeminiAggregation) Result() ([]byte, llm.ResponseMeta, error) {

	// Build the final response in Gemini format
	if !a.seen {
		data, err := json.Marshal(&GenerateContentResponse{})
		return data, llm.ResponseMeta{}, err
	}

	data, meta, err := buildGeminiResponse(a.candidateAggs, a.responseID, a.modelVersion, a.usage)
	if err == nil && meta.Usage != nil {
		meta.Usage.CachedTokensReported = a.cachedTokensReported
	}
	return data, meta, err
}

// buildGeminiResponse builds a Gemini format response from aggregated data.
func buildGeminiResponse(
	candidateAggs map[int64]*candidateAggregator,
	responseID, modelVersion string,
	usage *UsageMetadata,
) ([]byte, llm.ResponseMeta, error) {
	candidates := make([]*Candidate, len(candidateAggs))
	completed := len(candidateAggs) > 0

	for i, index := range slices.Sorted(maps.Keys(candidateAggs)) {
		agg := candidateAggs[index]
		agg.flushText()
		var content *Content
		if len(agg.parts) > 0 {
			content = &Content{Role: "model", Parts: agg.parts}
		}
		if agg.finishReason == "" {
			completed = false
		}

		candidates[i] = &Candidate{
			Index:             agg.index,
			Content:           content,
			FinishReason:      agg.finishReason,
			CitationMetadata:  agg.citationMetadata,
			GroundingMetadata: agg.groundingMetadata,
		}
	}

	// Build the final response
	response := &GenerateContentResponse{
		ResponseID:    responseID,
		ModelVersion:  modelVersion,
		Candidates:    candidates,
		UsageMetadata: usage,
	}

	data, err := json.Marshal(response)
	if err != nil {
		return nil, llm.ResponseMeta{}, err
	}

	var llmUsage *llm.Usage
	if usage != nil {
		llmUsage = convertToLLMUsage(usage)
	}

	return data, llm.ResponseMeta{
		ID:        responseID,
		Usage:     llmUsage,
		Completed: completed,
	}, nil
}

func (a *candidateAggregator) addGrounding(in *GroundingMetadata) {
	if a.groundingMetadata == nil {
		a.groundingMetadata = in
		return
	}
	gm := a.groundingMetadata
	// 各帧的来源编号都从零开始。聚合后把编号映射到同一张表，后续独立引用沿用最近一帧的编号。
	if len(in.GroundingChunks) > 0 {
		a.groundingIndices = make([]int32, len(in.GroundingChunks))
		for i, chunk := range in.GroundingChunks {
			index := slices.IndexFunc(gm.GroundingChunks, func(old *GroundingChunk) bool { return reflect.DeepEqual(old, chunk) })
			if index < 0 {
				index = len(gm.GroundingChunks)
				gm.GroundingChunks = append(gm.GroundingChunks, chunk)
			}
			a.groundingIndices[i] = int32(index)
		}
	}
	for _, support := range in.GroundingSupports {
		if support == nil {
			continue
		}
		for i, index := range support.GroundingChunkIndices {
			if index >= 0 && int(index) < len(a.groundingIndices) {
				support.GroundingChunkIndices[i] = a.groundingIndices[index]
			}
		}
		if !slices.ContainsFunc(gm.GroundingSupports, func(old *GroundingSupport) bool { return reflect.DeepEqual(old, support) }) {
			gm.GroundingSupports = append(gm.GroundingSupports, support)
		}
	}
	if len(in.WebSearchQueries) > 0 {
		for _, query := range in.WebSearchQueries {
			if !slices.Contains(gm.WebSearchQueries, query) {
				gm.WebSearchQueries = append(gm.WebSearchQueries, query)
			}
		}
	}
	if in.SearchEntryPoint != nil {
		gm.SearchEntryPoint = in.SearchEntryPoint
	}
	if in.RetrievalMetadata != nil {
		gm.RetrievalMetadata = in.RetrievalMetadata
	}
}

func (a *candidateAggregator) flushText() {
	if a.textPart != nil {
		a.textPart.Text = a.text.String()
		a.textPart = nil
		a.text.Reset()
	}
}

func isPlainTextPart(part *Part) bool {
	return part.Text != "" && part.ThoughtSignature == "" && part.InlineData == nil && part.FileData == nil &&
		part.FunctionCall == nil && part.FunctionResponse == nil
}

func (a *candidateAggregator) appendParts(parts []*Part) {
	for i, part := range parts {
		if part == nil {
			continue
		}
		plainText := isPlainTextPart(part)
		// Merge only a continuation across chunk boundaries. Explicit parts in
		// one chunk and signed parts retain their own position and identity.
		if i == 0 && plainText && a.textPart != nil && a.textPart.Thought == part.Thought {
			a.text.WriteString(part.Text)
			continue
		}
		a.flushText()
		a.parts = append(a.parts, part)
		if plainText {
			a.textPart = part
			a.text.WriteString(part.Text)
		}
	}
}
