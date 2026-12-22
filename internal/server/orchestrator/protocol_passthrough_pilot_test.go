package orchestrator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

type pilotCaptureExecutor struct {
	mu           sync.Mutex
	requests     []*httpclient.Request
	failBaseURLs map[string]error
}

func (e *pilotCaptureExecutor) Do(_ context.Context, req *httpclient.Request) (*httpclient.Response, error) {
	e.mu.Lock()
	e.requests = append(e.requests, req)
	err := e.failBaseURLs[req.URL]
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if req.APIFormat == string(llm.APIFormatOpenAIResponse) {
		return &httpclient.Response{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": {"application/json"}},
			Body:       []byte(`{"id":"resp_pilot_1","object":"response","status":"completed","model":"upstream-pilot","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13}}`),
		}, nil
	}
	return &httpclient.Response{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       []byte(`{"id":"chatcmpl_pilot_1","object":"chat.completion","model":"upstream-pilot","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`),
	}, nil
}

func (e *pilotCaptureExecutor) DoStream(_ context.Context, _ *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return nil, errors.New("unexpected stream call")
}

func TestBillingTransactionRetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first executorStep
		retry bool
	}{
		{name: "truncated success", first: executorStep{resp: &httpclient.Response{
			StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"id":"first","choices":[`),
		}}},
		{name: "unknown delivery", first: executorStep{err: errors.New("connection lost while reading reply")}},
		{name: "gateway timeout", first: executorStep{err: &httpclient.Error{StatusCode: http.StatusGatewayTimeout}}},
		{name: "unsent", first: executorStep{err: httpclient.ErrRequestNotSent}, retry: true},
		{name: "rate limited", first: executorStep{err: &httpclient.Error{StatusCode: http.StatusTooManyRequests}}, retry: true},
		{name: "rejected before execution", first: executorStep{err: &httpclient.Error{StatusCode: http.StatusServiceUnavailable}}, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db := setupTest(t)
			channels := createTestChannels(t, ctx, db)
			exec := &sequenceExecutor{steps: []executorStep{tc.first, {resp: healthGateResponse()}}}
			ctx, processor, _ := healthGateOrchestratorFixture(t, ctx, db, exec, channels[:2]...)
			ctx = meterClientContext(ctx, db, false)
			req := buildTestRequest("gpt-4", "hello", false)
			req.Headers.Set(biz.BillingTransactionIDHeader, "tx-retry")
			result, err := processor.Process(ctx, req)
			if tc.retry {
				require.NoError(t, err)
				require.Len(t, exec.requests, 2)
				require.Equal(t, channels[1].ID, result.Route.ChannelID)
			} else {
				require.Len(t, exec.requests, 1)
				require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			}
		})
	}
}

func TestBillingTransactionLostResponseAfterUpload(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(lo.Ternary(stream, "stream", "buffered"), func(t *testing.T) {
			var received atomic.Int32
			var sentTransactionID atomic.Bool
			upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if len(r.Header.Values(biz.BillingTransactionIDHeader)) > 0 {
					sentTransactionID.Store(true)
				}
				if n, err := io.Copy(io.Discard, r.Body); err == nil && n > 0 {
					received.Add(1)
				}
				panic(http.ErrAbortHandler)
			}))
			defer upstream.Close()

			ctx, db := setupTest(t)
			channels := createTestChannels(t, ctx, db)[:2]
			for _, ch := range channels {
				ch.BaseURL = upstream.URL
			}
			ctx, processor, _ := healthGateOrchestratorFixture(t, ctx, db, httpclient.NewHttpClient(), channels...)
			ctx = meterClientContext(ctx, db, false)
			req := buildTestRequest("gpt-4", "hello", stream)
			req.Headers.Set(biz.BillingTransactionIDHeader, "tx-lost")
			_, err := processor.Process(ctx, req)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.EqualValues(t, 1, received.Load())
			require.False(t, sentTransactionID.Load(), "the provider must not receive the billing transaction header")
			key, ok := contexts.GetAPIKey(ctx)
			require.True(t, ok)
			receipt, err := processor.RequestService.GetBillingReceiptByCorrelationID(ctx, key.ID, "tx-lost")
			require.NoError(t, err)
			require.Equal(t, "tx-lost", receipt.CorrelationID)
			require.False(t, receipt.Confirmed)
		})
	}
}

func TestProtocolPassthroughPilot_NativePriorityCapabilityFilterAndThirdChannelFailover(t *testing.T) {
	t.Run("native chat and native responses preserve unknown params via passthrough body", func(t *testing.T) {
		executor := &pilotCaptureExecutor{}
		ctx, client := setupTest(t)

		chatChEnt := client.Channel.Create().
			SetType(channel.TypeOpenai).
			SetName("pilot-native-chat").
			SetStatus(channel.StatusEnabled).
			SetBaseURL("https://chat.pilot.example/v1").
			SetCredentials(objects.ChannelCredentials{APIKey: "chat-key"}).
			SetSupportedModels([]string{"pilot-model"}).
			SetDefaultTestModel("pilot-model").
			SetTags([]string{"pilot"}).
			SetSettings(&objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
				DisabledEndpoints: []string{
					string(llm.APIFormatOpenAIResponse),
					string(llm.APIFormatOpenAIResponseWebSocket),
				},
			}).
			SaveX(ctx)

		respChEnt := client.Channel.Create().
			SetType(channel.TypeOpenaiResponses).
			SetName("pilot-native-responses").
			SetStatus(channel.StatusEnabled).
			SetBaseURL("https://responses.pilot.example/v1").
			SetCredentials(objects.ChannelCredentials{APIKey: "resp-key"}).
			SetSupportedModels([]string{"pilot-model"}).
			SetDefaultTestModel("pilot-model").
			SetTags([]string{"pilot"}).
			SetSettings(&objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			}).
			SaveX(ctx)

		chatOut, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
			PlatformType:   openai.PlatformOpenAI,
			BaseURL:        chatChEnt.BaseURL,
			APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("chat-key")),
		})
		require.NoError(t, err)
		respOut, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
			BaseURL:        respChEnt.BaseURL,
			APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("resp-key")),
		})
		require.NoError(t, err)

		chatBiz := &biz.Channel{Channel: chatChEnt, Outbound: chatOut}
		respBiz := &biz.Channel{Channel: respChEnt, Outbound: respOut}

		// Capability filtering: Chat request with logprobs selects native Chat and excludes Responses-only channel.
		chatReq := &llm.Request{
			Model:       "pilot-model",
			APIFormat:   llm.APIFormatOpenAIChatCompletion,
			RequestType: llm.RequestTypeChat,
			Logprobs:    lo.ToPtr(true),
			TopLogprobs: lo.ToPtr(int64(2)),
		}
		chatFmt, chatRej := selectChannelAPIFormat(ctx, chatBiz, []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}}, chatReq, "pilot-model")
		require.Empty(t, chatRej)
		require.Equal(t, string(llm.APIFormatOpenAIChatCompletion), chatFmt)

		_, respRej := selectChannelAPIFormat(ctx, respBiz, []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}}, chatReq, "pilot-model")
		require.NotEmpty(t, respRej, "responses-only channel must be rejected when Chat request requires logprobs")
		require.Equal(t, "logprobs", llm.UnsupportedRequestFeature(chatReq, llm.APIFormatOpenAIResponse))

		// Verify unknown parameter passthrough on native Chat path.
		ctxChat, processorChat, _ := healthGateOrchestratorFixture(t, ctx, client, executor, chatChEnt)
		processorChat.Inbound = openai.NewInboundTransformer()
		processorChat.channelSelector = &staticChannelSelector{
			candidates: []*ChannelModelsCandidate{{
				Channel:   chatBiz,
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Models:    []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "upstream-pilot"}},
			}},
		}
		processorChat.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{chatBiz})

		rawChat := []byte(`{"model":"pilot-model","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":2,"x_pilot_unknown":{"flag":"keep-chat"}}`)
		_, err = processorChat.Process(ctxChat, &httpclient.Request{
			Method:    http.MethodPost,
			Headers:   http.Header{"Content-Type": {"application/json"}},
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
			Body:      rawChat,
		})
		require.NoError(t, err)
		require.Len(t, executor.requests, 1)
		require.Equal(t, "upstream-pilot", gjson.GetBytes(executor.requests[0].Body, "model").String())
		require.True(t, gjson.GetBytes(executor.requests[0].Body, "logprobs").Bool())
		require.Equal(t, "keep-chat", gjson.GetBytes(executor.requests[0].Body, "x_pilot_unknown.flag").String())

		// Verify unknown parameter passthrough on native Responses path using the same orchestrator instance.
		processorChat.Inbound = responses.NewInboundTransformer()
		processorChat.channelSelector = &staticChannelSelector{
			candidates: []*ChannelModelsCandidate{{
				Channel:   respBiz,
				APIFormat: string(llm.APIFormatOpenAIResponse),
				Models:    []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "upstream-pilot"}},
			}},
		}
		processorChat.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{chatBiz, respBiz})

		rawResp := []byte(`{"model":"pilot-model","input":"hi","x_pilot_unknown":{"flag":"keep-responses"}}`)
		_, err = processorChat.Process(ctxChat, &httpclient.Request{
			Method:    http.MethodPost,
			Headers:   http.Header{"Content-Type": {"application/json"}},
			APIFormat: string(llm.APIFormatOpenAIResponse),
			Body:      rawResp,
		})
		require.NoError(t, err)
		require.Len(t, executor.requests, 2)
		require.Equal(t, "upstream-pilot", gjson.GetBytes(executor.requests[1].Body, "model").String())
		require.Equal(t, "keep-responses", gjson.GetBytes(executor.requests[1].Body, "x_pilot_unknown.flag").String())

		// Verify end-to-end X-Billing-Transaction-Id persistence & read-only billing receipt lookup.
		projID, ok := contexts.GetProjectID(ctxChat)
		require.True(t, ok)
		userEnt := client.User.Create().
			SetEmail("pilot-receipt@example.com").
			SetPassword("hashed").
			SetFirstName("Pilot").
			SetLastName("User").
			SaveX(ctxChat)
		apiKey := client.APIKey.Create().
			SetKey("ah-pilot-receipt-key").
			SetName("pilot-receipt-key").
			SetUserID(userEnt.ID).
			SetProjectID(projID).
			SaveX(ctxChat)
		ctxReceipt := contexts.WithAPIKey(ctxChat, apiKey)

		processorChat.Inbound = openai.NewInboundTransformer()
		// 同优先级下，先列出需要转换协议的渠道，核对实际选路和回执。
		processorChat.channelSelector = &staticChannelSelector{
			candidates: []*ChannelModelsCandidate{
				{Channel: respBiz, APIFormat: string(llm.APIFormatOpenAIResponse), Models: []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "upstream-pilot"}}},
				{Channel: chatBiz, APIFormat: string(llm.APIFormatOpenAIChatCompletion), Models: []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "upstream-pilot"}}},
			},
		}
		_, err = processorChat.Process(ctxReceipt, &httpclient.Request{
			Method: http.MethodPost,
			Headers: http.Header{
				"Content-Type":                 {"application/json"},
				biz.BillingTransactionIDHeader: {"tx-e2e-receipt-001"},
			},
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
			Body:      []byte(`{"model":"pilot-model","messages":[{"role":"user","content":"receipt check"}]}`),
		})
		require.NoError(t, err)

		require.Len(t, executor.requests, 3)
		require.Equal(t, string(llm.APIFormatOpenAIChatCompletion), executor.requests[2].APIFormat)
		receipt, err := processorChat.RequestService.GetBillingReceiptByCorrelationID(ctxReceipt, apiKey.ID, "tx-e2e-receipt-001")
		require.NoError(t, err)
		require.Equal(t, "tx-e2e-receipt-001", receipt.CorrelationID)
		require.True(t, receipt.Confirmed)
		require.Equal(t, "actual", receipt.UsageSource)
		require.NotNil(t, receipt.Usage)
		require.EqualValues(t, 10, receipt.Usage.PromptTokens)
		require.EqualValues(t, 3, receipt.Usage.CompletionTokens)
		require.EqualValues(t, 13, receipt.Usage.TotalTokens)

		// Wrong API key cannot query another key's billing receipt.
		_, err = processorChat.RequestService.GetBillingReceiptByCorrelationID(ctxReceipt, apiKey.ID+999, "tx-e2e-receipt-001")
		require.True(t, ent.IsNotFound(err))
	})

	t.Run("adding third equivalent channel enables sequential failover with hedge disabled", func(t *testing.T) {
		executor := &pilotCaptureExecutor{
			failBaseURLs: map[string]error{
				"https://chat1.pilot.example/v1/chat/completions": &httpclient.Error{
					StatusCode: http.StatusServiceUnavailable,
					Body:       []byte(`{"error":{"message":"primary down"}}`),
				},
			},
		}
		ctx, client := setupTest(t)
		ch1Ent := client.Channel.Create().
			SetType(channel.TypeOpenai).
			SetName("pilot-chat-1").
			SetStatus(channel.StatusEnabled).
			SetBaseURL("https://chat1.pilot.example/v1").
			SetCredentials(objects.ChannelCredentials{APIKey: "k1"}).
			SetSupportedModels([]string{"pilot-model"}).
			SetDefaultTestModel("pilot-model").
			SetSettings(&objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}).
			SaveX(ctx)
		ch3Ent := client.Channel.Create().
			SetType(channel.TypeOpenai).
			SetName("pilot-chat-3").
			SetStatus(channel.StatusEnabled).
			SetBaseURL("https://chat3.pilot.example/v1").
			SetCredentials(objects.ChannelCredentials{APIKey: "k3"}).
			SetSupportedModels([]string{"pilot-model"}).
			SetDefaultTestModel("pilot-model").
			SetSettings(&objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}).
			SaveX(ctx)

		out1, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
			PlatformType:   openai.PlatformOpenAI,
			BaseURL:        ch1Ent.BaseURL,
			APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("k1")),
		})
		require.NoError(t, err)
		out3, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
			PlatformType:   openai.PlatformOpenAI,
			BaseURL:        ch3Ent.BaseURL,
			APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("k3")),
		})
		require.NoError(t, err)

		ch1 := &biz.Channel{Channel: ch1Ent, Outbound: out1}
		ch3 := &biz.Channel{Channel: ch3Ent, Outbound: out3}

		ctx, processor, _ := healthGateOrchestratorFixture(t, ctx, client, executor, ch1Ent)
		processor.Inbound = openai.NewInboundTransformer()
		processor.channelSelector = &staticChannelSelector{
			candidates: []*ChannelModelsCandidate{
				{Channel: ch1, Priority: 0, APIFormat: string(llm.APIFormatOpenAIChatCompletion), Models: []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}}},
				{Channel: ch3, Priority: 1, APIFormat: string(llm.APIFormatOpenAIChatCompletion), Models: []biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}}},
			},
		}
		processor.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{ch1, ch3})

		policy := processor.SystemService.RetryPolicyOrDefault(ctx)
		require.False(t, policy.HedgeEnabled, "default policy must keep concurrent hedging disabled")
		policy.Enabled = true
		policy.MaxChannelRetries = 2
		policy.MaxSingleChannelRetries = 0
		policy.RetryDelayMs = 0
		require.NoError(t, processor.SystemService.SetRetryPolicy(ctx, policy))

		rawChat := []byte(`{"model":"pilot-model","messages":[{"role":"user","content":"failover"}],"x_pilot_unknown":"preserved-on-failover"}`)
		res, err := processor.Process(ctx, &httpclient.Request{
			Method:    http.MethodPost,
			Headers:   http.Header{"Content-Type": {"application/json"}},
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
			Body:      rawChat,
		})
		require.NoError(t, err)
		require.Equal(t, ch3.ID, res.Route.ChannelID)
		require.Len(t, executor.requests, 2)
		require.Equal(t, "preserved-on-failover", gjson.GetBytes(executor.requests[1].Body, "x_pilot_unknown").String())
	})

	t.Run("trace sticky selection isolates by trace ID and respects channel tags", func(t *testing.T) {
		ch1 := &ChannelModelsCandidate{
			Channel: &biz.Channel{Channel: &ent.Channel{ID: 101, Name: "pilot-1", Tags: []string{"pilot"}}},
		}
		ch2 := &ChannelModelsCandidate{
			Channel: &biz.Channel{Channel: &ent.Channel{ID: 102, Name: "pilot-2", Tags: []string{"pilot"}}},
		}
		control := &ChannelModelsCandidate{
			Channel: &biz.Channel{Channel: &ent.Channel{ID: 201, Name: "control-1", Tags: []string{"control"}}},
		}

		provider := &fakePreviousChannelProvider{
			traceChannelIDs: map[int]int{
				1001: 102, // Customer A's isolated trace sticks to channel 102
				1002: 101, // Customer B's isolated trace sticks to channel 101
			},
		}
		policy := &biz.RetryPolicy{
			Enabled:           true,
			MaxChannelRetries: 2,
			TraceStickyMode:   biz.TraceStickyPreferPreviousChannel,
		}
		selector := WithTraceStickyLoadBalancedSelector(
			&staticChannelSelector{candidates: []*ChannelModelsCandidate{ch1, ch2}},
			NewLoadBalancer(nil, nil),
			policy,
			provider,
		)

		ctxA := contexts.WithTrace(context.Background(), &ent.Trace{ID: 1001, TraceID: "iso-key-a-trace"})
		resA, err := selector.Select(ctxA, &llm.Request{Model: "pilot-model"})
		require.NoError(t, err)
		require.Equal(t, 102, resA[0].Channel.ID)
		require.True(t, resA[0].TraceSticky)

		ctxB := contexts.WithTrace(context.Background(), &ent.Trace{ID: 1002, TraceID: "iso-key-b-trace"})
		resB, err := selector.Select(ctxB, &llm.Request{Model: "pilot-model"})
		require.NoError(t, err)
		require.Equal(t, 101, resB[0].Channel.ID)
		require.True(t, resB[0].TraceSticky)

		// Stateless request (no trace in context) is not pinned to either customer's trace.
		resStateless, err := selector.Select(context.Background(), &llm.Request{Model: "pilot-model"})
		require.NoError(t, err)
		require.False(t, resStateless[0].TraceSticky)

		// Profile channel tag restriction rejects cross-group channels.
		tagSelector := WithChannelTagsFilterSelector(
			&staticChannelSelector{candidates: []*ChannelModelsCandidate{ch1, control}},
			[]string{"pilot"},
			objects.ChannelTagsMatchModeAny,
		)
		filtered, err := tagSelector.Select(context.Background(), &llm.Request{Model: "pilot-model"})
		require.NoError(t, err)
		require.Len(t, filtered, 1)
		require.Equal(t, 101, filtered[0].Channel.ID)

		// No compatible channel when only responses-only channel exists for logprobs chat request.
		logprobsChatReq := &llm.Request{
			Model:       "pilot-model",
			APIFormat:   llm.APIFormatOpenAIChatCompletion,
			RequestType: llm.RequestTypeChat,
			Logprobs:    lo.ToPtr(true),
		}
		selectedFmt, rejectReason := selectChannelAPIFormat(
			context.Background(),
			&biz.Channel{Channel: &ent.Channel{ID: 301, Type: channel.TypeOpenaiResponses}},
			[]biz.ChannelModelEntry{{RequestModel: "pilot-model", ActualModel: "pilot-model"}},
			logprobsChatReq,
			"pilot-model",
		)
		require.Empty(t, selectedFmt)
		require.NotEmpty(t, rejectReason)
		require.Equal(t, "logprobs", llm.UnsupportedRequestFeature(logprobsChatReq, llm.APIFormatOpenAIResponse))
		require.NotNil(t, transformer.ErrUnsupportedConversion)
	})
}
