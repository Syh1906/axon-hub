package orchestrator

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestRequestImageOptimizationPreservesPassThroughAndStoredAttempt(t *testing.T) {
	ctx, client := setupTest(t)
	channel := createTestChannel(t, ctx, client)
	channel.Settings = &objects.ChannelSettings{PassThroughBody: new(true)}
	executor := &sequenceExecutor{steps: []executorStep{{resp: healthGateResponse()}}}
	processCtx, processor, _ := healthGateOrchestratorFixture(t, ctx, client, executor, channel)
	var original bytes.Buffer
	require.NoError(t, (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&original, image.NewNRGBA(image.Rect(0, 0, 256, 256))))
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(original.Bytes())
	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":[{"type":"text","text":"keep exactly"},{"type":"image_url","image_url":{"url":"` + url + `"}}]}],"stream":false,"provider_option":{"keep":true}}`)
	_, err := processor.Process(processCtx, &httpclient.Request{Method: http.MethodPost, Headers: http.Header{"Content-Type": {"application/json"}}, Body: body})
	require.NoError(t, err)
	require.Len(t, executor.requests, 1)
	sent := executor.requests[0]
	require.Less(t, len(sent.Body), len(body))
	require.True(t, gjson.GetBytes(sent.Body, "provider_option.keep").Bool())
	require.Equal(t, "keep exactly", gjson.GetBytes(sent.Body, "messages.0.content.0.text").String())
	execution := client.RequestExecution.Query().OnlyX(ctx)
	require.Equal(t, int64(len(sent.Body)), gjson.GetBytes(execution.RequestBody, "_axon_payload.size").Int())
	require.True(t, execution.PassThroughApplied)
	require.NotNil(t, sent.TransportTrace)

	// Enable the trial for the same production entry point.
	processor.RequestService.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{
		Directory: t.TempDir(), CachedImagesOnlyChannels: []int{channel.ID},
	})
	// The first call warmed the original image; use a different PNG for a cold miss.
	var fresh bytes.Buffer
	require.NoError(t, (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&fresh, image.NewNRGBA(image.Rect(0, 0, 257, 256))))
	freshURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(fresh.Bytes())
	nextBody := bytes.Replace(body, []byte(url), []byte(freshURL), 1)
	executor.steps = append(executor.steps, executorStep{resp: healthGateResponse()})
	_, err = processor.Process(processCtx, &httpclient.Request{Method: http.MethodPost, Headers: http.Header{"Content-Type": {"application/json"}}, Body: nextBody})
	require.NoError(t, err)
	require.Len(t, executor.requests, 2)
	require.True(t, bytes.Contains(executor.requests[1].Body, []byte(freshURL)))
	require.True(t, gjson.Get(executor.requests[1].Metadata[optimizationMetadataKey], "cached_only").Bool())
}

func TestRequestImageOptimizerSkipsImageEditingAndOpaqueBodies(t *testing.T) {
	state := &PersistenceState{Request: &ent.Request{ProjectID: 1}, RequestService: &biz.RequestService{}}
	middleware := optimizeRequestTransport(&PersistentOutboundTransformer{state: state})
	body := []byte(`{"image":"signed-original","mask":"keep-mask"}`)
	request := &httpclient.Request{APIFormat: string(llm.APIFormatOpenAIImageEdit), Body: body}
	got, err := middleware.OnOutboundRawRequest(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, body, got.Body)
	require.Empty(t, got.Metadata)
}

func TestUploadTimeoutRemainsGatewayFailure(t *testing.T) {
	err := classifyRequestFailure(context.Background(), pipeline.ErrRequestUploadTimeout)
	info := ExtractErrorInfo(err)
	require.Equal(t, "upstream_upload_timeout", info.Failure.Code)
	require.Equal(t, "structured_error", info.Failure.Source)
	require.Equal(t, 504, *info.StatusCode, "structured gateway status is distinguished by source")
}

func TestImageOptimizationUpdatesRecoveredResponsesSnapshot(t *testing.T) {
	var original bytes.Buffer
	require.NoError(t, (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&original, image.NewNRGBA(image.Rect(0, 0, 256, 256))))
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(original.Bytes())
	body := []byte(`{"model":"model","input":[{"type":"function_call_output","call_id":"same","output":[{"type":"input_image","image_url":"` + url + `"}]}]}`)
	for _, native := range []bool{false, true} {
		continuation := &responsesContinuation{complete: true, retain: true, effective: body, snapshotBody: body}
		if native {
			continuation.lane = shared.NewResponsesLane("fixture", shared.NewResponsesBudget(8<<20))
		}
		state := &PersistenceState{
			Request:               &ent.Request{ProjectID: 1},
			RequestService:        &biz.RequestService{},
			ResponsesContinuation: continuation,
			CurrentCandidate:      &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: 1}}},
		}
		request := &httpclient.Request{APIFormat: string(llm.APIFormatOpenAIResponse), Body: body, JSONBody: body}
		got, err := optimizeRequestTransport(&PersistentOutboundTransformer{state: state}).OnOutboundRawRequest(context.Background(), request)
		require.NoError(t, err)
		require.Less(t, len(got.Body), len(body))
		require.Equal(t, got.Body, got.JSONBody)
		require.Equal(t, got.Body, continuation.effective)
		require.Equal(t, got.Body, continuation.snapshotBody)
		if native {
			require.Len(t, continuation.input, 1)
			require.Equal(t, gjson.GetBytes(got.Body, "input.0").Raw, string(continuation.input[0]))
		} else {
			require.Empty(t, continuation.input)
		}
	}
}

func TestProtocolWorkUsesModelFromFinalBody(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"model":"upstream-a"}`, "upstream-a"},
		{`{"model":"upstream-b"}`, "upstream-b"},
		{`{"contents":[]}`, "mapped-model"},
	} {
		_, clock := contexts.WithRequestClock(t.Context(), time.Now())
		trace := new(httpclient.TransportTrace)
		state := &PersistenceState{
			Request: &ent.Request{}, RequestExec: &ent.RequestExecution{ID: 1, Stream: true, ModelID: "mapped-model"},
			attemptClock: clock.AddAttempt(1, 20, trace),
		}
		request := &httpclient.Request{LearnHTTP1: true, TransportTrace: trace, Body: []byte(tc.body)}
		state.observeProtocolWork(clock, request)
		require.Equal(t, tc.want, request.ProtocolWork.Model)
		require.Equal(t, "mapped-model", state.RequestExec.ModelID)
	}
}

func TestTransportFailureIsLoggedAfterHTTP200(t *testing.T) {
	logger := log.GetGlobalLogger()
	previous := *logger
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() { *logger = previous })
	type captureKey struct{}
	ctx := context.WithValue(context.Background(), captureKey{}, true)
	count := 0
	logger.AddHook(log.HookFunc(func(logCtx context.Context, message string, fields ...log.Field) []log.Field {
		if message == "上游请求分段计时" && logCtx.Value(captureKey{}) == true {
			count++
		}
		return fields
	}))
	for _, semanticFailure := range []bool{false, true} {
		count = 0
		state := &PersistenceState{ExecutionTransport: &executionTransport{bytes: 128}}
		middleware := &persistRequestExecutionMiddleware{outbound: &PersistentOutboundTransformer{state: state}}
		// With no RequestExec this exercises the same response/error ordering
		// without adding persistence dependencies to a diagnostic assertion.
		if semanticFailure {
			state.ResponseTerminalError = errors.New("provider failed")
		}
		_, err := middleware.OnOutboundRawResponse(ctx, &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{}`)})
		require.NoError(t, err)
		if !semanticFailure {
			require.Zero(t, count, "successful small bodies stay quiet at info")
			state.ExecutionTransport.record(ctx, nil, llm.ErrStreamIncomplete)
		}
		state.ExecutionTransport.record(ctx, nil, llm.ErrStreamIncomplete)
		state.ExecutionTransport.record(ctx, nil, nil)
		require.Equal(t, 1, count, "a later failure must still produce one info diagnostic")
	}
}

func TestTransportDeadlineRequiresFailedAttemptCause(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	deadline, _ := ctx.Deadline()
	transformer, err := responses.NewOutboundTransformer("https://example.test", "fixture")
	require.NoError(t, err)
	for _, terminalFirst := range []bool{true, false} {
		transport := &executionTransport{trace: new(httpclient.TransportTrace)}
		s := &OutboundPersistentStream{
			ctx: ctx, stream: &continuationBudgetStream{}, transport: transport,
			transformer: transformer, state: new(PersistenceState),
		}
		if !terminalFirst {
			s.outcome.observeContextError(ctx.Err())
		}
		s.outcome.observeTerminal(streamTerminalFailed)
		require.NoError(t, s.finalizeClose())
		timeout := transport.trace.Snapshot().Timeout
		if terminalFirst {
			require.Nil(t, timeout)
		} else {
			require.NotNil(t, timeout)
			require.Equal(t, "request_deadline", timeout.Timer)
			require.Equal(t, deadline, timeout.At)
		}
	}
	state := &PersistenceState{ExecutionTransport: &executionTransport{trace: new(httpclient.TransportTrace)}}
	m := &persistRequestExecutionMiddleware{outbound: &PersistentOutboundTransformer{state: state}}
	_, err = m.OnOutboundRawResponse(ctx, &httpclient.Response{StatusCode: http.StatusBadRequest})
	require.NoError(t, err)
	require.Nil(t, state.ExecutionTransport.trace.Snapshot().Timeout)
}

func TestSlowSuccessfulUploadIsLoggedWithoutBody(t *testing.T) {
	logger := log.GetGlobalLogger()
	previous := *logger
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() { *logger = previous })
	type captureKey struct{}
	ctx := context.WithValue(context.Background(), captureKey{}, true)
	count := 0
	logger.AddHook(log.HookFunc(func(logCtx context.Context, message string, fields ...log.Field) []log.Field {
		if message == "上游请求分段计时" && logCtx.Value(captureKey{}) == true {
			count++
			for _, field := range fields {
				require.NotContains(t, []string{"body", "headers", "credentials"}, field.Key)
			}
		}
		return fields
	}))
	request := &httpclient.Request{TransportTrace: new(httpclient.TransportTrace)}
	now := time.Now()
	request.ReportHTTPProgress(httpclient.TransportConnected, now)
	request.ReportHTTPProgress(httpclient.TransportUploaded, now.Add(3*time.Second))
	record := &executionTransport{trace: request.TransportTrace, bytes: 128 << 10}
	record.record(ctx, nil, nil)
	record.record(ctx, nil, nil)
	require.Equal(t, 1, count)
}
