package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Process executes the non-streaming LLM pipeline
// Steps: outbound transform -> HTTP request -> outbound response transform -> inbound response transform.
func (p *pipeline) notStream(
	ctx context.Context,
	executor Executor,
	request *httpclient.Request,
) (*httpclient.Response, error) {
	httpResp, err := executor.Do(ctx, request)
	// A video creation can allocate a paid task even when the reply is lost,
	// or when decoding a successful reply fails later in this pipeline.
	if request.IsVideoCreate() {
		httpErr, rejected := errors.AsType[*httpclient.Error](err)
		if errors.Is(err, httpclient.ErrRequestMayHaveExecuted) ||
			!errors.Is(err, httpclient.ErrRequestNotSent) && (!rejected || !llm.VideoCreateRejected(httpErr.StatusCode)) {
			request.OnReplayUnsafe()
		}
	}
	if err != nil {
		err = requestTimeoutCause(ctx, err)
		// Apply error response middlewares
		p.applyRawErrorResponseMiddlewares(ctx, err)

		if httpclient.IsLocalWebSocketRejection(err) {
			return nil, err
		}
		if errors.Is(err, shared.ErrUpstreamContinuationRejected) {
			return nil, WrapUpstreamError(err)
		}
		if errors.Is(err, shared.ErrResponsesContinuationUnavailable) && errors.Is(err, httpclient.ErrRequestNotSent) {
			return nil, err
		}

		if httpErr, ok := errors.AsType[*httpclient.Error](err); ok {
			return nil, p.transformDispatchError(ctx, httpErr, err)
		}

		return nil, WrapUpstreamError(fmt.Errorf("failed to do request: %w", err))
	}

	// Apply raw response middlewares
	httpResp, err = p.applyRawResponseMiddlewares(ctx, httpResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply raw response middlewares: %w", err)
	}
	responseHeaders := httpclient.MergeForwardResponseHeaders(nil, httpResp.Headers)

	llmResp, err := p.Outbound.TransformResponse(ctx, httpResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, WrapUpstreamError(fmt.Errorf("failed to transform response: %w", err))
	}

	// Apply LLM response middlewares
	llmResp, err = p.applyLlmResponseMiddlewares(ctx, llmResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply llm response middlewares: %w", err)
	}

	if p.nextRound != nil {
		more, err := p.nextRound(ctx, httpResp, llmResp)
		if err != nil {
			return nil, err
		}
		if more {
			p.continuing = true
			return nil, nil
		}
	}
	// An explicit failed terminal is the result, not a missing response.
	if p.emptyResponseDetection && !hasResponseContent(llmResp) &&
		(llmResp == nil || llmResp.Error == nil || llmResp.Error.Detail.Code != "previous_response_not_found") {
		p.applyRawErrorResponseMiddlewares(ctx, ErrEmptyResponse)

		return nil, ErrEmptyResponse
	}

	if !p.media {
		slog.DebugContext(ctx, "LLM response", slog.Any("response", llmResp))
	}

	llmResp = withTransformerMetadata(request.TransformerMetadata, llmResp)
	finalResp, err := p.Inbound.TransformResponse(ctx, llmResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to transform final response: %w", err)
	}
	preserveCodexTurnStateHeader(finalResp, httpResp)

	// Apply inbound raw response middlewares after final response transformation
	finalResp, err = p.applyInboundRawResponseMiddlewares(ctx, finalResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply inbound raw response middlewares: %w", err)
	}
	finalResp.Headers = httpclient.MergeForwardResponseHeaders(finalResp.Headers, responseHeaders)

	return finalResp, nil
}

func (p *pipeline) autoAggregateStream(
	ctx context.Context,
	executor Executor,
	request *httpclient.Request,
) (*httpclient.Response, error) {
	inboundStream, err := p.stream(ctx, executor, request, 0)
	if err != nil {
		return nil, err
	}
	defer inboundStream.Close()
	upstreamHeaders := httpclient.GetResponseHeaders(inboundStream)

	chunks := make([]*httpclient.StreamEvent, 0, 8)
	for inboundStream.Next() {
		event := inboundStream.Current()
		if event != nil {
			chunks = append(chunks, event)
		}
	}

	if err := inboundStream.Err(); err != nil {
		return nil, p.streamReadError(ctx, request, err)
	}

	if len(chunks) == 0 {
		return nil, p.streamReadError(ctx, request, ErrEmptyStreamChunks)
	}

	body, _, err := p.Inbound.AggregateStreamChunks(ctx, chunks)
	if err != nil {
		return nil, p.streamReadError(ctx, request, err)
	}

	if len(body) == 0 {
		return nil, p.streamReadError(ctx, request, ErrEmptyAggregatedBody)
	}

	responseHeaders := http.Header{
		"Content-Type":  []string{"application/json"},
		"Cache-Control": []string{"no-cache"},
	}
	responseHeaders = httpclient.MergeForwardResponseHeaders(responseHeaders, upstreamHeaders)
	for _, chunk := range chunks {
		if chunk == nil {
			continue
		}
		if value := chunk.Headers.Get("X-Codex-Turn-State"); value != "" {
			responseHeaders.Set("X-Codex-Turn-State", value)
			break
		}
	}

	resp := &httpclient.Response{
		StatusCode: http.StatusOK,
		Headers:    responseHeaders,
		Body:       body,
	}

	resp, err = p.applyInboundRawResponseMiddlewares(ctx, resp)
	if err != nil {
		err = p.streamReadError(ctx, request, err)
		return nil, fmt.Errorf("failed to apply inbound raw response middlewares: %w", err)
	}
	resp.Headers = httpclient.MergeForwardResponseHeaders(resp.Headers, responseHeaders)
	if observer, ok := inboundStream.(streams.DeliveryAcknowledger); ok {
		observer.AcknowledgeDelivery()
	}

	return resp, nil
}

func preserveCodexTurnStateHeader(dst, src *httpclient.Response) {
	if dst == nil || src == nil {
		return
	}
	if value := src.Headers.Get("X-Codex-Turn-State"); value != "" {
		if dst.Headers == nil {
			dst.Headers = make(http.Header)
		}
		dst.Headers.Set("X-Codex-Turn-State", value)
	}
}
