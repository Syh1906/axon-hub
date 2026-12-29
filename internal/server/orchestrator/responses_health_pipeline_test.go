package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketRouteHealthPipelinePreReadAndRecovery(t *testing.T) {
	var frames atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			n := frames.Add(1)
			var reply []byte
			switch n {
			case 3, 5, 7:
				// Leave the turn silent until the gateway aborts that socket.
				continue
			case 4:
				reply = []byte(`{"type":"response.completed","response":{"id":"empty","model":"gpt-4","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":0,"total_tokens":1}}}`)
			default:
				reply = safetyCompletedResponse(fmt.Sprintf("parent-%d", n))
			}
			if err := conn.WriteMessage(websocket.TextMessage, reply); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	ctx, processor, db, candidate, observed := secondBatchGateway(t, server, false)
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	candidate.Channel.Settings.StreamFirstEventTimeoutSeconds = new(1)
	processor.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{candidate}}
	processor.modelCircuitBreaker = biz.NewModelCircuitBreaker()
	processor.circuitBreakerLoadBalancer = NewLoadBalancer(nil, processor.ChannelService, NewWeightStrategy(), NewModelAwareCircuitBreakerStrategy(processor.modelCircuitBreaker))
	policy := processor.SystemService.RetryPolicyOrDefault(ctx)
	policy.LoadBalancerStrategy = biz.LoadBalancerStrategyCircuitBreaker
	policy.MaxChannelRetries, policy.MaxSingleChannelRetries = 0, 0
	policy.EmptyResponseDetection = true
	require.NoError(t, processor.SystemService.SetRetryPolicy(ctx, policy))
	lane := func(name string) context.Context {
		l := shared.NewResponsesLane(name, shared.NewResponsesBudget(1<<20))
		t.Cleanup(l.Close)
		return shared.WithResponsesLane(ctx, l)
	}
	second, third := lane("second"), lane("third")
	call := func(turn context.Context, parent string, stream bool) (ChatCompletionResult, error) {
		previous := ""
		if parent != "" {
			previous = fmt.Sprintf(`,"previous_response_id":%q`, parent)
		}
		return processor.Process(turn, &httpclient.Request{Method: http.MethodPost, Body: fmt.Appendf(nil, `{"model":"gpt-4","input":"next","stream":%t,"max_output_tokens":128%s}`, stream, previous)})
	}
	failures := func() int {
		return processor.modelCircuitBreaker.GetModelCircuitBreakerStats(ctx, candidate.Channel.ID, "gpt-4").ConsecutiveFailures
	}
	timeout := func(turn context.Context, parent string) uint64 {
		t.Helper()
		_, err := call(turn, parent, true)
		require.ErrorIs(t, err, pipeline.ErrStreamFirstEventTimeout)
		require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
		ws := observed.Load().TransportTrace.Snapshot().WebSocket
		require.NotNil(t, ws)
		require.Equal(t, "reused", ws.Connection)
		return ws.Generation
	}
	// Prime both leases before starting the failure sequence. A successful
	// redial between the two timeouts would legitimately restore grace.
	_, err := call(ctx, "", false)
	require.NoError(t, err)
	_, err = call(second, "", false)
	require.NoError(t, err)
	firstGeneration := timeout(ctx, "parent-1")
	require.Zero(t, failures())
	_, err = call(third, "", true)
	require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
	require.Equal(t, 1, failures())
	require.NotEqual(t, firstGeneration, timeout(second, "parent-2"))
	require.Equal(t, 2, failures(), "empty pre-read must not renew the physical failure allowance")

	result, err := call(third, "", true)
	require.NoError(t, err)
	stream := result.ChatCompletionStream
	require.NotNil(t, stream)
	defer stream.Close()
	require.Equal(t, 2, failures(), "pre-read accepted a stream, not a completed turn")
	// Change the policy before closing the accepted stream. Its original
	// tracker must still settle the successful turn and release its lease.
	policy.LoadBalancerStrategy = biz.LoadBalancerStrategyHealthGated
	require.NoError(t, processor.SystemService.SetRetryPolicy(ctx, policy))
	boundary := stream.(streams.DeliveryBoundary)
	for stream.Next() {
		event := stream.Current()
		terminal := gjson.GetBytes(event.Data, "type").Str == "response.completed"
		require.NoError(t, boundary.Deliver(third, func() (bool, error) { return terminal, nil }))
	}
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
	require.Equal(t, "parent-6", shared.GetResponsesLane(third).Record().ID)
	require.Zero(t, failures())
	timeout(third, "parent-6")
	cfg := healthGateResolver(biz.ResolveHealthGateConfig(policy.HealthGateOrDefault(), candidate.Channel))
	snapshot := healthGateSnapshot(t, processor.ChannelService.HealthGate(), candidate.Channel.ID, cfg)
	require.Len(t, snapshot, 1)
	require.Equal(t, biz.HealthGateStateUnstable, snapshot[0].State)
	require.Zero(t, snapshot[0].ConsecutiveFailures)
	require.EqualValues(t, 7, frames.Load())
	charges := db.BudgetCharge.Query().Order(ent.Asc("execution_id")).AllX(ctx)
	require.Len(t, charges, 7)
	for _, i := range []int{2, 4, 6} {
		require.Equal(t, budgetcharge.StatusUnknown, charges[i].Status)
	}
	for _, i := range []int{0, 1, 5} {
		require.Equal(t, budgetcharge.StatusSettled, charges[i].Status)
	}
	require.Eventually(t, func() bool {
		metrics, err := processor.ChannelService.GetChannelMetrics(ctx, candidate.Channel.ID)
		return err == nil && metrics.SuccessCount == 3 && metrics.FailureCount == 2
	}, time.Second, time.Millisecond)
}

func TestModelCircuitBreakerPipelineAutoAggregate(t *testing.T) {
	ctx, db := setupTest(t)
	channel := createTestChannel(t, ctx, db)
	channel.Policies.Stream = objects.CapabilityPolicyRequire
	executor := &mockExecutor{}
	ctx, processor, _ := healthGateOrchestratorFixture(t, ctx, db, executor, channel)
	processor.modelCircuitBreaker = biz.NewModelCircuitBreaker()
	processor.circuitBreakerLoadBalancer = NewLoadBalancer(nil, processor.ChannelService, NewWeightStrategy(), NewModelAwareCircuitBreakerStrategy(processor.modelCircuitBreaker))
	policy := processor.SystemService.RetryPolicyOrDefault(ctx)
	policy.LoadBalancerStrategy = biz.LoadBalancerStrategyCircuitBreaker
	policy.EmptyResponseDetection = true
	require.NoError(t, processor.SystemService.SetRetryPolicy(ctx, policy))
	breaker := processor.modelCircuitBreaker
	breaker.RecordError(ctx, channel.ID, "gpt-4", false)
	run := func(text string) (ChatCompletionResult, error) {
		executor.streamEvents = []*httpclient.StreamEvent{
			{Data: fmt.Appendf(nil, `{"id":"resp","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`, text)},
			{Data: []byte("[DONE]")},
		}
		return processor.Process(ctx, buildTestRequest("gpt-4", "hello", false))
	}
	_, err := run("")
	require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
	require.Equal(t, 2, breaker.GetModelCircuitBreakerStats(ctx, channel.ID, "gpt-4").ConsecutiveFailures)
	result, err := run("answer")
	require.NoError(t, err)
	require.Nil(t, result.ChatCompletionStream)
	require.NotNil(t, result.ChatCompletion)
	require.Contains(t, string(result.ChatCompletion.Body), "answer")
	require.Zero(t, breaker.GetModelCircuitBreakerStats(ctx, channel.ID, "gpt-4").ConsecutiveFailures)
	require.Eventually(t, func() bool {
		metrics, err := processor.ChannelService.GetChannelMetrics(ctx, channel.ID)
		return err == nil && metrics.SuccessCount == 1 && metrics.FailureCount == 1
	}, time.Second, time.Millisecond)
}

func TestModelCircuitBreakerPipelineEmptyProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		breaker := biz.NewModelCircuitBreaker()
		policy := biz.DefaultModelCircuitBreakerPolicy()
		for range policy.OpenThreshold {
			breaker.RecordError(ctx, 42, "gpt-4", false)
		}
		out := newTestOutbound(healthGateSelectorCandidate(42, 0, "gpt-4").Channel)
		out.state.OriginalModel = "gpt-4"
		out.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyCircuitBreaker
		provider := newModelAuditOutbound(t, llm.APIFormatOpenAIChatCompletion)
		run := func(response *httpclient.Response) error {
			pipe := pipeline.NewFactory(&mockExecutor{response: response}).Pipeline(openai.NewInboundTransformer(), provider,
				pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(withoutResponsesRecoveryPenalty(withModelCircuitBreaker(out, breaker))))
			_, err := pipe.Process(ctx, buildTestRequest("gpt-4", "hello", false))
			return err
		}
		time.Sleep(policy.ProbeInterval + time.Second)
		require.ErrorIs(t, run(&httpclient.Response{StatusCode: 200, Body: []byte(`{"id":"empty","model":"gpt-4","choices":[]}`)}), pipeline.ErrEmptyResponse)
		stats := breaker.GetModelCircuitBreakerStats(ctx, 42, "gpt-4")
		require.Equal(t, biz.StateOpen, stats.State)
		require.Equal(t, policy.OpenThreshold+1, stats.ConsecutiveFailures)
		require.True(t, stats.NextProbeAt.After(time.Now()))
		time.Sleep(time.Until(stats.NextProbeAt) + time.Second)
		require.NoError(t, run(healthGateResponse()))
		require.Equal(t, biz.StateClosed, breaker.GetModelCircuitBreakerStats(ctx, 42, "gpt-4").State)
	})
}
