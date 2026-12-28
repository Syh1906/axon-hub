package orchestrator

import (
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type responsesHealthCase struct {
	name    string
	err     error
	neutral bool
	tide    tgVerdict
}

func responsesHealthCases() []responsesHealthCase {
	detail := llm.ErrorDetail{Code: "previous_response_not_found", Message: "missing response"}
	body := []byte(`{"error":{"code":"previous_response_not_found","message":"missing response"}}`)
	return []responsesHealthCase{
		{"local unavailable", shared.ResponsesRecoveryError(), true, tgNeutral},
		{"raw bad request", &httpclient.Error{StatusCode: 400, Body: body}, true, tgNeutral},
		{"raw unspecified status", &httpclient.Error{Body: body}, true, tgNeutral},
		{"structured bad request", &llm.ResponseError{StatusCode: 400, Detail: detail}, true, tgNeutral},
		{"structured failed terminal", &llm.ResponseError{StatusCode: 400, Detail: detail, Cause: llm.ErrEmptyResponse}, true, tgNeutral},
		{"structured real 502", &llm.ResponseError{StatusCode: 502, Detail: detail, Cause: llm.ErrEmptyResponse}, false, tgFailure},
		{"structured real 500", &llm.ResponseError{StatusCode: 500, Detail: detail}, false, tgFailure},
		{"structured real 401", &llm.ResponseError{StatusCode: 401, Detail: detail}, false, tgNeutral},
		{"nonstream failed terminal", nonStreamingResponseError(llm.APIFormatOpenAIResponse, []byte(`{"status":"failed","error":{"code":"previous_response_not_found","message":"missing response"}}`)), true, tgNeutral},
		{"stream failed terminal", streamTerminalError(&httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"previous_response_not_found","message":"missing response"}}}`)}), true, tgNeutral},
		{"raw server failure with continuation code", &httpclient.Error{StatusCode: 500, Body: body}, false, tgFailure},
		{"raw unauthorized with continuation code", &httpclient.Error{StatusCode: 401, Body: body}, false, tgNeutral},
		{"structured original HTTP failure", &llm.ResponseError{StatusCode: 502, Detail: detail, RawUpstream: &httpclient.Error{StatusCode: 500, Body: body}}, false, tgFailure},
		{"structured HTTP cause", &llm.ResponseError{StatusCode: 401, Detail: detail, Cause: &httpclient.Error{StatusCode: 401, Body: body}}, false, tgNeutral},
		{"ordinary server failure", &httpclient.Error{StatusCode: 500}, false, tgFailure},
		{"ordinary unauthorized", &httpclient.Error{StatusCode: 401}, false, tgNeutral},
		{"ordinary empty response", pipeline.ErrEmptyResponse, false, tgNeutral},
	}
}

func TestResponsesContinuationTerminalHTTPStatus(t *testing.T) {
	for _, status := range []int{400, 401, 429, 500, 502} {
		for _, location := range []string{"event status", "nested error status", "nonstream error status"} {
			t.Run(fmt.Sprintf("%s/%d", location, status), func(t *testing.T) {
				var terminalErr error
				switch location {
				case "event status":
					terminalErr = streamTerminalError(&httpclient.StreamEvent{Type: "response.failed", Data: []byte(fmt.Sprintf(`{"type":"response.failed","status":%d,"response":{"status":"failed","error":{"code":"previous_response_not_found"}}}`, status))})
				case "nested error status":
					terminalErr = streamTerminalError(&httpclient.StreamEvent{Type: "message", Data: []byte(fmt.Sprintf(`{"type":"response.failed","response":{"status":"failed","error":{"status":%d,"code":"previous_response_not_found"}}}`, status))})
				case "nonstream error status":
					terminalErr = nonStreamingResponseError(llm.APIFormatOpenAIResponse, []byte(fmt.Sprintf(`{"status":"failed","error":{"status":%d,"code":"previous_response_not_found"}}`, status)))
				}
				require.Equal(t, status, ExtractStatusCodeFromError(terminalErr))
				require.Equal(t, status == 400, invalidResponsesContinuation(terminalErr))
				outcome := biz.HealthGateOutcomeFailure
				if status == 400 || status == 429 {
					outcome = biz.HealthGateOutcomeNeutral
				}
				require.Equal(t, outcome, classifyHealthGateOutcome(t.Context(), terminalErr))
			})
		}
	}
	ordinary := nonStreamingResponseError(llm.APIFormatOpenAIResponse, []byte(`{"status":"failed","error":{"code":"server_error"}}`))
	require.Equal(t, http.StatusBadGateway, ExtractStatusCodeFromError(ordinary))
	require.Equal(t, biz.HealthGateOutcomeFailure, classifyHealthGateOutcome(t.Context(), ordinary))
	for _, fields := range []string{
		`"status":"500","response":{"status":"failed","error":{"status":400,"code":"previous_response_not_found"}}`,
		`"status":400,"response":{"status":"failed","error":{"status":502,"code":"previous_response_not_found"}}`,
		`"status":null,"response":{"status":"failed","error":{"code":"previous_response_not_found"}}`,
	} {
		terminalErr := streamTerminalError(&httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{` + fields + `}`)})
		require.Equal(t, http.StatusBadGateway, ExtractStatusCodeFromError(terminalErr))
		require.False(t, invalidResponsesContinuation(terminalErr))
		require.Equal(t, biz.HealthGateOutcomeFailure, classifyHealthGateOutcome(t.Context(), terminalErr))
	}
}

func TestResponsesContinuationHealthConsumers(t *testing.T) {
	for _, tc := range responsesHealthCases() {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("provider: %w", tc.err)
			require.Equal(t, tc.neutral, invalidResponsesContinuation(err))
			outcome := biz.HealthGateOutcomeFailure
			if tc.neutral {
				outcome = biz.HealthGateOutcomeNeutral
			}
			require.Equal(t, outcome, classifyHealthGateOutcome(t.Context(), err))
			require.Equal(t, tc.tide, tgClassify(t.Context(), err))

			candidate := stickyTestCandidate(42, 0)
			outbound := newTestOutbound(candidate.Channel)
			outbound.state.OriginalModel = "model"
			outbound.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyCircuitBreaker
			breaker := biz.NewModelCircuitBreaker()
			breaker.RecordError(t.Context(), 42, "model", false)
			tracker := withModelCircuitBreaker(outbound, breaker).(*modelCircuitBreakerTracker)
			tracker.probeActive, tracker.probeChannelID, tracker.probeModelID = true, 42, "model"
			tracker.OnOutboundRawError(t.Context(), err)
			require.False(t, tracker.probeActive)
			failures := 2
			if tc.neutral {
				failures = 1
			}
			require.Equal(t, failures, breaker.GetModelCircuitBreakerStats(t.Context(), 42, "model").ConsecutiveFailures)
		})
	}
}

func TestResponsesContinuationDeliveredHealthGateOutcomes(t *testing.T) {
	for _, tc := range responsesHealthCases() {
		for _, delivery := range []string{"nonstream", "stream before text", "stream after text"} {
			t.Run(tc.name+"/"+delivery, func(t *testing.T) {
				candidate := healthGateSelectorCandidate(1, 0, "model")
				policy := biz.DefaultHealthGatePolicy()
				policy.FailureThreshold = 1
				gate := biz.NewHealthGate(nil)
				state := &PersistenceState{CurrentCandidate: candidate, RoutingPolicy: EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyHealthGated}}
				tracker := withHealthGate(&PersistentOutboundTransformer{state: state}, gate, policy)
				_, err := tracker.OnOutboundRawRequest(t.Context(), &httpclient.Request{})
				require.NoError(t, err)
				terminalErr := fmt.Errorf("terminal: %w", tc.err)
				if delivery == "nonstream" {
					state.ResponseTerminalError = terminalErr
					require.ErrorIs(t, tracker.finalize(t.Context(), state.ResponseTerminalError, false), terminalErr)
				} else {
					var chunks []*llm.Response
					if delivery == "stream after text" {
						chunks = []*llm.Response{{Choices: []llm.Choice{{Delta: &llm.Message{Content: llm.MessageContent{Content: lo.ToPtr("delivered")}}}}}}
					}
					wrapped, wrapErr := tracker.OnOutboundLlmStream(t.Context(), streams.SliceStream(chunks))
					require.NoError(t, wrapErr)
					require.NoError(t, tracker.finalize(t.Context(), nil, true))
					for wrapped.Next() {
						wrapped.Current()
					}
					state.StreamTerminalError = terminalErr
					require.NoError(t, wrapped.Err(), "a delivered failed terminal need not set the converted stream error")
					require.NoError(t, wrapped.Close())
				}
				if tc.neutral {
					require.Equal(t, biz.HealthGateOutcomeNeutral, tracker.lastOutcome)
				} else if delivery == "stream after text" {
					require.Equal(t, biz.HealthGateOutcomeUnstable, tracker.lastOutcome)
				} else {
					require.Equal(t, biz.HealthGateOutcomeFailure, tracker.lastOutcome)
				}
				cfg := biz.ResolveHealthGateConfig(policy, candidate.Channel)
				view := healthGateInspect(t, gate, biz.HealthGateKey{ChannelID: 1, ActualModel: "model"}, healthGateResolver(cfg))
				if tc.neutral {
					require.Equal(t, biz.HealthGateStateHealthy, view.State)
				} else {
					require.NotEqual(t, biz.HealthGateStateHealthy, view.State)
				}
			})
		}
	}
}

func TestResponsesContinuationReleasesRecoveryProbes(t *testing.T) {
	err := &llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Code: "previous_response_not_found"}, Cause: llm.ErrEmptyResponse}
	t.Run("model circuit direct and wrapped", func(t *testing.T) {
		for _, wrapped := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				candidate := stickyTestCandidate(42, 0)
				outbound := newTestOutbound(candidate.Channel)
				outbound.state.OriginalModel = "model"
				outbound.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyCircuitBreaker
				breaker := biz.NewModelCircuitBreaker()
				policy := biz.DefaultModelCircuitBreakerPolicy()
				for range policy.OpenThreshold {
					breaker.RecordError(t.Context(), 42, "model", false)
				}
				time.Sleep(policy.ProbeInterval + time.Second)
				tracker := withModelCircuitBreaker(outbound, breaker).(*modelCircuitBreakerTracker)
				_, requestErr := tracker.OnOutboundRawRequest(t.Context(), &httpclient.Request{})
				require.NoError(t, requestErr)
				require.True(t, tracker.probeActive)
				var middleware pipeline.Middleware = tracker
				if wrapped {
					middleware = withoutResponsesRecoveryPenalty(tracker)
				}
				middleware.OnOutboundRawError(t.Context(), err)
				require.Equal(t, policy.OpenThreshold, breaker.GetModelCircuitBreakerStats(t.Context(), 42, "model").ConsecutiveFailures)
				require.True(t, breaker.TryBeginProbe(t.Context(), 42, "model"), "the neutral request must release the actual probe lease")
				breaker.EndProbe(42, "model")
			})
		}
	})
	t.Run("health gate", func(t *testing.T) {
		candidate := healthGateSelectorCandidate(1, 0, "model")
		candidate.healthGate = &healthGateCandidateInfo{lastResort: true}
		policy := biz.DefaultHealthGatePolicy()
		policy.FailureThreshold = 1
		gate := biz.NewHealthGate(nil)
		cfg := healthGateResolver(biz.ResolveHealthGateConfig(policy, candidate.Channel))
		key := biz.HealthGateKey{ChannelID: 1, ActualModel: "model"}
		ticket, ok := healthGateBegin(t, gate, key, cfg, false, false)
		require.True(t, ok)
		healthGateFinish(t, gate, ticket, cfg, biz.HealthGateOutcomeFailure, biz.HealthGateErrorInfo{StatusCode: 500})
		state := &PersistenceState{CurrentCandidate: candidate, RoutingPolicy: EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyHealthGated}}
		tracker := withHealthGate(&PersistentOutboundTransformer{state: state}, gate, policy)
		_, requestErr := tracker.OnOutboundRawRequest(t.Context(), &httpclient.Request{})
		require.NoError(t, requestErr)
		require.True(t, healthGateInspect(t, gate, key, cfg).ProbeBusy)
		require.ErrorIs(t, tracker.finalize(t.Context(), err, false), err)
		require.False(t, healthGateInspect(t, gate, key, cfg).ProbeBusy)
		require.Equal(t, 1, healthGateSnapshot(t, gate, 1, cfg)[0].ConsecutiveFailures)
	})
	t.Run("TideGate", func(t *testing.T) {
		now := time.Unix(1000, 0)
		gate := &tgCircuit{threshold: 1, window: time.Minute, pause: time.Minute, now: func() time.Time { return now }}
		gate.settle(t.Context(), gate.enter(t.Context()), tgFailure, 500)
		now = gate.until
		ticket := gate.enter(t.Context())
		require.Equal(t, tgProbe, ticket.phase)
		gate.settle(t.Context(), ticket, tgClassify(t.Context(), err), 400)
		require.Equal(t, now, gate.until, "a session error must not extend the shared outage")
		require.Equal(t, tgProbe, gate.enter(t.Context()).phase)
	})
}

func TestResponsesContinuationDoesNotAdvanceCredentialDisableCompensation(t *testing.T) {
	ctx, client, state := newUpstreamModelPersistenceTest(t)
	entity, err := client.Channel.Get(ctx, state.Request.ChannelID)
	require.NoError(t, err)
	entity, err = entity.Update().SetCredentials(objects.ChannelCredentials{APIKeys: []string{"key1", "key2"}}).
		SetPolicies(objects.ChannelPolicies{
			APIKeyAutoDisableMode: objects.APIKeyAutoDisableModeCustom,
			APIKeyAutoDisableRules: []objects.APIKeyAutoDisableRule{{
				StatusCodes: []int{400, 401, 500, 502}, Times: 2,
				Action: objects.APIKeyAutoDisableActionTemporary, DisableDurationMinutes: lo.ToPtr(30),
			}},
		}).Save(ctx)
	require.NoError(t, err)
	service := biz.NewChannelServiceForTest(client)
	candidate := stickyTestCandidate(entity.ID, 0)
	candidate.Channel.Channel = entity
	service.SetEnabledChannelsForTest([]*biz.Channel{candidate.Channel})
	state.ChannelService, state.CurrentCandidate = service, candidate
	outbound := &PersistentOutboundTransformer{state: state}
	ctx = contexts.WithChannelAPIKey(ctx, "key1")
	for _, tc := range responsesHealthCases() {
		if tc.neutral {
			maybeEvaluateChannelAPIKeyRulesOnFailure(ctx, outbound, fmt.Errorf("terminal: %w", tc.err))
		}
	}
	saved, err := client.Channel.Get(ctx, entity.ID)
	require.NoError(t, err)
	require.Empty(t, saved.DisabledAPIKeys)
	maybeEvaluateChannelAPIKeyRulesOnFailure(ctx, outbound, &httpclient.Error{
		StatusCode: http.StatusInternalServerError,
		Body:       []byte(`{"error":{"code":"previous_response_not_found","message":"actual HTTP failure"}}`),
	})
	saved, err = client.Channel.Get(ctx, entity.ID)
	require.NoError(t, err)
	require.Empty(t, saved.DisabledAPIKeys, "neutral continuations must not contribute to the threshold")
	maybeEvaluateChannelAPIKeyRulesOnFailure(ctx, outbound, &httpclient.Error{StatusCode: http.StatusUnauthorized})
	saved, err = client.Channel.Get(ctx, entity.ID)
	require.NoError(t, err)
	require.Len(t, saved.DisabledAPIKeys, 1)
	require.Equal(t, "key1", saved.DisabledAPIKeys[0].Key)
}
