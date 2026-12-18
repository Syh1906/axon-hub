package orchestrator

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/upstream"
	"github.com/looplj/axonhub/internal/server/videoread"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestVideoReadPolicy(t *testing.T) {
	ch := &ent.Channel{Type: channel.TypeCodex, Credentials: objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "synthetic"}}, Settings: &objects.ChannelSettings{}}
	policy := &biz.SystemChannelSettings{}
	require.False(t, VideoReadEnabled(ch, policy))
	policy.CodexVideoRead = true
	require.True(t, VideoReadEnabled(ch, policy))
	ch.Settings.TransformOptions.CodexVideoRead = lo.ToPtr(false)
	require.False(t, VideoReadEnabled(ch, policy))
	ch.Settings.TransformOptions.CodexVideoRead = lo.ToPtr(true)
	policy.CodexVideoReadSuspended = true
	require.False(t, VideoReadEnabled(ch, policy))
	policy.CodexVideoReadSuspended = false
	ch.BaseURL = "https://example.invalid"
	require.False(t, VideoReadEnabled(ch, policy))
	ch.BaseURL = ""
	ch.Settings.ResponsesTransportMode = objects.ResponsesTransportWSOnly
	require.False(t, VideoReadEnabled(ch, policy))
	ch.Settings.ResponsesTransportMode = objects.ResponsesTransportPreferWS
	ch.Endpoints = []objects.ChannelEndpoint{{APIFormat: string(llm.APIFormatOpenAIResponseWebSocket)}}
	require.False(t, VideoReadEnabled(ch, policy))
	ch.Endpoints = append(ch.Endpoints, objects.ChannelEndpoint{APIFormat: string(llm.APIFormatOpenAIResponse)})
	require.True(t, VideoReadEnabled(ch, policy))
	ch.Settings.HeaderOverrideOperations = []objects.OverrideOperation{{Path: "x-test"}}
	require.False(t, VideoReadEnabled(ch, policy))
	ch.Settings.HeaderOverrideOperations = nil
	ch.Settings.Proxy = &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL}
	require.False(t, VideoReadEnabled(ch, policy))
	ch.Settings.Proxy = nil
	ch.Credentials = objects.ChannelCredentials{APIKey: "synthetic"}
	require.False(t, VideoReadEnabled(ch, policy))
}

func TestVideoReadFilterBeforeRetryLimit(t *testing.T) {
	candidate := func(id int, enabled bool) *ChannelModelsCandidate {
		ch := &ent.Channel{ID: id, Type: channel.TypeCodex, Credentials: objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "synthetic"}}, Settings: &objects.ChannelSettings{TransformOptions: objects.TransformOptions{CodexVideoRead: &enabled}}}
		return &ChannelModelsCandidate{Priority: id, Channel: &biz.Channel{Channel: ch}, APIFormat: string(llm.APIFormatOpenAIResponse), Models: []biz.ChannelModelEntry{{ActualModel: "gpt-6.3-astra"}}}
	}
	disabled, enabled := candidate(1, false), candidate(2, true)
	req := &llm.Request{Model: "gpt-6.3-astra", APIFormat: llm.APIFormatOpenAIResponse, ResponsesMedia: llm.ResponsesMedia{LocalVideo: true, VideoTool: true, VideoExecution: "server"}}
	base := &mockSelector{candidates: []*ChannelModelsCandidate{disabled, enabled}}
	filtered := &videoChannelSelector{CandidateSelector: base, policy: &biz.SystemChannelSettings{}}
	selector := WithLoadBalancedSelector(filtered, nil, &biz.RetryPolicy{})
	got, err := selector.Select(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, 2, got[0].Channel.ID)
	require.NotEmpty(t, channelProtocolRejection(enabled.Channel, req, llm.APIFormatOpenAIResponseWebSocket))
	require.Empty(t, channelProtocolRejection(enabled.Channel, req, llm.APIFormatOpenAIResponse))
}

func TestNativeMediaIntroducedByOverride(t *testing.T) {
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{BodyOverrideOperations: []objects.OverrideOperation{{Op: "set", Path: "input"}}}}}
	p := &PersistentOutboundTransformer{state: &PersistenceState{CurrentCandidate: &ChannelModelsCandidate{Channel: ch}}}
	gate := prepareVideoRound(p)
	for _, format := range []llm.APIFormat{llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponseCompact} {
		r := &httpclient.Request{APIFormat: string(format), Body: []byte(`{"input":[{"role":"user","content":[{"type":"input_audio","file_id":"file-a"}]}]}`)}
		_, err := gate.OnOutboundRawRequest(t.Context(), r)
		require.ErrorContains(t, err, "media cannot be introduced")
		for _, raw := range []string{`{"additional_tools":[{"type":"video_read","execution":"client"}]}`, `{"input":[{"type":"additional_tools","tools":[{"type":"video_read"}]}]}`, `{"tools":[{"type":"namespace","tools":[{"type":"video_read"}]}]}`} {
			r.Body = []byte(raw)
			_, err = gate.OnOutboundRawRequest(t.Context(), r)
			require.ErrorContains(t, err, "media cannot be introduced")
		}
		r.Body = []byte(`{"input":"text"}`)
		_, err = gate.OnOutboundRawRequest(t.Context(), r)
		require.NoError(t, err)
	}
}

func TestNativeMediaGrant(t *testing.T) {
	ch := &biz.Channel{Channel: &ent.Channel{ID: 6, Settings: &objects.ChannelSettings{}}}
	req := &llm.Request{Model: "gpt-6.3-astra", APIFormat: llm.APIFormatOpenAIResponse, ResponsesMedia: llm.ResponsesMedia{Files: []string{"file-A"}, Audio: true}}
	require.NotEmpty(t, channelProtocolRejection(ch, req, llm.APIFormatOpenAIResponse))
	ch.Settings.TransformOptions.ResponsesAudio = true
	require.Empty(t, channelProtocolRejection(ch, req, llm.APIFormatOpenAIResponse))
	require.NotEmpty(t, channelProtocolRejection(ch, req, llm.APIFormatOpenAIChatCompletion))
	r := &httpclient.Request{Headers: http.Header{}, URL: "https://example.invalid/v1/responses", Body: []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_audio","file_id":"file-A"}]}]}`)}
	parsed, err := responses.NewInboundTransformer().TransformRequest(t.Context(), r)
	require.NoError(t, err)
	req.ResponsesMedia = parsed.ResponsesMedia
	r.Auth = &httpclient.AuthConfig{Type: httpclient.AuthTypeBearer, APIKey: "fixture-one"}
	key := &ent.APIKey{ID: 3, UserID: 2, ProjectID: 1}
	state := &PersistenceState{APIKey: key, CurrentCandidate: &ChannelModelsCandidate{Channel: ch}}
	p := &PersistentOutboundTransformer{state: state, media: req.ResponsesMedia}
	require.Error(t, p.validateNativeMedia(r))
	state.fileGrants = []videoread.Grant{{Project: 1, User: 2, Key: 3, Channel: 6, KeyRef: upstream.KeyRef("fixture-one"), Upstream: biz.ResponsesUpstreamRef(r.URL, r.Headers), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte("file-A")))}}
	require.NoError(t, p.validateNativeMedia(r))
	r.Auth.APIKey = "fixture-two"
	require.Error(t, p.validateNativeMedia(r))
	r.Auth.APIKey = "fixture-one"
	key.ID++
	require.Error(t, p.validateNativeMedia(r))
	key.ID--
	r.Headers.Set("Openai-Project", "another")
	require.Error(t, p.validateNativeMedia(r))
	r.Headers.Del("Openai-Project")
	r.Body = []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_audio","file_id":"file-B"}]}]}`)
	require.Error(t, p.validateNativeMedia(r))
}
