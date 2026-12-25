// 基于 xxy985 在 Syh1906/axon-hub-plugins 贡献的 Tidegate（Apache-2.0，af065e9）。
// 宿主按已授权的插件配置加载规则，每次请求使用同一份策略。

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/replyrule"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	tgWindow     = time.Minute
	tgPause      = 75 * time.Minute
	tgThreshold  = 3
	tgTarget     = "nova"
	tgPrimary    = "nova-fast"
	tgEast       = "nova-east"
	tgWest       = "nova-west"
	tgSoloTarget = "orion"
	tgSoloFree   = "orion-a"
	tgSoloPaid   = "orion-standard"
	tgSoloAlt    = "orion-plus"
	tgDualTarget = "atlas"
	tgDualA      = "atlas-a"
	tgDualB      = "atlas-b"
	tgDualPaid   = "atlas-standard"
	tgDualAlt    = "atlas-plus"
)

func tgFixture(t *testing.T, keyID int, now *time.Time) ModelCircuitPolicy {
	t.Helper()
	lanes := []tgLane{{keyID, 201, 202}, {keyID, 211, 212}, {keyID + 1, 221, 222}}
	data, err := json.Marshal(tgConfig{WindowSeconds: 60, Threshold: 3, CooldownMinutes: 75, Routes: []tgRoute{
		{Model: tgTarget, Lanes: lanes, Primary: []string{tgPrimary}, Fallback: []string{tgEast, tgWest}, NativeRetries: true},
		{Model: tgSoloTarget, Lanes: lanes, Primary: []string{tgSoloFree}, Fallback: []string{tgSoloPaid, tgSoloAlt}},
		{Model: tgDualTarget, Lanes: lanes, Primary: []string{tgDualA, tgDualB}, Fallback: []string{tgDualPaid, tgDualAlt}},
	}})
	require.NoError(t, err)
	routes, err := ParseModelCircuitPolicy(data)
	require.NoError(t, err)
	for _, r := range routes {
		for _, g := range r.gates {
			if g != nil {
				g.now = func() time.Time { return *now }
			}
		}
	}
	return routes
}

type tgProvider struct{ routes ModelCircuitPolicy }

func (p tgProvider) Middleware(context.Context) (RequestHooks, error) {
	return RequestHooks{ModelCircuits: p.routes}, nil
}
func (p tgProvider) PassThroughApplied(context.Context, int) {}

func TestTidegateConfig(t *testing.T) {
	lane := tgLane{101, 201, 202}
	valid := tgRoute{Model: "atlas", Lanes: []tgLane{lane}, Primary: []string{"atlas-a"}, Fallback: []string{"atlas-plus"}}
	encode := func(r ...tgRoute) []byte {
		data, err := json.Marshal(tgConfig{WindowSeconds: 60, Threshold: 3, CooldownMinutes: 75, Routes: r})
		require.NoError(t, err)
		return data
	}
	_, err := ParseModelCircuitPolicy(encode(valid))
	require.NoError(t, err)
	for _, data := range [][]byte{nil, []byte(`{"routes":[]}`), []byte(`{"typo":true}`), append(encode(valid), '1'), encode(valid, valid)} {
		_, err = ParseModelCircuitPolicy(data)
		require.Error(t, err)
	}
	for _, mutate := range []func(*tgRoute){
		func(r *tgRoute) { r.Lanes = nil },
		func(r *tgRoute) { r.Lanes = []tgLane{{0, 201, 202}} },
		func(r *tgRoute) { r.Lanes = []tgLane{lane, {101, 201, 203}} },
		func(r *tgRoute) { r.Lanes = []tgLane{{101, 201, 201}} },
		func(r *tgRoute) { r.Primary = []string{"atlas-a", "atlas-b"}; r.NativeRetries = true },
		func(r *tgRoute) { r.Fallback = r.Primary },
	} {
		r := valid
		mutate(&r)
		_, err = ParseModelCircuitPolicy(encode(r))
		require.Error(t, err)
	}
}

func TestTidegateConcurrentProbe(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1, 0)
	g := &tgCircuit{window: tgWindow, pause: tgPause, threshold: tgThreshold, now: func() time.Time { return now }}
	fail := func() { g.settle(ctx, g.enter(ctx), tgFailure, 429) }
	fail()
	now = now.Add(55 * time.Second)
	fail()
	now = now.Add(6 * time.Second)
	fail()
	require.Equal(t, tgNormal, g.enter(ctx).phase, "window is first-to-last, not between adjacent failures")
	g.settle(ctx, g.enter(ctx), tgSuccess, 200)
	stale := g.enter(ctx)
	fail()
	fail()
	require.Equal(t, tgNormal, g.enter(ctx).phase)
	fail()
	g.settle(ctx, stale, tgSuccess, 200)
	now = now.Add(75*time.Minute - time.Nanosecond)
	require.Equal(t, tgBypass, g.enter(ctx).phase)
	now = now.Add(time.Nanosecond)
	var wg sync.WaitGroup
	tickets := make(chan tgTicket, 100)
	for range 100 {
		wg.Go(func() { tickets <- g.enter(ctx) })
	}
	wg.Wait()
	close(tickets)
	var probe tgTicket
	probes := 0
	for ticket := range tickets {
		if ticket.phase == tgProbe {
			probe = ticket
			probes++
		} else {
			require.Equal(t, tgBypass, ticket.phase)
		}
	}
	require.Equal(t, 1, probes)
	g.settle(ctx, probe, tgNeutral, 0)
	next := g.enter(ctx)
	require.Equal(t, tgProbe, next.phase)
	g.settle(ctx, probe, tgSuccess, 200)
	require.Equal(t, tgBypass, g.enter(ctx).phase, "late probe cannot unblock its replacement")
	g.settle(ctx, next, tgFailure, 429)
	require.Equal(t, now.Add(75*time.Minute), g.until)
	now = g.until
	g.settle(ctx, g.enter(ctx), tgSuccess, 200)
	require.Equal(t, tgNormal, g.enter(ctx).phase)
}

func TestTidegateClassification(t *testing.T) {
	ctx := t.Context()
	for _, err := range []error{&httpclient.Error{StatusCode: 429}, &httpclient.Error{StatusCode: 503}, pipeline.ErrStreamFirstEventTimeout, pipeline.ErrNonStreamResponseTimeout, context.DeadlineExceeded} {
		require.Equal(t, tgFailure, tgClassify(ctx, err))
	}
	for _, err := range []error{context.Canceled, newChannelCooldownError(time.Now()), &httpclient.Error{StatusCode: 400}, &httpclient.Error{StatusCode: 499}, &llm.ResponseError{StatusCode: 502, Detail: llm.ErrorDetail{Code: "context_length_exceeded"}}, errors.New("ordinary validation error")} {
		require.Equal(t, tgNeutral, tgClassify(ctx, err))
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.Equal(t, tgNeutral, tgClassify(canceled, &httpclient.Error{StatusCode: 429}))
}

func TestTidegateReplyRules(t *testing.T) {
	ctx := t.Context()
	limited := replyRuleError("received", replyrule.Action{Status: 400}, 429, &httpclient.Error{StatusCode: 429})
	require.Equal(t, tgFailure, tgClassify(ctx, limited))
	require.Equal(t, 400, ExtractStatusCodeFromError(limited))
	denied := replyRuleError("received", replyrule.Action{Status: 503}, 403, &httpclient.Error{StatusCode: 403})
	require.Equal(t, tgNeutral, tgClassify(ctx, replyRuleError("retry", replyrule.Action{Status: 429}, 403, denied)))
	require.Equal(t, tgNeutral, tgClassify(ctx, replyRuleError("first", replyrule.Action{Status: 503}, 200, nil)))
	cooldown := replyRuleError("retry", replyrule.Action{Status: 429}, 0, newChannelCooldownError(time.Now()))
	require.True(t, tgSkippedDispatch(cooldown))
}

func tgFixtureCandidate(t *testing.T, id int, models ...string) *ChannelModelsCandidate {
	t.Helper()
	retries := len(models) - 1
	if len(models) == 1 {
		retries = 1
	}
	ch := &ent.Channel{
		ID:              id,
		Type:            channel.TypeOpenai,
		BaseURL:         "https://upstream.example.invalid/v1",
		SupportedModels: models,
		Settings:        &objects.ChannelSettings{MaxSingleChannelRetries: &retries, RetryableStatusCodes: []int{429}},
	}
	tr, err := openai.NewOutboundTransformer(ch.BaseURL, "fixture")
	require.NoError(t, err)
	c := &ChannelModelsCandidate{Channel: &biz.Channel{Channel: ch, Outbound: tr}, APIFormat: string(llm.APIFormatOpenAIChatCompletion)}
	for _, model := range models {
		c.Models = append(c.Models, biz.ChannelModelEntry{RequestModel: tgTarget, ActualModel: model})
		c.modelAPIFormats = append(c.modelAPIFormats, c.APIFormat)
	}
	return c
}

func tgSetRequestModels(c *ChannelModelsCandidate, requests ...string) {
	for i := range c.Models {
		if i < len(requests) {
			c.Models[i].RequestModel = requests[i]
		}
	}
}

func TestTidegateScopes(t *testing.T) {
	now := time.Unix(500, 0)
	routes := tgFixture(t, 101, &now)
	front := tgFixtureCandidate(t, 201, tgDualA, tgDualB)
	base := tgFixtureCandidate(t, 202, tgDualPaid, tgDualAlt)
	base.Priority = 1
	s := &PersistenceState{APIKey: &ent.APIKey{ID: 101}, OriginalModel: tgDualTarget, ChannelModelsCandidates: []*ChannelModelsCandidate{front, base}}
	require.Same(t, routes[tgDualTarget], routes.match(s))
	s.APIKey.ID = 102
	require.Nil(t, routes.match(s))
	s.ChannelModelsCandidates = []*ChannelModelsCandidate{tgFixtureCandidate(t, 221, tgDualA)}
	require.Same(t, routes[tgDualTarget], routes.match(s), "same circuit across explicitly configured lanes")
	s.APIKey.ID = 101
	s.ChannelModelsCandidates = []*ChannelModelsCandidate{tgFixtureCandidate(t, 211, tgDualA), base}
	require.Nil(t, routes.match(s), "do not combine different lanes")
	s.ChannelModelsCandidates = []*ChannelModelsCandidate{tgFixtureCandidate(t, 201, tgDualA, "unknown"), base}
	require.Nil(t, routes.match(s))
	s.ChannelModelsCandidates = []*ChannelModelsCandidate{front, base}
	base.Priority = 0
	require.Nil(t, routes.match(s))
	base.Priority = 1
	s.OriginalModel = "other"
	require.Nil(t, routes.match(s))
	s.OriginalModel = tgDualTarget
	front.Models[0].ActualModel = tgDualPaid
	require.Nil(t, routes.match(s))
}

func TestTidegateProbeScheduling(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	r := tgFixture(t, 101, &now)[tgDualTarget]
	a, b := r.gates[tgDualA], r.gates[tgDualB]
	a.until, b.until = now, now
	front := tgFixtureCandidate(t, 201, tgDualA, tgDualB)
	base := tgFixtureCandidate(t, 202, tgDualPaid, tgDualAlt)
	base.Priority = 1
	state := &PersistenceState{ChannelModelsCandidates: []*ChannelModelsCandidate{front, base}}
	w := &tgOutbound{PersistentOutboundTransformer: &PersistentOutboundTransformer{state: state}}
	got, err := w.alternatives(ctx, &llm.Request{Model: tgDualTarget}, r)
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.NotEqual(t, a.probing, b.probing, "reserve only the probe that can actually run")
	w.finish(ctx, tgNeutral, nil)
	require.False(t, a.probing || b.probing)
	require.Len(t, front.Models, 2, "the original selector result is unchanged")
	state.ChannelModelsCandidates = []*ChannelModelsCandidate{front}
	a.until, b.until = now.Add(time.Minute), now.Add(time.Minute)
	_, err = w.alternatives(ctx, &llm.Request{Model: tgDualTarget}, r)
	require.Error(t, err, "never invent a fallback")
	b.until = time.Time{}
	got, err = w.alternatives(ctx, &llm.Request{Model: tgDualTarget}, r)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, tgDualB, got[0].Models[0].ActualModel)
}

// A continuation can select the owner of a previous response during the
// host transform, after the route has reserved a probe for another model.
func TestTidegateContinuationOwner(t *testing.T) {
	ctx := shared.WithSessionScope(t.Context(), "tidegate-test")
	now := time.Now()
	r := tgFixture(t, 101, &now)[tgDualTarget]
	a, b := r.gates[tgDualA], r.gates[tgDualB]
	a.until = now
	candidate := func(model string) *ChannelModelsCandidate {
		c := tgFixtureCandidate(t, 201, model)
		c.APIFormat = string(llm.APIFormatOpenAIResponse)
		c.modelAPIFormats = []string{c.APIFormat}
		out, err := responses.NewOutboundTransformer(c.Channel.BaseURL, "fixture")
		require.NoError(t, err)
		c.Channel.Outbound = out
		return c
	}
	body := []byte(`{"model":"atlas","previous_response_id":"resp_1","input":"next"}`)
	turn := newResponsesContinuation(nil, body)
	turn.owner = &shared.ResponsesRecord{ID: "resp_1", Origin: shared.ResponsesOrigin{
		ChannelID: 201, Format: string(llm.APIFormatOpenAIResponse), Model: tgDualB,
	}}
	req, err := responses.NewInboundTransformer().TransformRequest(ctx, &httpclient.Request{Body: body})
	require.NoError(t, err)
	state := &PersistenceState{
		OriginalModel: tgDualTarget, LlmRequest: req, ResponsesContinuation: turn,
		ChannelModelsCandidates: []*ChannelModelsCandidate{candidate(tgDualA), candidate(tgDualB)},
	}
	w := &tgOutbound{
		PersistentOutboundTransformer: &PersistentOutboundTransformer{state: state},
		route:                         r, gate: a, gateModel: tgDualA, ticket: a.enter(ctx), active: true,
	}
	raw, err := w.TransformRequest(ctx, req)
	require.NoError(t, err)
	require.Equal(t, tgDualB, gjson.GetBytes(raw.Body, "model").String())
	w.finish(ctx, tgFailure, &httpclient.Error{StatusCode: 429})
	require.False(t, a.probing)
	require.Equal(t, now, a.until, "the unattempted probe must not reopen")
	require.Len(t, b.recent, 1, "charge only the actual continuation owner")
}

// Drive the real orchestrator, pipeline, retry policy and transformer against
// the host's in-memory SQLite fixtures and a deterministic upstream.
func TestTidegatePipeline(t *testing.T) {
	ctx, client := setupTest(t)
	project := createTestProject(t, ctx, client)
	ctx = contexts.WithProjectID(ctx, project.ID)
	key := client.APIKey.Create().SetProjectID(project.ID).SetUserID(1).SetName("tidegate").SetKey("fixture-tidegate").SaveX(ctx)
	ctx = contexts.WithAPIKey(ctx, key)
	ch, rs, sys, usage := setupTestServices(t, client)
	require.NoError(t, sys.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 33, LoadBalancerStrategy: "adaptive"}))
	now := time.Unix(100, 0)
	tidegate := tgFixture(t, key.ID, &now)
	tgShared := tidegate[tgTarget].gates[tgPrimary]
	withFront := false
	run := func(failures int, success bool) []string {
		t.Helper()
		exec := &sequenceExecutor{}
		for range failures {
			exec.steps = append(exec.steps, executorStep{err: &httpclient.Error{StatusCode: 429, Body: []byte(`{"error":{"message":"busy","type":"rate_limit_error"}}`)}})
		}
		if success {
			exec.steps = append(exec.steps, executorStep{resp: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("test", tgTarget, "ok", 1, 2), Headers: http.Header{"Content-Type": {"application/json"}}}})
		}
		front, base := tgFixtureCandidate(t, 201, tgPrimary), tgFixtureCandidate(t, 202, tgPrimary, tgEast, tgWest)
		candidates := []*ChannelModelsCandidate{base}
		channels := []*biz.Channel{base.Channel}
		if withFront {
			base.Priority = 1
			candidates = []*ChannelModelsCandidate{front, base}
			channels = []*biz.Channel{front.Channel, base.Channel}
		}
		ch.SetEnabledChannelsForTest(channels)
		proc := &ChatCompletionOrchestrator{
			Plugins: PluginIntegration{Hooks: tgProvider{tidegate}}, channelSelector: &staticChannelSelector{candidates: candidates},
			Inbound: openai.NewInboundTransformer(), ChannelService: ch, RequestService: rs, UsageLogService: usage, PromptProvider: &stubPromptProvider{},
			SystemService: sys, PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
		}
		_, err := proc.Process(ctx, buildTestRequest(tgTarget, "ping", false))
		if success {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
		var models []string
		for _, r := range exec.requests {
			models = append(models, gjson.GetBytes(r.Body, "model").String())
		}
		return models
	}
	// Traffic on the same key and channel must not feed, clear or probe
	// the native route's gate. The retry belongs to the other model's own route.
	runOther := func(alias, actual string) {
		t.Helper()
		exec := &sequenceExecutor{steps: []executorStep{
			{err: &httpclient.Error{StatusCode: 429, Body: []byte(`{"error":{"message":"busy","type":"rate_limit_error"}}`)}},
			{resp: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("other", actual, "ok", 1, 2), Headers: http.Header{"Content-Type": {"application/json"}}}},
		}}
		other := tgFixtureCandidate(t, 201, actual)
		other.Models[0].RequestModel = alias
		ch.SetEnabledChannelsForTest([]*biz.Channel{other.Channel})
		proc := &ChatCompletionOrchestrator{
			Plugins: PluginIntegration{Hooks: tgProvider{tidegate}}, channelSelector: &staticChannelSelector{candidates: []*ChannelModelsCandidate{other}},
			Inbound: openai.NewInboundTransformer(), ChannelService: ch, RequestService: rs, UsageLogService: usage, PromptProvider: &stubPromptProvider{},
			SystemService: sys, PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
		}
		epoch, until, failures := tgShared.epoch, tgShared.until, len(tgShared.recent)
		_, err := proc.Process(ctx, buildTestRequest(alias, "ping", false))
		require.NoError(t, err)
		require.Len(t, exec.requests, 2)
		for _, r := range exec.requests {
			require.Equal(t, actual, gjson.GetBytes(r.Body, "model").String())
		}
		require.Equal(t, epoch, tgShared.epoch)
		require.Equal(t, until, tgShared.until)
		require.Len(t, tgShared.recent, failures)
		require.False(t, tgShared.probing)
	}
	// A single channel and a paired route both keep native retries when healthy.
	require.Equal(t, []string{tgPrimary, tgEast, tgWest}, run(2, true))
	require.Len(t, tgShared.recent, 1)
	runOther("unmanaged", "other-upstream")
	require.Equal(t, []string{tgPrimary}, run(0, true))
	require.Empty(t, tgShared.recent)
	withFront = true
	line := []string{tgPrimary, tgPrimary, tgPrimary, tgEast, tgWest}
	require.Equal(t, line, run(4, true))
	require.Equal(t, []string{tgPrimary, tgPrimary}, run(1, true))
	require.Empty(t, tgShared.recent)
	for i := 1; i <= 3; i++ {
		require.Equal(t, line[:4], run(3, true))
		if i < 3 {
			require.Len(t, tgShared.recent, i)
		}
	}
	require.Equal(t, now.Add(tgPause), tgShared.until)
	require.ElementsMatch(t, line[3:], run(2, false))
	now = now.Add(tgPause)
	probed := run(2, true)
	require.Len(t, probed, 3)
	require.Equal(t, tgPrimary, probed[0])
	require.ElementsMatch(t, line[3:], probed[1:])
	require.Equal(t, now.Add(tgPause), tgShared.until)
	now = now.Add(tgPause)
	require.Equal(t, []string{tgPrimary}, run(0, true))
	require.True(t, tgShared.until.IsZero())
	require.Equal(t, line, run(5, false))
	// A stream returned by the host is provisional. Keep the gate closed
	// to other trials until the real delivery observer has seen the terminal.
	require.Equal(t, line[:4], run(3, true))
	require.Equal(t, line[:4], run(3, true))
	require.Equal(t, now.Add(tgPause), tgShared.until)
	now = tgShared.until
	exec := &mockExecutor{streamEvents: []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"demo","object":"chat.completion.chunk","model":"nova","choices":[{"index":0,"delta":{"content":"ok"}}]}`)},
		{Data: []byte(`{"id":"demo","object":"chat.completion.chunk","model":"nova","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)},
		{Data: []byte("[DONE]")},
	}}
	front, base := tgFixtureCandidate(t, 211, tgPrimary), tgFixtureCandidate(t, 212, tgPrimary, tgEast, tgWest)
	base.Priority = 1
	ch.SetEnabledChannelsForTest([]*biz.Channel{front.Channel, base.Channel})
	proc := &ChatCompletionOrchestrator{
		Plugins: PluginIntegration{Hooks: tgProvider{tidegate}}, channelSelector: &staticChannelSelector{candidates: []*ChannelModelsCandidate{front, base}},
		Inbound: openai.NewInboundTransformer(), ChannelService: ch, RequestService: rs, UsageLogService: usage, PromptProvider: &stubPromptProvider{},
		SystemService: sys, PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
	}
	served, err := proc.Process(ctx, buildTestRequest(tgTarget, "stream", true))
	require.NoError(t, err)
	require.True(t, tgShared.probing)
	stream := served.ChatCompletionStream
	for stream.Next() {
		_ = stream.Current()
	}
	require.NoError(t, stream.Err())
	stream.(streams.DeliveryAcknowledger).AcknowledgeDelivery()
	require.NoError(t, stream.Close())
	if waiter, ok := stream.(streams.FinalizationWaiter); ok {
		waiter.WaitForFinalization()
	}
	require.True(t, tgShared.until.IsZero())
	require.False(t, tgShared.probing)
	// Reproduce an HTTP 200 + response.failed numeric error rather
	// than faking a 429 HTTP status. Use the real Responses decoder.
	rate := &tgRateExecutor{mockExecutor: exec}
	proc.PipelineFactory = pipeline.NewFactory(rate)
	responsesOut, err := responses.NewOutboundTransformer(front.Channel.BaseURL, "fixture")
	require.NoError(t, err)
	front.Channel.Outbound = responsesOut
	front.APIFormat = string(llm.APIFormatOpenAIResponse)
	front.modelAPIFormats = []string{front.APIFormat}
	for i := 1; i <= 4; i++ {
		rate.models = nil
		res, err := proc.Process(ctx, buildTestRequest(tgTarget, "SSE quota", true))
		require.NoError(t, err)
		out := res.ChatCompletionStream
		for out.Next() {
			_ = out.Current()
		}
		require.NoError(t, out.Err())
		out.(streams.DeliveryAcknowledger).AcknowledgeDelivery()
		require.NoError(t, out.Close())
		if waiter, ok := out.(streams.FinalizationWaiter); ok {
			waiter.WaitForFinalization()
		}
		if i <= 3 {
			require.Equal(t, line[:4], rate.models)
		} else {
			require.Len(t, rate.models, 1)
			require.Contains(t, []string{tgEast, tgWest}, rate.models[0])
		}
	}
	require.Equal(t, now.Add(tgPause), tgShared.until)
}

func TestTidegateManagedPipeline(t *testing.T) {
	ctx, client := setupTest(t)
	project := createTestProject(t, ctx, client)
	ctx = contexts.WithProjectID(ctx, project.ID)
	key := client.APIKey.Create().SetProjectID(project.ID).SetUserID(1).SetName("tidegate-managed-guard").SetKey("fixture-tidegate-managed").SaveX(ctx)
	ctx = contexts.WithAPIKey(ctx, key)
	ch, rs, sys, usage := setupTestServices(t, client)
	require.NoError(t, sys.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 8, LoadBalancerStrategy: "adaptive"}))
	now := time.Unix(200, 0)
	tidegate := tgFixture(t, key.ID, &now)
	tgShared := tidegate[tgTarget].gates[tgPrimary]
	tgSoloShared := tidegate[tgSoloTarget].gates[tgSoloFree]
	tgDualAShared := tidegate[tgDualTarget].gates[tgDualA]
	tgDualBShared := tidegate[tgDualTarget].gates[tgDualB]
	run := func(model string, candidates []*ChannelModelsCandidate, steps []executorStep) ([]string, error) {
		exec := &sequenceExecutor{steps: steps}
		channels := make([]*biz.Channel, 0, len(candidates))
		for _, c := range candidates {
			channels = append(channels, c.Channel)
		}
		ch.SetEnabledChannelsForTest(channels)
		proc := &ChatCompletionOrchestrator{
			Plugins: PluginIntegration{Hooks: tgProvider{tidegate}}, channelSelector: &staticChannelSelector{candidates: candidates},
			Inbound: openai.NewInboundTransformer(), ChannelService: ch, RequestService: rs, UsageLogService: usage, PromptProvider: &stubPromptProvider{},
			SystemService: sys, PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
		}
		_, err := proc.Process(ctx, buildTestRequest(model, "managed", false))
		models := make([]string, 0, len(exec.requests))
		for _, r := range exec.requests {
			models = append(models, gjson.GetBytes(r.Body, "model").String())
		}
		return models, err
	}
	failed := func() executorStep {
		return executorStep{err: &httpclient.Error{StatusCode: 429, Body: []byte(`{"error":{"message":"busy","type":"rate_limit_error"}}`)}}
	}
	succeeded := func(model string) executorStep {
		return executorStep{resp: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("managed", model, "ok", 1, 2), Headers: http.Header{"Content-Type": {"application/json"}}}}
	}

	// 同一个主模型可以在另一条渠道上再次被选中，按最后一次主模型结果计数。
	first := tgFixtureCandidate(t, 201, tgPrimary)
	first.Channel.Settings.MaxSingleChannelRetries = new(int)
	second := tgFixtureCandidate(t, 202, tgEast, tgPrimary)
	second.Priority = 1
	for range tgThreshold {
		models, err := run(tgTarget, []*ChannelModelsCandidate{first, second}, []executorStep{failed(), failed(), succeeded(tgPrimary)})
		require.NoError(t, err)
		require.Equal(t, []string{tgPrimary, tgEast, tgPrimary}, models)
	}
	require.True(t, tgShared.until.IsZero())
	require.Empty(t, tgShared.recent)

	// An existing sticky mapping can rank a fallback before the primary.
	sticky := tgFixtureCandidate(t, 202, tgEast, tgPrimary, tgWest)
	models, err := run(tgTarget, []*ChannelModelsCandidate{sticky}, []executorStep{failed(), failed(), succeeded(tgWest)})
	require.NoError(t, err)
	require.Equal(t, []string{tgEast, tgPrimary, tgWest}, models)
	require.Len(t, tgShared.recent, 1)

	soloFront := tgFixtureCandidate(t, 201, tgSoloFree)
	tgSetRequestModels(soloFront, tgSoloFree)
	soloBase := tgFixtureCandidate(t, 202, tgSoloPaid, tgSoloAlt)
	tgSetRequestModels(soloBase, tgSoloPaid, tgSoloAlt)
	soloBase.Priority = 1
	models, err = run(tgSoloTarget, []*ChannelModelsCandidate{soloFront, soloBase}, []executorStep{failed(), succeeded(tgSoloPaid)})
	require.NoError(t, err)
	require.Len(t, models, 2)
	require.Equal(t, tgSoloFree, models[0])
	require.Contains(t, []string{tgSoloPaid, tgSoloAlt}, models[1])
	require.Len(t, tgSoloShared.recent, 1)

	// The free circuit is independent from the native route and the paid fallback is
	// not retried on the same channel after its single failed dispatch.
	nativeEpoch, nativeUntil := tgShared.epoch, tgShared.until
	models, err = run(tgSoloTarget, []*ChannelModelsCandidate{soloFront, soloBase}, []executorStep{failed(), failed(), failed()})
	require.Error(t, err)
	require.Len(t, models, 3)
	require.Equal(t, nativeEpoch, tgShared.epoch)
	require.Equal(t, nativeUntil, tgShared.until)
	require.Len(t, tgSoloShared.recent, 2)
	models, err = run(tgSoloTarget, []*ChannelModelsCandidate{soloFront, soloBase}, []executorStep{failed(), failed(), failed()})
	require.Error(t, err)
	require.Len(t, models, 3)
	require.False(t, tgSoloShared.until.IsZero())
	models, err = run(tgSoloTarget, []*ChannelModelsCandidate{soloFront}, nil)
	require.Error(t, err)
	require.Empty(t, models, "no dispatch when only an open primary is authorized")
	models, err = run(tgSoloTarget, []*ChannelModelsCandidate{soloFront, soloBase}, []executorStep{succeeded(tgSoloPaid)})
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Contains(t, []string{tgSoloPaid, tgSoloAlt}, models[0], "open single-primary free circuit skips directly to paid")
	require.False(t, tgSoloShared.probing)
	now = tgSoloShared.until
	models, err = run(tgSoloTarget, []*ChannelModelsCandidate{soloFront, soloBase}, []executorStep{succeeded(tgSoloFree)})
	require.NoError(t, err)
	require.Equal(t, []string{tgSoloFree}, models)
	require.True(t, tgSoloShared.until.IsZero(), "a successful single-primary probe recovers the free tier")

	dualFront := tgFixtureCandidate(t, 201, tgDualA, tgDualB)
	tgSetRequestModels(dualFront, tgDualA, tgDualB)
	dualBase := tgFixtureCandidate(t, 202, tgDualPaid, tgDualAlt)
	tgSetRequestModels(dualBase, tgDualPaid, tgDualAlt)
	dualBase.Priority = 1
	models, err = run(tgDualTarget, []*ChannelModelsCandidate{dualFront, dualBase}, []executorStep{failed(), failed(), succeeded(tgDualPaid)})
	require.NoError(t, err)
	require.Len(t, models, 3)
	require.ElementsMatch(t, []string{tgDualA, tgDualB}, models[:2])
	require.Contains(t, []string{tgDualPaid, tgDualAlt}, models[2])

	// Drive each available free actual through three real requests. They must
	// open independently rather than sharing single-primary/the native route or each other.
	tgDualAShared.recent = nil
	tgDualBShared.recent = nil
	firstFront := tgFixtureCandidate(t, 201, tgDualA)
	tgSetRequestModels(firstFront, tgDualA)
	secondFront := tgFixtureCandidate(t, 201, tgDualB)
	tgSetRequestModels(secondFront, tgDualB)
	for range 3 {
		_, err = run(tgDualTarget, []*ChannelModelsCandidate{firstFront}, []executorStep{failed()})
		require.Error(t, err)
		_, err = run(tgDualTarget, []*ChannelModelsCandidate{secondFront}, []executorStep{failed()})
		require.Error(t, err)
	}
	require.False(t, tgDualAShared.until.IsZero())
	require.False(t, tgDualBShared.until.IsZero())
	dualUntil := tgDualAShared.until
	models, err = run(tgDualTarget, []*ChannelModelsCandidate{dualFront, dualBase}, []executorStep{succeeded(tgDualPaid)})
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Contains(t, []string{tgDualPaid, tgDualAlt}, models[0], "both open independent primary tiers use authorized paid fallback")
	now = dualUntil
	models, err = run(tgDualTarget, []*ChannelModelsCandidate{dualFront, dualBase}, []executorStep{succeeded(tgDualA)})
	require.NoError(t, err)
	require.Len(t, models, 1)
	// Whichever free actual was selected for the first probe is now closed;
	// target the remaining open actual for its own single probe.
	var remaining *ChannelModelsCandidate
	if tgDualAShared.until.IsZero() {
		remaining = secondFront
	} else {
		remaining = firstFront
	}
	models, err = run(tgDualTarget, []*ChannelModelsCandidate{remaining}, []executorStep{succeeded(remaining.Models[0].ActualModel)})
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.True(t, tgDualAShared.until.IsZero() && tgDualBShared.until.IsZero(), "each independent primary actual recovers through its own probe")
}

type tgRateExecutor struct {
	*mockExecutor

	models []string
}

func (e *tgRateExecutor) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	model := gjson.GetBytes(r.Body, "model").String()
	e.models = append(e.models, model)
	if model == tgPrimary {
		return streams.SliceStream([]*httpclient.StreamEvent{{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"object":"response","status":"failed","error":{"code":6004,"message":"quota","type":"insufficient_quota"}}}`)}}), nil
	}
	return e.mockExecutor.DoStream(ctx, r)
}

func tgResponsesFixture(t *testing.T, exec *mockExecutor) (context.Context, *ChatCompletionOrchestrator, *ChannelModelsCandidate, *tgCircuit) {
	t.Helper()
	ctx, proc, client, primary := responsesOriginGateway(t, exec)
	projectID, _ := contexts.GetProjectID(ctx)
	key := client.APIKey.Create().SetProjectID(projectID).SetName("tidegate-responses").SetKey("fixture-tidegate-responses").SaveX(ctx)
	ctx = contexts.WithAPIKey(ctx, key)
	require.NoError(t, proc.SystemService.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 2, LoadBalancerStrategy: "adaptive"}))
	tidegate := tgInstallRoute(t, proc, tgRoute{
		Model: "gpt-4", Primary: []string{"gpt-4"}, Fallback: []string{"backup"},
		Lanes: []tgLane{{key.ID, primary.Channel.ID, primary.Channel.ID + 1}},
	})
	return ctx, proc, primary, tidegate["gpt-4"].gates["gpt-4"]
}

func tgInstallRoute(t *testing.T, proc *ChatCompletionOrchestrator, route tgRoute) ModelCircuitPolicy {
	t.Helper()
	data, err := json.Marshal(tgConfig{WindowSeconds: 60, Threshold: 3, CooldownMinutes: 75, Routes: []tgRoute{route}})
	require.NoError(t, err)
	tidegate, err := ParseModelCircuitPolicy(data)
	require.NoError(t, err)
	proc.Plugins.Hooks = tgProvider{tidegate}
	return tidegate
}

// 复用宿主的内存数据库和模拟上游，验证实际选路和调度计数。
func tgRoutingFixture(t *testing.T, exec pipeline.Executor) (context.Context, *ChatCompletionOrchestrator, *ChannelModelsCandidate, *ChannelModelsCandidate, *tgCircuit) {
	t.Helper()
	ctx, proc, db, first, backup := titleGatewayWithBackup(t, exec)
	projectID, _ := contexts.GetProjectID(ctx)
	key := db.APIKey.Create().SetProjectID(projectID).SetName("tidegate-routing").SetKey("fixture-tidegate-routing").SaveX(ctx)
	ctx = contexts.WithAPIKey(ctx, key)
	policy := proc.SystemService.RetryPolicyOrDefault(ctx)
	policy.Enabled = true
	policy.LoadBalancerStrategy = biz.LoadBalancerStrategyRoundRobin
	proc.roundRobinLoadBalancer = NewLoadBalancer(proc.ChannelService, proc.ChannelService, NewRoundRobinStrategy())
	require.NoError(t, proc.SystemService.SetRetryPolicy(ctx, policy))
	route := tgRoute{
		Model: "gpt-6-luna", Primary: []string{"mapped-primary", "mapped-second"}, Fallback: []string{"entirely-different-model"},
		Lanes: []tgLane{{key.ID, first.Channel.ID, backup.Channel.ID}},
	}
	tidegate := tgInstallRoute(t, proc, route)
	return ctx, proc, first, backup, tidegate[route.Model].gates["mapped-primary"]
}

type tgSwitchExecutor struct {
	sequenceExecutor

	beforeFailure func(model string)
}

func (e *tgSwitchExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	if e.stepIdx == 0 && e.beforeFailure != nil {
		e.beforeFailure(gjson.GetBytes(request.Body, "model").String())
	}
	return e.sequenceExecutor.Do(ctx, request)
}

func TestTidegateSplitChannelRetry(t *testing.T) {
	for _, test := range []struct {
		name              string
		disable, noBackup bool
	}{
		{name: "enabled"}, {name: "disabled", disable: true}, {name: "no backup", disable: true, noBackup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			exec := &tgSwitchExecutor{}
			ctx, proc, first, _, _ := tgRoutingFixture(t, exec)
			first.Models = append(first.Models, biz.ChannelModelEntry{RequestModel: "gpt-6-luna", ActualModel: "mapped-second"})
			if test.noBackup {
				proc.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{first}}
			}
			if test.disable {
				exec.beforeFailure = func(string) {
					ent.FromContext(ctx).Channel.UpdateOneID(first.Channel.ID).SetStatus(channel.StatusDisabled).SaveX(ctx)
				}
			}
			exec.steps = []executorStep{
				{err: &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"type":"server_error","message":"busy"}}`)}},
				{resp: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"id":"resp_ok","object":"response","status":"completed","model":"gpt-6-luna","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)}},
			}
			_, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: []byte(`{"model":"gpt-6-luna","input":"hi"}`)})
			if test.noBackup {
				require.Equal(t, 503, ExtractStatusCodeFromError(err))
				require.Len(t, exec.requests, 1)
				return
			}
			require.NoError(t, err)
			require.Len(t, exec.requests, 2)
			model := func(i int) string { return gjson.GetBytes(exec.requests[i].Body, "model").String() }
			if test.disable {
				require.Equal(t, "entirely-different-model", model(1))
			} else {
				require.ElementsMatch(t, []string{"mapped-primary", "mapped-second"}, []string{model(0), model(1)})
			}
		})
	}
}

func TestTidegateSkipUnavailablePrimariesOnRetry(t *testing.T) {
	for _, test := range []struct {
		name            string
		switches        int
		probe, noBackup bool
	}{
		{name: "cooldown", switches: 1},
		{name: "probe in use", switches: 1, probe: true},
		{name: "three primaries unavailable", switches: 3},
		{name: "no backup", switches: 1, noBackup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			exec := &tgSwitchExecutor{}
			ctx, proc, first, backup, _ := tgRoutingFixture(t, exec)
			policy := proc.SystemService.RetryPolicyOrDefault(ctx)
			policy.MaxChannelRetries = test.switches
			require.NoError(t, proc.SystemService.SetRetryPolicy(ctx, policy))
			route := *proc.Plugins.Hooks.(tgProvider).routes["gpt-6-luna"]
			if test.switches == 3 {
				route.Primary = append(route.Primary, "mapped-third", "mapped-fourth")
			}
			for _, model := range route.Primary[1:] {
				first.Models = append(first.Models, biz.ChannelModelEntry{RequestModel: route.Model, ActualModel: model})
			}
			if test.noBackup {
				proc.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{first}}
			}
			gates := tgInstallRoute(t, proc, route)[route.Model].gates
			// 首发模型随机选取。等它发出请求后，再改变其余主模型的状态。
			exec.beforeFailure = func(sent string) {
				for _, model := range route.Primary {
					if model == sent {
						continue
					}
					gate := gates[model]
					for range tgThreshold {
						gate.settle(ctx, gate.enter(ctx), tgFailure, http.StatusServiceUnavailable)
					}
					if test.probe {
						gate.now = func() time.Time { return gate.until }
						require.Equal(t, tgProbe, gate.enter(ctx).phase)
					}
				}
			}
			exec.steps = []executorStep{
				{err: &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"type":"server_error","message":"busy"}}`)}},
				{resp: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"id":"resp_ok","object":"response","status":"completed","model":"gpt-6-luna","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)}},
			}
			_, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: []byte(`{"model":"gpt-6-luna","input":"hi"}`)})
			if test.noBackup {
				require.Equal(t, http.StatusServiceUnavailable, ExtractStatusCodeFromError(err))
				require.Len(t, exec.requests, 1)
			} else {
				require.NoError(t, err)
				require.Len(t, exec.requests, 2)
				require.Equal(t, route.Fallback[0], gjson.GetBytes(exec.requests[1].Body, "model").String())
			}
			sent := gjson.GetBytes(exec.requests[0].Body, "model").String()
			require.Equal(t, 1, gates[sent].snapshot().Failures)
			for _, model := range route.Primary {
				if model != sent {
					require.Equal(t, test.probe, gates[model].probing)
				}
			}
			primaryCount, err := proc.ChannelService.GetChannelMetrics(ctx, first.Channel.ID)
			require.NoError(t, err)
			require.EqualValues(t, 1, primaryCount.RequestCount)
			backupCount, err := proc.ChannelService.GetChannelMetrics(ctx, backup.Channel.ID)
			require.NoError(t, err)
			require.EqualValues(t, len(exec.requests)-1, backupCount.RequestCount)
		})
	}
}

func tgDelayedRetryFixture(t *testing.T, exec pipeline.Executor) (*tgPipe, *llm.Request) {
	t.Helper()
	now := time.Now()
	route := tgFixture(t, 101, &now)[tgDualTarget]
	front := tgFixtureCandidate(t, 201, tgDualA, tgDualB)
	base := tgFixtureCandidate(t, 202, tgDualPaid)
	base.Priority = 1
	inbound := openai.NewInboundTransformer()
	req, err := inbound.TransformRequest(t.Context(), buildTestRequest(tgDualTarget, "ping", false))
	require.NoError(t, err)
	state := &PersistenceState{
		OriginalModel: tgDualTarget, LlmRequest: req,
		ChannelModelsCandidates: []*ChannelModelsCandidate{front, base},
	}
	out := &tgOutbound{PersistentOutboundTransformer: &PersistentOutboundTransformer{state: state}, route: route}
	selector := &tgCandidateSelector{Middleware: &pipeline.DummyMiddleware{}, out: out}
	pipe := pipeline.NewFactory(exec).Pipeline(inbound, out, pipeline.WithMiddlewares(selector), pipeline.WithRetry(1, 0, time.Second))
	return &tgPipe{pipe, out}, req
}

func TestTidegateCooldownDuringRetryDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		start := time.Now()
		exec := &tgSwitchExecutor{}
		pipe, req := tgDelayedRetryFixture(t, exec)
		route := pipe.out.route
		exec.beforeFailure = func(sent string) {
			for _, model := range route.Primary {
				if model == sent {
					continue
				}
				gate := route.gates[model]
				time.AfterFunc(time.Second/2, func() {
					for range tgThreshold {
						gate.settle(ctx, gate.enter(ctx), tgFailure, http.StatusServiceUnavailable)
					}
				})
			}
		}
		exec.steps = []executorStep{
			{err: &httpclient.Error{StatusCode: 503}},
			{resp: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("retry", tgDualPaid, "ok", 1, 2)}},
		}
		_, err := pipe.ProcessPrepared(ctx, req)
		require.NoError(t, err)
		require.Equal(t, time.Second, time.Since(start))
		require.Len(t, exec.requests, 2)
		require.Equal(t, tgDualPaid, gjson.GetBytes(exec.requests[1].Body, "model").String())
	})
}

func TestTidegateBudgetStopBeforeRetryDelay(t *testing.T) {
	for _, candidateOnly := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			exec := &mockExecutor{response: &httpclient.Response{
				StatusCode: 200, Body: buildMockOpenAIResponse("retry", tgDualTarget, "ok", 1, 2),
			}}
			pipe, req := tgDelayedRetryFixture(t, exec)
			denied := &biz.BudgetDenied{Reason: "insufficient_budget", CandidateOnly: candidateOnly}
			admission := pipeline.OnRawRequest("budget-admission", func(_ context.Context, raw *httpclient.Request) (*httpclient.Request, error) {
				if pipe.out.state.CurrentCandidateIndex != 0 {
					return raw, nil
				}
				if !candidateOnly {
					pipe.out.state.BudgetStop = denied
				}
				return nil, denied
			})
			start := time.Now()
			_, err := pipe.ProcessPrepared(t.Context(), req, pipeline.WithMiddlewares(admission))
			if candidateOnly {
				require.NoError(t, err)
				require.Equal(t, time.Second, time.Since(start))
				require.EqualValues(t, 1, exec.requestCalls.Load())
				return
			}
			require.ErrorIs(t, err, denied)
			require.Zero(t, time.Since(start))
			require.Zero(t, exec.requestCalls.Load())
		})
	}
}

func TestTidegateDispatchBudgetError(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, candidateOnly := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				denied := &biz.BudgetDenied{Reason: "accounting_unavailable"}
				if candidateOnly {
					denied = &biz.BudgetDenied{Reason: "pricing_unavailable", CandidateOnly: true}
				}
				exec := &mockExecutor{err: denied}
				pipe, req := tgDelayedRetryFixture(t, exec)
				req.Stream = &stream
				start := time.Now()
				_, err := pipe.ProcessPrepared(t.Context(), req)
				require.Equal(t, http.StatusServiceUnavailable, ExtractStatusCodeFromError(err))
				for _, model := range pipe.out.route.Primary {
					require.Zero(t, pipe.out.route.gates[model].snapshot().Failures)
				}
				if candidateOnly {
					require.Equal(t, time.Second, time.Since(start))
					require.EqualValues(t, 2, exec.requestCalls.Load())
				} else {
					require.Zero(t, time.Since(start))
					require.EqualValues(t, 1, exec.requestCalls.Load())
				}
			})
		}
	}
}

// 不同档位的候选可能让请求在尝试备用渠道之后回到原渠道。
func TestTidegateReturnToChannel(t *testing.T) {
	for _, change := range []string{"disable channel", "disable credential"} {
		t.Run(change, func(t *testing.T) {
			ctx, proc, first, backup, _ := tgRoutingFixture(t, &mockExecutor{})
			client := ent.FromContext(ctx)
			client.Channel.UpdateOneID(first.Channel.ID).SetCredentials(objects.ChannelCredentials{APIKeys: []string{"fixture-old", "fixture-current"}}).SaveX(ctx)
			first.Channel = retryGuardSnapshot(t, ctx, proc.ChannelService, first.Channel.ID)
			last := *first
			last.Models = []biz.ChannelModelEntry{{RequestModel: "gpt-6-luna", ActualModel: "mapped-second"}}
			s := &PersistenceState{
				ChannelService: proc.ChannelService, CurrentCandidate: first,
				ChannelModelsCandidates: []*ChannelModelsCandidate{first, backup, &last},
				LlmRequest:              &llm.Request{Model: "gpt-6-luna"},
				Perf:                    &biz.PerformanceRecord{ChannelID: first.Channel.ID, APIKey: "fixture-old"},
			}
			w := &tgOutbound{PersistentOutboundTransformer: &PersistentOutboundTransformer{state: s}, route: proc.Plugins.Hooks.(tgProvider).routes["gpt-6-luna"]}
			require.NoError(t, w.NextChannel(ctx))
			require.Same(t, backup, s.CurrentCandidate)
			if change == "disable channel" {
				probe := w.route.gates["mapped-second"]
				probe.until = time.Now().Add(-time.Minute)
				client.Channel.UpdateOneID(first.Channel.ID).SetStatus(channel.StatusDisabled).SaveX(ctx)
				require.ErrorIs(t, w.NextChannel(ctx), errChannelUnavailableForRetry)
				require.Same(t, backup, s.CurrentCandidate)
				require.Equal(t, "ready", probe.snapshot().Phase)
				return
			}
			client.Channel.UpdateOneID(first.Channel.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "fixture-old"}}).SaveX(ctx)
			// 备用渠道恰好使用仍可用的值，不能用它判断原渠道上次尝试是否已失效。
			ctx = contexts.WithChannelAPIKey(ctx, "fixture-current")
			s.Perf = &biz.PerformanceRecord{ChannelID: backup.Channel.ID, APIKey: "fixture-current"}
			require.NoError(t, w.NextChannel(ctx))
			require.Same(t, &last, s.CurrentCandidate)
			require.NotSame(t, first.Channel, last.Channel)
			require.Equal(t, "fixture-current", authorizationCredential(t, ctx, last.Channel))
		})
	}
}

type tgObserveSelection func()

func (f tgObserveSelection) GetEnabledPrompts(context.Context, int) ([]*ent.Prompt, error) {
	f()
	return nil, nil
}

func TestTidegateHealthGateSession(t *testing.T) {
	exec := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"id":"resp_ok","object":"response","status":"completed","model":"mapped-primary","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)}}
	ctx, proc, first, backup, _ := tgRoutingFixture(t, exec)
	policy := proc.SystemService.RetryPolicyOrDefault(ctx)
	policy.LoadBalancerStrategy = biz.LoadBalancerStrategyHealthGated
	policy.TraceStickyMode = biz.TraceStickyPreferPreviousChannel
	policy.HealthGate.OwnerFailoverThreshold = 2
	require.NoError(t, proc.SystemService.SetRetryPolicy(ctx, policy))
	// 会话原渠道已禁用复用且不在本次候选内，宿主仍需查询它的当前设置。
	backup.Channel.Settings = &objects.ChannelSettings{DisableSessionReuse: true}
	proc.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{first}}
	ctx = contexts.WithTrace(ctx, &ent.Trace{ID: 10, ThreadID: 20})
	setHealthGateSessionOwner(proc.RequestService, ctx, 20, 10, biz.SessionOwner{ChannelID: backup.Channel.ID})
	proc.Plugins.Hooks.(tgProvider).routes["gpt-6-luna"].Lanes[0].Front = first.Channel.ID + 100
	// 未命中路由时，进入选路后的提示词处理前应已完成首选计数。
	var selected int64
	proc.PromptProvider = tgObserveSelection(func() {
		metrics, err := proc.ChannelService.GetChannelMetrics(ctx, first.Channel.ID)
		require.NoError(t, err)
		selected = metrics.RequestCount
	})
	_, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: []byte(`{"model":"gpt-6-luna","input":"hi"}`)})
	require.NoError(t, err)
	require.EqualValues(t, 1, selected)
	owner, found, err := proc.RequestService.GetSessionOwner(ctx, 20, 10)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, first.Channel.ID, owner.ChannelID)
}

func TestTidegateTitleSelection(t *testing.T) {
	for _, test := range []struct {
		name                 string
		mixed, open, limited bool
		want                 []string
	}{
		{name: "normal", want: []string{"mapped-primary"}},
		{name: "open", open: true, want: []string{"entirely-different-model"}},
		{name: "mixed bypasses circuit", mixed: true, open: true, want: []string{"mapped-primary"}},
		{name: "mixed ignores 429", mixed: true, limited: true, want: []string{"mapped-primary", "entirely-different-model"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			exec := &titleTestExecutor{}
			ctx, proc, first, backup, gate := tgRoutingFixture(t, exec)
			if test.mixed {
				proc.Plugins.Hooks.(tgProvider).routes["gpt-6-luna"].Lanes[0].Base = backup.Channel.ID + 100
			}
			if test.open {
				gate.until = time.Now().Add(time.Hour)
			}
			if test.limited {
				exec.startErrors = map[string]error{"mapped-primary": &httpclient.Error{StatusCode: 429}}
			}
			req := &httpclient.Request{Method: "POST", Headers: http.Header{"X-Codex-Turn-Metadata": {`{"thread_source":"thread_title"}`}}, Body: []byte(`{"model":"gpt-6-luna","stream":true,"input":"title"}`)}
			res, err := proc.Process(ctx, req)
			require.NoError(t, err)
			s := res.ChatCompletionStream
			for s.Next() {
				_ = s.Current()
			}
			if ack, ok := s.(streams.DeliveryAcknowledger); ok {
				ack.AcknowledgeDelivery()
			}
			require.NoError(t, s.Close())
			exec.mu.Lock()
			defer exec.mu.Unlock()
			require.Equal(t, test.want, exec.models)
			require.Empty(t, gate.recent)
			if !test.mixed {
				primaryCount, err := proc.ChannelService.GetChannelMetrics(ctx, first.Channel.ID)
				require.NoError(t, err)
				backupCount, err := proc.ChannelService.GetChannelMetrics(ctx, backup.Channel.ID)
				require.NoError(t, err)
				if test.open {
					require.Zero(t, primaryCount.RequestCount)
					require.EqualValues(t, 1, backupCount.RequestCount)
				} else {
					require.EqualValues(t, 1, primaryCount.RequestCount)
					require.Zero(t, backupCount.RequestCount)
				}
			}
		})
	}
}

type tgSkippedRetry struct {
	preparedRequestPipeline

	out  *tgOutbound
	skip error
}

func (p tgSkippedRetry) ProcessPrepared(context.Context, *llm.Request, ...pipeline.Option) (*pipeline.Result, error) {
	p.out.onPrimary = true
	p.out.FinishDispatchAttempt(&httpclient.Error{StatusCode: 429})
	p.out.FinishDispatchAttempt(p.skip)
	return nil, p.skip
}

func TestTidegateNativeSkipKeepsLastDispatch(t *testing.T) {
	for _, skip := range []error{errSkipCandidateByCircuitBreaker, errSkipCandidateByHealthGate} {
		now := time.Unix(1, 0)
		route := tgFixture(t, 101, &now)[tgTarget]
		out := &tgOutbound{PersistentOutboundTransformer: &PersistentOutboundTransformer{state: &PersistenceState{}}, route: route}
		pipe := tgPipe{tgSkippedRetry{out: out, skip: skip}, out}
		_, err := pipe.ProcessPrepared(t.Context(), &llm.Request{})
		require.ErrorIs(t, err, skip)
		require.Equal(t, 1, route.gates[tgPrimary].snapshot().Failures, skip.Error())
	}
}

func TestTidegateNativeCooldown(t *testing.T) {
	exec := &mockExecutor{err: &httpclient.Error{StatusCode: 429, Headers: http.Header{"Retry-After": {"10"}}, Body: []byte(`{"error":{"type":"rate_limit_exceeded","message":"limited"}}`)}}
	ctx, proc, first, gate := tgResponsesFixture(t, exec)
	proc.Plugins.Hooks.(tgProvider).routes["gpt-4"].NativeRetries = true
	retries := 1
	first.Channel.Settings = &objects.ChannelSettings{MaxSingleChannelRetries: &retries, RetryableStatusCodes: []int{429}}
	send := func() {
		_, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: []byte(`{"model":"gpt-4","input":"hi"}`)})
		require.Error(t, err)
		require.True(t, isLocalAdmissionError(err))
	}
	proc.rateLimitTracker = NewChannelRequestTracker()
	proc.rateLimitTracker.SetCooldown(first.Channel.ID, time.Now().Add(time.Minute))
	send()
	require.Zero(t, exec.requestCalls.Load())
	require.Empty(t, gate.recent)
	for range tgThreshold + 1 {
		// 每笔请求开始时上次冷却已结束，只有本笔的同渠道重试会被本地拦截。
		proc.rateLimitTracker = NewChannelRequestTracker()
		send()
	}
	require.True(t, gate.until.After(time.Now()))
	require.EqualValues(t, tgThreshold, exec.requestCalls.Load())
}

func TestTidegateResponsesQuotaUsage(t *testing.T) {
	for _, tc := range []struct {
		name, code  string
		afterOutput bool
	}{
		{"before output", `"6004"`, false},
		{"after output", `"6004"`, true},
		{"numeric code", "6004", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &mockExecutor{}
			ctx, proc, _, gate := tgResponsesFixture(t, exec)
			exec.streamEvents = []*httpclient.StreamEvent{
				{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"gpt-4","output":[]}}`)},
			}
			if tc.afterOutput {
				exec.streamEvents = append(exec.streamEvents, &httpclient.StreamEvent{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"hello","output_index":0,"content_index":0,"item_id":"msg_1"}`)})
			}
			exec.streamEvents = append(exec.streamEvents, &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"id":"resp_1","object":"response","status":"failed","model":"gpt-4","error":{"code":` + tc.code + `,"type":"insufficient_quota","message":"quota"},"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)})
			body := []byte(`{"model":"gpt-4","input":"hi","stream":true}`)
			res, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: body, JSONBody: body})
			if tc.afterOutput {
				require.NoError(t, err)
				s := res.ChatCompletionStream
				var kinds []string
				for s.Next() {
					kinds = append(kinds, gjson.GetBytes(s.Current().Data, "type").String())
				}
				require.NoError(t, s.Close())
				require.Contains(t, kinds, "response.failed")
			} else {
				require.Equal(t, http.StatusTooManyRequests, ExtractStatusCodeFromError(err))
			}
			require.EqualValues(t, 1, exec.requestCalls.Load())
			require.Len(t, gate.recent, 1)
			usage, err := ent.FromContext(ctx).UsageLog.Query().Only(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, usage.PromptTokens)
			require.EqualValues(t, 2, usage.CompletionTokens)
			require.EqualValues(t, 3, usage.TotalTokens)
		})
	}
}

func TestTidegateIncompleteResponses(t *testing.T) {
	for _, reason := range []string{"max_output_tokens", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			exec := &mockExecutor{}
			ctx, proc, _, gate := tgResponsesFixture(t, exec)
			exec.response = &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"id":"resp_1","object":"response","status":"incomplete","model":"gpt-4","error":null,"incomplete_details":{"reason":"` + reason + `"},"output":[],"usage":{"input_tokens":1,"output_tokens":16,"total_tokens":17}}`)}
			body := []byte(`{"model":"gpt-4","input":"hi","max_output_tokens":16}`)
			for range tgThreshold + 1 {
				_, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: body, JSONBody: body})
				require.NoError(t, err)
			}
			require.EqualValues(t, tgThreshold+1, exec.requestCalls.Load())
			require.Empty(t, gate.recent)
			require.True(t, gate.until.IsZero())
		})
	}
}

func TestTidegatePrefersRequestedTier(t *testing.T) {
	exec := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"id":"resp_1","object":"response","status":"completed","model":"backup","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)}}
	ctx, proc, primary, gate := tgResponsesFixture(t, exec)
	primary.Channel.Settings = &objects.ChannelSettings{
		ResponsesTierRoutingEnabled: true, ResponsesServiceTierOverride: objects.ResponsesServiceTierSupported,
		ResponsesTierSupport: &objects.ResponsesTierSupport{AllowDowngrade: true},
	}
	backup := *primary
	row := *primary.Channel.Channel
	row.ID++
	row.Settings = &objects.ChannelSettings{
		ResponsesTierRoutingEnabled: true, ResponsesServiceTierOverride: objects.ResponsesServiceTierSupported,
		ResponsesTierSupport: &objects.ResponsesTierSupport{Fast: true, AllowDowngrade: true},
	}
	backup.Channel = &biz.Channel{Channel: &row, Outbound: primary.Channel.Outbound}
	backup.Models = []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "backup"}}
	backup.Priority = 1
	proc.channelSelector = &staticChannelSelector{candidates: []*ChannelModelsCandidate{primary, &backup}}
	proc.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{primary.Channel, backup.Channel})
	body := []byte(`{"model":"gpt-4","input":"hi","service_tier":"priority"}`)
	_, err := proc.Process(ctx, &httpclient.Request{Method: "POST", Body: body, JSONBody: body})
	require.NoError(t, err)
	require.Equal(t, "backup", gjson.GetBytes(exec.lastRequest.Body, "model").String())
	require.Equal(t, "priority", objects.ServiceTierValue(exec.lastRequest.Body))
	require.Empty(t, gate.recent)
}

func TestTidegateFrame(t *testing.T) {
	for _, raw := range []string{
		`{"error":{"code":"6004"}}`, `{"error":{"code":429}}`, `{"error":{"type":"rate_limit_error"}}`,
		`{"type":"error","code":"rate_limit_error","message":"busy"}`,
		`{"type":"error","error":{"code":"rate_limit_exceeded"}}`,
		`{"type":"error","error":{"type":"rate_limit_exceeded"}}`,
	} {
		_, err := tgReadEvent(&httpclient.StreamEvent{Data: []byte(raw)}, true)
		require.Equal(t, 429, ExtractStatusCodeFromError(err))
	}
	for _, raw := range []string{
		`{"type":"response.failed","response":{"error":{"code":6000}}}`,
		`{"response":{"error":{"statusCode":429}}}`,
	} {
		event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(raw)}
		_, err := tgReadEvent(event, false)
		require.Equal(t, 429, ExtractStatusCodeFromError(err))
		got, err := tgReadEvent(event, true)
		require.NoError(t, err)
		require.Equal(t, raw, string(event.Data))
		require.Equal(t, "response.failed", gjson.GetBytes(got.Data, "type").String())
		require.EqualValues(t, 429, gjson.GetBytes(got.Data, "status").Int())
		require.Equal(t, gjson.String, gjson.GetBytes(got.Data, "response.error.code").Type)
	}
	for _, raw := range []string{
		`{"error":{"code":400,"message":"6004"}}`, `{"type":"response.output_text.delta","delta":"6004"}`,
		`{"type":"response.output_text.delta","delta":"error","code":"rate_limit_exceeded"}`,
		`{"type":"error","code":"invalid_request_error","message":"rate_limit_exceeded"}`,
		`{"type":"response.completed","response":{"error":null}}`, `{"error":{"code":6004}`, `[DONE]`,
	} {
		event := &httpclient.StreamEvent{Data: []byte(raw)}
		got, err := tgReadEvent(event, true)
		require.NoError(t, err)
		require.Same(t, event, got)
	}
}

func TestTidegateStream(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	g := &tgCircuit{window: tgWindow, pause: tgPause, threshold: tgThreshold, now: func() time.Time { return now }, until: now}
	w := &tgOutbound{PersistentOutboundTransformer: &PersistentOutboundTransformer{state: &PersistenceState{}}, gate: g, ticket: g.enter(ctx), active: true, onPrimary: true}
	s := &tgStream{Stream: streams.SliceStream([]*httpclient.StreamEvent{}), w: w, ctx: ctx}
	require.Equal(t, tgBypass, g.enter(ctx).phase)
	w.state.StreamCompleted = true
	require.NoError(t, s.Close())
	require.NoError(t, s.Close())
	require.Equal(t, tgNormal, g.enter(ctx).phase)
}

func TestTidegateCustomPolicyAndStatus(t *testing.T) {
	ctx := t.Context()
	cfg := tgConfig{WindowSeconds: 5, Threshold: 2, CooldownMinutes: 1, Routes: []tgRoute{
		{Model: "chat", Lanes: []tgLane{{12, 8, 16}}, Primary: []string{"chat-pro", "chat-fast"}, Fallback: []string{"backup"}},
	}}
	parse := func() (ModelCircuitPolicy, error) {
		b, err := json.Marshal(cfg)
		require.NoError(t, err)
		return ParseModelCircuitPolicy(b)
	}
	routes, err := parse()
	require.NoError(t, err)
	g := routes["chat"].gates["chat-pro"]
	now := time.Unix(120, 0)
	g.now = func() time.Time { return now }
	fail := func() { g.settle(ctx, g.enter(ctx), tgFailure, 429) }
	fail()
	now = now.Add(6 * time.Second)
	require.Zero(t, routes.Snapshot()[0].Failures)
	fail()
	require.Equal(t, 1, routes.Snapshot()[0].Failures)
	fail()
	status := routes.Snapshot()
	require.Len(t, status, 2)
	require.Equal(t, "open", status[0].Phase)
	require.Equal(t, 2, status[0].Failures)
	require.Equal(t, now.Add(time.Minute), *status[0].RetryAt)
	require.Equal(t, "normal", status[1].Phase)
	now = now.Add(time.Minute)
	require.Equal(t, "ready", routes.Snapshot()[0].Phase)
	probe := g.enter(ctx)
	require.Equal(t, tgProbe, probe.phase)
	require.Equal(t, "probing", routes.Snapshot()[0].Phase)
	g.settle(ctx, probe, tgSuccess, 200)
	require.Equal(t, &ModelCircuitStatus{RequestModel: "chat", PrimaryModel: "chat-pro", Phase: "normal"}, routes.Snapshot()[0])
	cfg.Threshold = 0
	_, err = parse()
	require.Error(t, err)
}
