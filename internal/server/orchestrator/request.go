package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type persistRequestMiddleware struct {
	pipeline.DummyMiddleware

	inbound     *PersistentInboundTransformer
	llmResponse *llm.Response
}

func persistRequest(inbound *PersistentInboundTransformer) pipeline.Middleware {
	return &persistRequestMiddleware{
		inbound: inbound,
	}
}

// Keep response persistence in its existing reverse middleware order while
// registering the request before quota, permission, prompt and routing checks.
func registerRequest(inbound *PersistentInboundTransformer) pipeline.Middleware {
	return pipeline.OnLlmRequest("register-request", (&persistRequestMiddleware{inbound: inbound}).OnInboundLlmRequest)
}

func (m *persistRequestMiddleware) Name() string {
	return "persist-request"
}

func (m *persistRequestMiddleware) OnInboundLlmRequest(ctx context.Context, llmRequest *llm.Request) (*llm.Request, error) {
	if m.inbound.state.Request != nil {
		persistStart := time.Now()
		err := m.inbound.state.RequestService.FinalizeRequestMetadata(ctx, m.inbound.state.Request, llmRequest)
		m.inbound.state.PhaseTiming.addPersistRequest(time.Since(persistStart))
		return llmRequest, err
	}

	persistStart := time.Now()
	request, err := m.inbound.state.RequestService.CreateRequest(
		ctx,
		llmRequest,
		m.inbound.state.RawRequest,
		persistedRequestAPIFormat(ctx, llmRequest.APIFormat),
	)
	m.inbound.state.PhaseTiming.addPersistRequest(time.Since(persistStart))
	if err != nil {
		return nil, err
	}

	m.inbound.state.Request = request
	// Video submission creates an independent provider job. Disconnecting the
	// gateway after dispatch cannot confirm whether that job was accepted.
	if owner := streamLifecycleFromContext(ctx); owner != nil && llmRequest.RequestType != llm.RequestTypeVideo {
		owner.unregister = m.inbound.state.RequestService.TrackActiveRequest(request.ID, owner)
	}

	return llmRequest, nil
}

// persistedRequestAPIFormat distinguishes the downstream WebSocket protocol in
// request metadata without changing the Responses API format used by endpoint
// selection and transformers.
func persistedRequestAPIFormat(ctx context.Context, format llm.APIFormat) llm.APIFormat {
	if shared.IsResponsesWebSocket(ctx) && format == llm.APIFormatOpenAIResponse {
		return llm.APIFormatOpenAIResponseWebSocket
	}
	return format
}

func (m *persistRequestMiddleware) OnOutboundLlmResponse(ctx context.Context, llmResp *llm.Response) (*llm.Response, error) {
	state := m.inbound.state
	if state.Request == nil || llmResp == nil {
		return llmResp, nil
	}

	// Store LLM response locally for use in OnInboundRawResponse
	m.llmResponse = llmResp

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, time.Second*10)
	defer cancel()

	// Determine usage to log - unified in Response.Usage for all request types.
	usageToLog := llmResp.Usage
	if llmResp.Video != nil {
		if err := state.UsageLogService.BudgetService.RecordAsyncTask(persistCtx, state.RequestExec, llmResp.ID); err != nil {
			log.Error(persistCtx, "persist accepted video budget task", log.Cause(err))
			state.BudgetStop = &biz.BudgetDenied{Scope: "key", Reason: "accounting_unavailable"}
			return nil, state.BudgetStop
		}
		if llmResp.Video.Status != "succeeded" {
			return llmResp, nil
		}
	}
	m.injectUsageCost(ctx, llmResp)
	defer func() {
		if !state.budgetUnreserved && state.APIKey != nil && state.RequestExec != nil {
			if err := state.UsageLogService.BudgetService.EndAttempt(persistCtx, state.RequestExec.ID); err != nil {
				log.Error(persistCtx, "close completed budget attempt", log.Cause(err))
			}
		}
	}()
	// Counting is not inference usage; still release the shared admission attempt.
	if llmResp.RequestType == llm.RequestTypeTokenCount {
		return llmResp, state.settleTokenCountBudget(persistCtx)
	}
	if state.ResponseTerminalError != nil && usageToLog == nil {
		return llmResp, nil
	}

	_, err := state.UsageLogService.CreateUsageLogForAttempt(persistCtx, state.Request, state.RequestExec, usageToLog, state.budgetUnreserved)
	if err != nil {
		if state.video != nil {
			return nil, fmt.Errorf("record video round usage: %w", err)
		}
		log.Warn(persistCtx, "Failed to create usage log from request", log.Cause(err))
	}

	return llmResp, nil
}

func (m *persistRequestMiddleware) OnOutboundLlmStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	return &usageCostStream{
		stream: stream,
		inject: func(resp *llm.Response) {
			m.injectUsageCost(ctx, resp)
		},
	}, nil
}

func (m *persistRequestMiddleware) injectUsageCost(ctx context.Context, resp *llm.Response) {
	if resp == nil || resp.Usage == nil {
		return
	}

	state := m.inbound.state
	if state == nil || state.UsageLogService == nil || state.RequestExec == nil {
		return
	}

	if !state.settings().InjectUsageCost {
		return
	}

	state.UsageLogService.InjectUsageCost(ctx, state.RequestExec.ChannelID, state.RequestExec.ModelID, resp.Usage, state.RequestExec.CostSnapshot)
}

type usageCostStream struct {
	stream streams.Stream[*llm.Response]
	inject func(*llm.Response)
}

func (s *usageCostStream) Next() bool {
	return s.stream.Next()
}

func (s *usageCostStream) Current() *llm.Response {
	resp := s.stream.Current()
	s.inject(resp)

	return resp
}

func (s *usageCostStream) Err() error {
	return s.stream.Err()
}

func (s *usageCostStream) Close() error {
	return s.stream.Close()
}

func (m *persistRequestMiddleware) OnInboundRawResponse(ctx context.Context, httpResp *httpclient.Response) (*httpclient.Response, error) {
	state := m.inbound.state
	if state.Request == nil || httpResp == nil {
		return httpResp, nil
	}

	llmResp := m.llmResponse
	if owner := streamLifecycleFromContext(ctx); owner != nil {
		if err := owner.finishRequestControl(); err != nil {
			return nil, err
		}
	}
	if llmResp == nil {
		log.Warn(ctx, "LLM response not found in middleware, cannot update request completed status")
		return httpResp, nil
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, time.Second*10)
	defer cancel()

	metrics := state.Perf.LatencyMetrics()

	// Video generation is async: initial response contains provider task id, but task may not be completed.
	// Keep request in processing status and store provider task id in external_id.
	if llmResp.RequestType == llm.RequestTypeVideo {
		err := state.RequestService.UpdateRequestStatusExternalIDAndResponseBody(
			persistCtx,
			state.Request,
			request.StatusProcessing,
			llmResp.ID,
			httpResp.Body,
			metrics,
		)
		if err != nil {
			log.Warn(persistCtx, "Failed to update video request status to processing", log.Cause(err))
		}

		return httpResp, nil
	}

	// Speech (TTS) responses are binary audio. xjson.Marshal stores []byte verbatim, so raw
	// audio bytes would corrupt the JSON response_body column. Store a compact metadata
	// placeholder there and offload the audio payload to external storage (when configured),
	// mirroring how video artifacts are stored.
	if llmResp.RequestType == llm.RequestTypeSpeech {
		contentType := httpResp.Headers.Get("Content-Type")
		placeholder := audioSafeResponseBody(llm.RequestTypeSpeech, contentType, httpResp.Body)
		filename := audioFilenameForContentType(contentType)

		err := state.RequestService.UpdateRequestCompletedWithAudio(
			persistCtx,
			state.Request,
			llmResp.ID,
			placeholder,
			httpResp.Body,
			filename,
			metrics,
		)
		if err != nil {
			log.Warn(persistCtx, "Failed to update speech request status to completed", log.Cause(err))
		}

		publishRequestCompleted(persistCtx, state, llmResp.Usage, false, metrics)
		return httpResp, nil
	}

	// STT text/srt/vtt responses are non-JSON; wrap them so the JSON response_body column accepts them.
	respBody := audioSafeResponseBody(llmResp.RequestType, httpResp.Headers.Get("Content-Type"), httpResp.Body)
	if state.ResponseTerminalError != nil {
		status := request.StatusFailed
		if errors.Is(state.ResponseTerminalError, context.Canceled) {
			status = request.StatusCanceled
		}
		if err := state.RequestService.UpdateRequestStatusExternalIDAndResponseBody(persistCtx, state.Request, status, llmResp.ID, respBody, metrics); err != nil {
			log.Warn(persistCtx, "Failed to persist provider response outcome", log.Cause(err))
		}
		return httpResp, nil
	}

	err := state.RequestService.UpdateRequestFinalized(persistCtx, state.Request, request.StatusCompleted, llmResp.ID, respBody, metrics)
	if turn := geminiTurnFrom(ctx); err == nil && turn != nil && state.RequestExec != nil {
		turn.remember(state.RequestExec.ChannelID, respBody)
	}
	if err != nil {
		log.Warn(persistCtx, "Failed to update request status to completed", log.Cause(err))
	}

	publishRequestCompleted(persistCtx, state, llmResp.Usage, false, metrics)
	return httpResp, nil
}

// audioSafeResponseBody converts audio response bodies into JSON-safe payloads for persistence:
// binary TTS audio becomes a compact metadata placeholder, and non-JSON STT bodies (text/srt/vtt)
// are wrapped into a JSON object. Other request types are returned unchanged.
func audioSafeResponseBody(requestType llm.RequestType, contentType string, body []byte) []byte {
	switch requestType {
	case llm.RequestTypeSpeech:
		return fmt.Appendf(nil, `{"object":"audio.speech","content_type":%q,"bytes":%d}`, contentType, len(body))
	case llm.RequestTypeTranscription, llm.RequestTypeTranslation:
		// Prefer the declared Content-Type, consistent with the outbound response parsing:
		// a text/srt/vtt transcript may coincidentally be valid JSON (e.g. "true", "123")
		// and must still be wrapped. Only sniff when Content-Type is absent.
		isJSON := strings.Contains(strings.ToLower(contentType), "application/json")
		if !isJSON && contentType == "" {
			isJSON = json.Valid(body)
		}

		if isJSON {
			return body
		}

		wrapped, err := json.Marshal(map[string]string{
			"object":       "audio.transcription",
			"content_type": contentType,
			"text":         string(body),
		})
		if err != nil {
			return body
		}

		return wrapped
	default:
		return body
	}
}

// audioFilenameForContentType derives a storage filename (with extension) from the audio
// response Content-Type, defaulting to mp3.
func audioFilenameForContentType(contentType string) string {
	ext := "mp3"

	switch {
	case strings.Contains(contentType, "wav"):
		ext = "wav"
	case strings.Contains(contentType, "opus"):
		ext = "opus"
	case strings.Contains(contentType, "aac"):
		ext = "aac"
	case strings.Contains(contentType, "flac"):
		ext = "flac"
	case strings.Contains(contentType, "pcm"):
		ext = "pcm"
	case strings.Contains(contentType, "mpeg"), strings.Contains(contentType, "mp3"):
		ext = "mp3"
	}

	return "audio." + ext
}
