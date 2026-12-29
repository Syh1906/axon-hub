package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/replyrule"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/gemini"
)

const noticeRules = `{"mode":"custom","rules":[{"name":"Suspension","enabled":true,"stage":"first","normalize":true,"prefixes":["image This service has been disabled","This service has been disabled"],"conditions":[{"field":"text","match":"contains","value":"violation of Terms of Service."},{"field":"text","match":"contains","value":"https://antigravity.google.com/appeal"}],"actions":[{"kind":"log"},{"kind":"error","status":502,"message":"Model unavailable","code":"model_unavailable"}]}]}`

func noticeChunk(t *testing.T, text string, terminal bool) []byte {
	t.Helper()
	c := map[string]any{"index": 0, "content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}}}
	if terminal {
		c["finishReason"] = "STOP"
	}
	data, err := json.Marshal(map[string]any{"candidates": []any{c}, "responseId": "reply-1"})
	require.NoError(t, err)
	return data
}

func TestGeminiReplyRuleBeforePassThrough(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, pass := range []bool{false, true} {
			name := map[bool]string{true: "stream", false: "json"}[streaming] + "/" + map[bool]string{true: "passthrough", false: "converted"}[pass]
			t.Run(name, func(t *testing.T) {
				ctx, client := setupTest(t)
				project := createTestProject(t, ctx, client)
				ctx = contexts.WithProjectID(ctx, project.ID)
				ch := client.Channel.Create().SetType(channel.TypeGemini).SetName("Gemini").SetBaseURL("https://example.invalid").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"gpt-4"}).SetDefaultTestModel("gpt-4").SetSettings(&objects.ChannelSettings{PassThroughBody: &pass}).SaveX(ctx)
				out, err := gemini.NewOutboundTransformer(ch.BaseURL, "fixture")
				require.NoError(t, err)
				fragments := []string{"\nimage\u00a0This\u00a0serv", "ice has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.\n\nSubmit Appeal: [https://anti", "gravity.google.com/appeal\n](https://antigravity.google.com/appeal\n)"}
				fragments[len(fragments)-1] += " api_key=never-store-this"
				ex := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: noticeChunk(t, strings.Join(fragments, ""), true)}}
				for i, s := range fragments {
					ex.streamEvents = append(ex.streamEvents, &httpclient.StreamEvent{Data: noticeChunk(t, s, i == len(fragments)-1)})
				}
				chs := channelsToTestCandidates([]*biz.Channel{{Channel: ch, Outbound: out}, {Channel: ch, Outbound: out}}, "gpt-4")
				orch := newTestOrchestrator(t, &staticChannelSelector{candidates: chs}, client, ex)
				orch.Inbound = gemini.NewInboundTransformer()
				policy := orch.SystemService.StoragePolicyOrDefault(ctx)
				policy.StoreResponseBody = !pass
				require.NoError(t, orch.SystemService.SetStoragePolicy(ctx, policy))
				require.NoError(t, orch.SystemService.SaveReplyRules(ctx, 0, []byte(noticeRules)))
				require.NoError(t, orch.SystemService.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 1, MaxSingleChannelRetries: 1}))
				path := "/v1beta/models/gpt-4:generateContent"
				if streaming {
					path = "/v1beta/models/gpt-4:streamGenerateContent"
				}
				req := &httpclient.Request{Method: "POST", Path: path, URL: path, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)}
				result, err := orch.Process(ctx, req)
				var failure *ReplyRuleError
				require.ErrorAs(t, err, &failure)
				require.Nil(t, result.ChatCompletionStream)
				require.EqualValues(t, 1, ex.requestCalls.Load())
				clientError := orch.Inbound.TransformError(ctx, err)
				require.Equal(t, 502, clientError.StatusCode)
				require.Contains(t, string(clientError.Body), "Model unavailable")
				require.NotContains(t, string(clientError.Body), "appeal")
				execution := client.RequestExecution.Query().OnlyX(ctx)
				require.Contains(t, execution.Selection.ReplyRules, "Suspension")
				require.NotNil(t, execution.Failure)
				if policy.StoreResponseBody {
					require.Contains(t, execution.Failure.Body, "https://antigravity.google.com/appeal")
					require.NotContains(t, execution.Failure.Body, "never-store-this")
				} else {
					require.Empty(t, execution.Failure.Body)
				}
				require.Equal(t, 200, *execution.ResponseStatusCode)
				info := ExtractErrorInfo(err)
				require.Equal(t, 200, *info.StatusCode)
				require.Equal(t, "reply_rule", info.Failure.Type)
				require.NoError(t, orch.SystemService.SaveReplyRules(ctx, ch.ID, []byte(`{"mode":"off","rules":[]}`)))
				result, err = orch.Process(ctx, req)
				require.NoError(t, err)
				if result.ChatCompletionStream != nil {
					defer result.ChatCompletionStream.Close()
					var seen strings.Builder
					for result.ChatCompletionStream.Next() {
						seen.Write(result.ChatCompletionStream.Current().Data)
					}
					require.Contains(t, seen.String(), "appeal")
				} else {
					require.Contains(t, string(result.ChatCompletion.Body), "appeal")
				}
			})
		}
	}
}

type timedReplySource struct {
	data    chan *httpclient.StreamEvent
	current *httpclient.StreamEvent
}

func (s *timedReplySource) Next() bool                       { s.current = <-s.data; return s.current != nil }
func (s *timedReplySource) Current() *httpclient.StreamEvent { return s.current }
func (s *timedReplySource) Err() error                       { return nil }
func (s *timedReplySource) Close() error                     { return nil }

func TestReplyRuleTimeoutPassPreservesNextRead(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(noticeRules))
	require.NoError(t, err)
	cfg = replyrule.Effective(cfg, replyrule.Config{})
	cfg.WaitMS = 5
	m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
	src := &timedReplySource{data: make(chan *httpclient.StreamEvent, 3)}
	first := &httpclient.StreamEvent{Data: noticeChunk(t, "image This", false)}
	src.data <- first
	done := make(chan streams.Stream[*httpclient.StreamEvent], 1)
	go func() { s, _ := m.inspectFirst(context.Background(), src, nil); done <- s }()
	var s streams.Stream[*httpclient.StreamEvent]
	select {
	case s = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("inspection did not release the pending prefix")
	}
	second := &httpclient.StreamEvent{Data: noticeChunk(t, " image is fine", false)}
	third := &httpclient.StreamEvent{Data: noticeChunk(t, ".", true)}
	src.data <- second
	src.data <- third
	close(src.data)
	for _, want := range []*httpclient.StreamEvent{first, second, third} {
		require.True(t, s.Next())
		require.Same(t, want, s.Current())
	}
	require.False(t, s.Next())
	require.NoError(t, s.Err())
	require.NoError(t, s.Close())
}

func TestReplyRuleWhitespaceTimeoutKeepsChecking(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(noticeRules))
	require.NoError(t, err)
	cfg = replyrule.Effective(cfg, replyrule.Config{})
	cfg.WaitMS = 10
	cfg.Rules[0].RejectIncomplete = true
	for _, tc := range []struct {
		name, tail string
		blocked    bool
	}{
		{"notice", "image This service has been disabled in this account for violation of Terms of Service. https://antigravity.google.com/appeal", true},
		{"ordinary", "Read https://antigravity.google.com/appeal for details.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
			src := &timedReplySource{data: make(chan *httpclient.StreamEvent, 4)}
			src.data <- &httpclient.StreamEvent{Data: noticeChunk(t, "\n", false)}
			s, err := m.OnOutboundRawStream(t.Context(), src)
			require.NoError(t, err)
			defer s.Close()
			src.data <- &httpclient.StreamEvent{Data: noticeChunk(t, "\u00a0", false)}
			src.data <- &httpclient.StreamEvent{Data: noticeChunk(t, tc.tail, true)}
			close(src.data)
			var got strings.Builder
			for s.Next() {
				for _, part := range replyrule.TextParts(s.Current().Data) {
					got.WriteString(part.Text)
				}
			}
			if tc.blocked {
				var ruled *ReplyRuleError
				require.ErrorAs(t, s.Err(), &ruled)
				require.Equal(t, "\n\u00a0", got.String())
			} else {
				require.NoError(t, s.Err())
				require.Equal(t, "\n\u00a0"+tc.tail, got.String())
			}
		})
	}
}

type failingReplyExecutor struct{ mockExecutor }

func (e *failingReplyExecutor) DoStream(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	src, err := e.mockExecutor.DoStream(ctx, req)
	if err != nil {
		return nil, err
	}
	return streams.MapErr(src, func(ev *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
		if ev == nil {
			return nil, &llm.ResponseError{StatusCode: 502, Detail: llm.ErrorDetail{Message: "provider diagnostic"}}
		}
		return ev, nil
	}), nil
}

func TestReplyRuleFinalAfterDelivery(t *testing.T) {
	ctx, client := setupTest(t)
	project := createTestProject(t, ctx, client)
	ctx = contexts.WithProjectID(ctx, project.ID)
	pass := true
	ch := client.Channel.Create().SetType(channel.TypeGemini).SetName("Gemini").SetBaseURL("https://example.invalid").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"gpt-4"}).SetDefaultTestModel("gpt-4").SetSettings(&objects.ChannelSettings{PassThroughBody: &pass}).SaveX(ctx)
	out, err := gemini.NewOutboundTransformer(ch.BaseURL, "fixture")
	require.NoError(t, err)
	ex := &failingReplyExecutor{mockExecutor{streamEvents: []*httpclient.StreamEvent{{Data: noticeChunk(t, "previous", false)}, nil}}}
	orch := newTestOrchestrator(t, &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: ch, Outbound: out}}, "gpt-4")}, client, ex)
	orch.Inbound = gemini.NewInboundTransformer()
	require.NoError(t, orch.SystemService.SaveReplyRules(ctx, 0, []byte(`{"mode":"custom","rules":[{"enabled":true,"name":"final","stage":"final","conditions":[{"field":"error","match":"exact","value":"provider diagnostic"}],"actions":[{"kind":"error","status":503,"message":"safe"}]}]}`)))
	path := "/v1beta/models/gpt-4:streamGenerateContent"
	result, err := orch.Process(ctx, &httpclient.Request{Method: "POST", Path: path, URL: path, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)})
	require.NoError(t, err)
	stream := result.ChatCompletionStream
	defer stream.Close()
	var delivered strings.Builder
	for stream.Next() {
		delivered.Write(stream.Current().Data)
	}
	require.Contains(t, delivered.String(), "previous")
	var ruled *ReplyRuleError
	require.ErrorAs(t, stream.Err(), &ruled)
	require.Equal(t, "safe", ruled.Error())
	require.Same(t, stream.Err(), stream.Err())
	require.NotContains(t, delivered.String(), "provider diagnostic")
}

func TestReplyRuleRetrySeesEarlierMatchesOnlyInCurrentAttempt(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(`{"mode":"custom","rules":[{"name":"audit","enabled":true,"stage":"received","conditions":[{"field":"status","match":"exact","value":"403"}],"actions":[{"kind":"log"}]},{"name":"block","enabled":true,"stage":"received","conditions":[{"field":"status","match":"exact","value":"403"}],"actions":[{"kind":"error","status":503,"message":"service unavailable","retry":true}]},{"name":"stop","enabled":true,"stage":"retry","conditions":[{"field":"matchedRule","match":"exact","value":"audit"},{"field":"matchedRule","match":"regex","value":"^block$"},{"field":"status","match":"exact","value":"403"}],"actions":[{"kind":"error","status":502,"message":"stop"}]}]}`))
	require.NoError(t, err)
	m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
	raw := &httpclient.Error{StatusCode: 403, Body: []byte(`{"error":{"message":"upstream notice"}}`)}
	classified := m.applyError(t.Context(), replyrule.Received, raw, raw)
	failed := m.applyError(t.Context(), replyrule.Retry, classified, nil)
	var ruled *ReplyRuleError
	require.ErrorAs(t, failed, &ruled)
	require.Equal(t, "stop", ruled.Name)
	_, err = m.prepareAttempt(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	m.config = cfg
	require.Same(t, raw, m.applyError(t.Context(), replyrule.Retry, raw, nil))
}

func TestReplyRuleFinalProtocolEvents(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(`{"mode":"custom","rules":[{"name":"final","enabled":true,"stage":"final","conditions":[{"field":"error","match":"exact","value":"provider detail"}],"actions":[{"kind":"error","status":503,"message":"maintenance"}]}]}`))
	require.NoError(t, err)
	for _, tc := range []struct {
		event  string
		reject bool
	}{
		{`{"type":"response.failed","response":{"status":"failed","error":{"message":"provider detail"}}}`, true},
		{`{"type":"error","message":"provider detail"}`, true},
		{`{"error":{"code":502,"message":"provider detail"}}`, true},
		{`{"type":"response.output_text.delta","delta":"provider detail"}`, false},
		{`{"type":"error","message":"other"}`, false},
	} {
		m := &replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
		stream := &finalReplyStream{ctx: t.Context(), rules: m, Stream: streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(tc.event)}})}
		if tc.reject {
			require.False(t, stream.Next())
			var failure *ReplyRuleError
			require.ErrorAs(t, stream.Err(), &failure)
			require.Equal(t, "maintenance", failure.Error())
		} else {
			require.True(t, stream.Next())
			require.Equal(t, tc.event, string(stream.Current().Data))
			require.False(t, stream.Next())
			require.NoError(t, stream.Err())
		}
		require.NoError(t, stream.Close())
	}
}

func TestReplyRuleFinalPreservesCancellationAndClose(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(`{"mode":"custom","rules":[{"name":"all errors","enabled":true,"stage":"final","conditions":[{"field":"error","match":"regex","value":".+"}],"actions":[{"kind":"error","status":503,"message":"rewritten"}]}]}`))
	require.NoError(t, err)
	for _, original := range []error{context.Canceled, context.DeadlineExceeded, biz.ErrRequestInterrupted, httpclient.ErrRequestMayHaveExecuted} {
		source := &conversionErrorStream{source: streams.SliceStream([]*llm.Response{}), err: original}
		rules := &replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
		stream := &finalReplyStream{Stream: source, ctx: t.Context(), rules: rules}
		require.False(t, stream.Next())
		require.Equal(t, original, stream.Err())
		require.Empty(t, rules.matched)
		require.NoError(t, stream.Close())
		require.True(t, source.closed)
	}
}

func TestReplyRuleEventKeepsTerminalAndToolData(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(`{"mode":"custom","rules":[{"enabled":true,"name":"hide text","stage":"event","conditions":[{"field":"text","match":"exact","value":"private"}],"actions":[{"kind":"replace","message":"public"}]}]}`))
	require.NoError(t, err)
	m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
	ev := &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"private"},{"functionCall":{"name":"private"}}]},"finishReason":"STOP"}]}`)}
	s := m.inspectEvents(context.Background(), streams.SliceStream([]*httpclient.StreamEvent{ev}), nil)
	require.True(t, s.Next())
	require.JSONEq(t, `{"candidates":[{"content":{"parts":[{"text":"public"},{"functionCall":{"name":"private"}}]},"finishReason":"STOP"}]}`, string(s.Current().Data))
	require.Contains(t, string(ev.Data), `"text":"private"`)
}

func TestReplyRuleStagesOnErrors(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(`{"mode":"custom","rules":[{"enabled":true,"name":"upstream","stage":"received","conditions":[{"field":"header","path":"X-Provider","match":"exact","value":"example"}],"actions":[{"kind":"error","status":503,"message":"temporarily unavailable","retry":true}]},{"enabled":true,"name":"retry","stage":"retry","conditions":[{"field":"attempt","match":"exact","value":"2"}],"actions":[{"kind":"error","status":502,"message":"last attempt"}]},{"enabled":true,"name":"final","stage":"final","conditions":[{"field":"status","match":"exact","value":"502"}],"actions":[{"kind":"error","status":409,"message":"finished","body":{"error":{"message":"finished"}}}]}]}`))
	require.NoError(t, err)
	o := &PersistentOutboundTransformer{state: &PersistenceState{OutboundAttempt: 2}}
	m := &replyRuleMiddleware{config: cfg, outbound: o}
	o.replyRules = m
	raw := &httpclient.Error{StatusCode: 403, Body: []byte(`{"error":{"message":"provider detail"}}`), Headers: http.Header{"X-Provider": {"example"}}}
	failed := m.applyError(t.Context(), replyrule.Received, raw, raw)
	var f *ReplyRuleError
	require.ErrorAs(t, failed, &f)
	require.False(t, f.StopRetry())
	failed = o.BeforeUpstreamRetry(t.Context(), failed)
	require.ErrorAs(t, failed, &f)
	require.True(t, f.StopRetry())
	failed = m.applyError(t.Context(), replyrule.Final, failed, nil)
	require.ErrorAs(t, failed, &f)
	require.Equal(t, "final", f.Name)
	require.NotContains(t, failed.Error(), "provider detail")
	var resp *llm.ResponseError
	require.True(t, errors.As(failed, &resp))
	require.Equal(t, 409, resp.StatusCode)
}

func TestReplyRulesPreserveOnlyConfirmedLocalWebSocketRejections(t *testing.T) {
	for _, stage := range []replyrule.Stage{replyrule.Received, replyrule.Retry, replyrule.Final} {
		for _, tc := range []struct {
			name   string
			status int
			cause  error
		}{
			{"size", 413, httpclient.ErrWebSocketMessageTooLarge},
			{"protection", 503, httpclient.ErrWebSocketDialProtected},
			{"upload budget", 503, httpclient.ErrHTTPUploadBudget},
		} {
			t.Run(string(stage)+"/"+tc.name, func(t *testing.T) {
				cfg, err := replyrule.Parse(fmt.Appendf(nil, `{"mode":"custom","rules":[{"enabled":true,"name":"rewrite","stage":%q,"conditions":[{"field":"status","match":"exact","value":%q}],"actions":[{"kind":"error","status":409,"code":"rewritten","message":"rewritten"}]}]}`, stage, fmt.Sprint(tc.status)))
				require.NoError(t, err)
				outbound := &PersistentOutboundTransformer{state: &PersistenceState{}}
				rules := &replyRuleMiddleware{config: cfg, outbound: outbound}
				outbound.replyRules = rules
				local := &llm.ResponseError{StatusCode: tc.status, Cause: errors.Join(tc.cause, httpclient.ErrRequestNotSent)}
				result := rules.applyError(t.Context(), stage, local, nil)
				require.Same(t, local, result)
				require.ErrorIs(t, result, tc.cause)
				require.Empty(t, rules.matched)
				require.Equal(t, biz.HealthGateOutcomeNeutral, classifyHealthGateOutcome(t.Context(), result))
				require.Equal(t, tgNeutral, tgClassify(t.Context(), result))
				for _, cause := range []error{tc.cause, httpclient.ErrRequestNotSent, errors.Join(tc.cause, httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted)} {
					remote := &llm.ResponseError{StatusCode: tc.status, Cause: cause}
					var ruled *ReplyRuleError
					require.ErrorAs(t, rules.applyError(t.Context(), stage, remote, nil), &ruled, "the exemption must not cover remote or uncertain execution")
					require.Equal(t, "rewrite", ruled.Name)
				}
			})
		}
	}
}

func TestReplyRuleAmbiguousPrefixAtLimit(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(noticeRules))
	require.NoError(t, err)
	cfg = replyrule.Effective(cfg, replyrule.Config{})
	cfg.Rules[0].RejectIncomplete = true
	cfg.MaxBytes = 1
	m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
	for _, tc := range []struct {
		text    string
		blocked bool
	}{
		{"image This service", true}, {"This service is healthy", false}, {"Here is the appeal link", false},
	} {
		src := streams.SliceStream([]*httpclient.StreamEvent{{Data: noticeChunk(t, tc.text, false)}})
		stream, err := m.inspectFirst(t.Context(), src, nil)
		if tc.blocked {
			var failure *ReplyRuleError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, "Model unavailable", failure.Error())
			require.Nil(t, stream)
		} else {
			require.NoError(t, err)
			require.True(t, stream.Next())
		}
	}
}

func TestReplyRuleInspectsTextAfterMetadataWasReleased(t *testing.T) {
	cfg, err := replyrule.Parse([]byte(noticeRules))
	require.NoError(t, err)
	cfg = replyrule.Effective(cfg, replyrule.Config{})
	cfg.MaxBytes = 10
	m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: &PersistenceState{}}}
	meta := &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"thought":true,"text":"reasoning"}]}}]}`)}
	notice := &httpclient.StreamEvent{Data: noticeChunk(t, "This service has been disabled in this account for violation of Terms of Service. https://antigravity.google.com/appeal", true)}
	src := streams.SliceStream([]*httpclient.StreamEvent{meta, notice})
	out, err := m.inspectFirst(t.Context(), src, nil)
	require.NoError(t, err)
	require.True(t, out.Next())
	require.Same(t, meta, out.Current())
	require.False(t, out.Next())
	var ruled *ReplyRuleError
	require.ErrorAs(t, out.Err(), &ruled)
	require.Equal(t, "Model unavailable", ruled.Error())
	require.NoError(t, out.Close())
}

func TestReplyRuleInspectsActualStreamHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Provider-Notice", "unavailable")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("data: {}\n\n"))
	}))
	defer server.Close()
	observer := &executionHeaderObserver{executionID: 9}
	req := &httpclient.Request{Method: "POST", URL: server.URL, OnResponseHeaders: observer.observe, TransportTrace: new(httpclient.TransportTrace)}
	source, err := httpclient.NewHttpClientWithClient(server.Client()).DoStream(t.Context(), req)
	require.NoError(t, err)
	defer source.Close()
	require.Empty(t, httpclient.GetResponseHeaders(source).Get("X-Provider-Notice"))
	cfg, err := replyrule.Parse([]byte(`{"mode":"custom","rules":[{"name":"provider notice","enabled":true,"stage":"received","conditions":[{"field":"status","match":"exact","value":"202"},{"field":"header","path":"X-Provider-Notice","match":"exact","value":"unavailable"}],"actions":[{"kind":"error","status":503,"message":"unavailable"}]}]}`))
	require.NoError(t, err)
	state := &PersistenceState{RawProviderRequest: req, RequestExec: &ent.RequestExecution{ID: 9}, ExecutionHeaders: observer}
	m := replyRuleMiddleware{config: cfg, outbound: &PersistentOutboundTransformer{state: state}}
	_, err = m.OnOutboundRawStream(t.Context(), source)
	var ruled *ReplyRuleError
	require.ErrorAs(t, err, &ruled)
	require.Equal(t, http.StatusAccepted, ruled.UpstreamStatus)
}
