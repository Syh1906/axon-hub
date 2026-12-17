package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

// TransformStream transforms the unified stream response format to Gemini HTTP response stream.
// Gemini's stream format is a stream of GenerateContentResponse.
func (t *InboundTransformer) TransformStream(
	ctx context.Context,
	llmStream streams.Stream[*llm.Response],
) (streams.Stream[*httpclient.StreamEvent], error) {
	return &geminiInboundStream{
		ctx:                          ctx,
		source:                       llmStream,
		pendingToolCallsByC:          make(map[int]map[int]*toolCallAgg),
		pendingReasoningSignatureByC: make(map[int]*string),
	}, nil
}

type toolCallAgg struct {
	id                  string
	typ                 string
	name                string
	arguments           string
	transformerMetadata map[string]any
}

// geminiInboundStream is a stateful transformer that aggregates tool call deltas.
// Gemini clients expect each streamed functionCall part to contain a complete args object,
// but OpenAI/Anthropic-compatible streams may send partial tool call deltas.
//
//nolint:containedctx // Checked.
type geminiInboundStream struct {
	ctx    context.Context
	source streams.Stream[*llm.Response]

	current *httpclient.StreamEvent
	err     error

	// choiceIndex -> toolCallIndex -> aggregator
	pendingToolCallsByC map[int]map[int]*toolCallAgg
	// choiceIndex -> last seen reasoning signature delta (may arrive as a standalone chunk)
	pendingReasoningSignatureByC map[int]*string
}

func (s *geminiInboundStream) Next() bool {
	if s.err != nil {
		return false
	}

	for s.source.Next() {
		chunk := s.source.Current()

		event, err := s.transformChunk(chunk)
		if err != nil {
			s.err = err
			return false
		}

		if event == nil {
			continue
		}

		s.current = event

		return true
	}

	if err := s.source.Err(); err != nil {
		s.err = err
	}

	return false
}

func (s *geminiInboundStream) Current() *httpclient.StreamEvent {
	return s.current
}

func (s *geminiInboundStream) Err() error {
	if s.err != nil {
		return s.err
	}

	return s.source.Err()
}

func (s *geminiInboundStream) Close() error {
	return s.source.Close()
}

func (s *geminiInboundStream) transformChunk(chunk *llm.Response) (*httpclient.StreamEvent, error) {
	if chunk == nil || chunk.Object == "[DONE]" {
		return nil, nil
	}

	out := *chunk
	out.Choices = make([]llm.Choice, 0, len(chunk.Choices))
	for _, choice := range chunk.Choices {
		if choice.FinishReason != nil && *choice.FinishReason == "" {
			choice.FinishReason = nil
		}
		var msg llm.Message
		if choice.Delta != nil {
			msg = *choice.Delta
		} else if choice.Message != nil {
			msg = *choice.Message
		}

		flush := choice.FinishReason != nil && *choice.FinishReason == "tool_calls"
		calls, err := s.collectToolCalls(choice.Index, msg.ToolCalls, flush)
		if err != nil {
			return nil, err
		}
		msg.ToolCalls = calls

		// 原生签名保留在原分片。其他协议的独立签名等到有内容可附加或候选结束时再发送。
		if msg.ReasoningSignature != nil && *msg.ReasoningSignature != "" {
			s.pendingReasoningSignatureByC[choice.Index] = msg.ReasoningSignature
		}
		hasParts := len(msg.GeminiParts) > 0 || len(calls) > 0 || len(msg.Content.MultipleContent) > 0 ||
			(msg.Content.Content != nil && *msg.Content.Content != "") ||
			(msg.ReasoningContent != nil && *msg.ReasoningContent != "") || msg.Refusal != ""
		if hasParts || choice.FinishReason != nil {
			msg.ReasoningSignature = s.pendingReasoningSignatureByC[choice.Index]
			delete(s.pendingReasoningSignatureByC, choice.Index)
		} else {
			msg.ReasoningSignature = nil
			if len(msg.Annotations) == 0 && choice.TransformerMetadata[TransformerMetadataKeyGroundingMetadata] == nil &&
				choice.TransformerMetadata[citationMetadataKey] == nil && chunk.Usage == nil {
				continue
			}
		}

		hasMessage := choice.Delta != nil || choice.Message != nil
		choice.Message, choice.Delta = nil, nil
		if hasParts || msg.ReasoningSignature != nil || len(msg.Annotations) > 0 || (hasMessage && choice.FinishReason != nil) {
			choice.Delta = &msg
		}
		out.Choices = append(out.Choices, choice)
	}
	if len(chunk.Choices) > 0 && len(out.Choices) == 0 {
		return nil, nil
	}
	return (&InboundTransformer{}).TransformStreamChunk(s.ctx, &out)
}

func (s *geminiInboundStream) collectToolCalls(choiceIndex int, deltas []llm.ToolCall, flush bool) ([]llm.ToolCall, error) {
	pendingByIndex := s.pendingToolCallsByC[choiceIndex]
	if len(deltas) == 0 && (!flush || len(pendingByIndex) == 0) {
		return nil, nil
	}
	if pendingByIndex == nil {
		pendingByIndex = make(map[int]*toolCallAgg)
		s.pendingToolCallsByC[choiceIndex] = pendingByIndex
	}

	for _, tc := range deltas {
		idx := tc.Index

		agg, ok := pendingByIndex[idx]
		if !ok {
			// Responses 在参数发完后仍会发送完成通知。没有调用标识、名称或参数的分片不能单独开始一次调用。
			if tc.ID == "" && tc.Type == "" && tc.Function.Name == "" && strings.TrimSpace(tc.Function.Arguments) == "" {
				continue
			}
			agg = &toolCallAgg{}
			pendingByIndex[idx] = agg
		}

		if tc.ID != "" {
			agg.id = tc.ID
		}

		if tc.Type != "" {
			agg.typ = tc.Type
		}

		if tc.Function.Name != "" {
			agg.name = tc.Function.Name
		}

		if tc.Function.Arguments != "" {
			agg.arguments += tc.Function.Arguments
		}

		if tc.TransformerMetadata != nil {
			if agg.transformerMetadata == nil {
				agg.transformerMetadata = map[string]any{}
			}

			maps.Copy(agg.transformerMetadata, tc.TransformerMetadata)
		}
	}

	var completed []llm.ToolCall
	for _, idx := range slices.Sorted(maps.Keys(pendingByIndex)) {
		agg := pendingByIndex[idx]
		args := strings.TrimSpace(agg.arguments)
		if args == "" {
			if !flush {
				continue
			}
			args = "{}"
		} else if args[0] != '{' || !json.Valid([]byte(args)) {
			if flush {
				return nil, fmt.Errorf("invalid tool call arguments for choice %d, tool call index %d", choiceIndex, idx)
			}
			continue
		}
		if agg.name == "" {
			if flush {
				return nil, fmt.Errorf("missing tool name for choice %d, tool call index %d", choiceIndex, idx)
			}
			continue
		}
		completed = append(completed, llm.ToolCall{
			ID: agg.id, Type: agg.typ, Index: idx,
			Function:            llm.FunctionCall{Name: agg.name, Arguments: args},
			TransformerMetadata: agg.transformerMetadata,
		})
		delete(pendingByIndex, idx)
	}
	return completed, nil
}

// TransformStreamChunk transforms a single unified Response chunk to Gemini StreamEvent.
func (t *InboundTransformer) TransformStreamChunk(
	ctx context.Context,
	chatResp *llm.Response,
) (*httpclient.StreamEvent, error) {
	if chatResp == nil {
		return nil, nil
	}

	// Handle [DONE] marker
	if chatResp.Object == "[DONE]" {
		// Gemini doesn't use [DONE] marker, but we can return an nil to signal the end of the stream.
		//nolint:nilnil // Checked.
		return nil, nil
	}

	// Convert to Gemini response format (streaming)
	geminiResp := convertLLMToGeminiResponse(chatResp, true)

	eventData, err := json.Marshal(geminiResp)
	if err != nil {
		return nil, err
	}

	return &httpclient.StreamEvent{
		Data: eventData,
	}, nil
}

// AggregateStreamChunks aggregates streaming chunks into a complete response body in Gemini format.
func (t *InboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return AggregateStreamChunks(ctx, chunks)
}

func (t *InboundTransformer) NewStreamAggregation(_ *httpclient.Request) transformer.StreamAggregation {
	return NewStreamAggregation()
}
