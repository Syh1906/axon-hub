package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestGeminiHistoryExactContinuation(t *testing.T) {
	var history geminiHistory
	scope := func(project, key int) context.Context {
		ctx := contexts.WithProjectID(t.Context(), project)
		ctx = contexts.WithAPIKey(ctx, &ent.APIKey{ID: key})
		return contexts.WithStreamFormat(ctx, llm.APIFormatGeminiContents)
	}
	ctx := scope(1, 2)
	const user = `{"role":"user","parts":[{"text":"question"}]}`
	const reply = `{"parts":[{"text":"answer"}],"role":"model"}`
	const response = `{"candidates":[{"finishReason":"STOP","content":` + reply + `}]}`
	req := &httpclient.Request{Path: "/v1beta/models/m:streamGenerateContent", Body: []byte(`{"contents":[` + user + `],"tools":[]}`)}
	first := history.begin(ctx, req)
	require.NotNil(t, first)
	require.Zero(t, first.previousChannel)
	first.remember(17, []byte(`{"candidates":[]}`))
	req.Path = "/gemini/v1beta/models/m:generateContent"
	req.Body = []byte(`{"tools":[],"contents":[` + user + `,{"role":"model","parts":[{"text":"answer"}]},` + user + `]}`)
	require.Zero(t, history.begin(ctx, req).previousChannel)
	first.remember(17, []byte(response))
	next := history.begin(ctx, req)
	require.Equal(t, 17, next.previousChannel)
	for _, other := range []context.Context{scope(2, 2), scope(1, 3)} {
		require.Zero(t, history.begin(other, req).previousChannel)
	}
	require.Nil(t, history.begin(contexts.WithTrace(scope(1, 2), &ent.Trace{ID: 1}), req))
	for _, bad := range []string{strings.Replace(string(req.Body), "answer", "edited", 1), strings.Replace(string(req.Body), "question", "edited", 1), strings.Replace(string(req.Body), `"tools":[]`, `"tools":[{}]`, 1)} {
		changed := *req
		changed.Body = []byte(bad)
		require.Zero(t, history.begin(ctx, &changed).previousChannel)
	}
	other := *req
	other.Path = "/v1beta/models/different:generateContent"
	require.Zero(t, history.begin(ctx, &other).previousChannel)
	candidates := []*ChannelModelsCandidate{{Channel: &biz.Channel{Channel: &ent.Channel{ID: 23}}}, {Channel: &biz.Channel{Channel: &ent.Channel{ID: 17}}}}
	selector := &LoadBalancedSelector{previousChannelProvider: &biz.RequestService{}}
	matchCtx := context.WithValue(ctx, geminiTurnKey{}, next)
	sticky, _, state := selector.selectTraceStickyCandidate(matchCtx, candidates)
	require.Equal(t, "reused", state)
	require.Equal(t, 17, sticky.Channel.ID)
	sticky, _, _ = selector.selectTraceStickyCandidate(matchCtx, candidates[:1])
	require.Nil(t, sticky)
	decision, probe := selector.healthGateSessionDecision(matchCtx, biz.TraceStickyPreferPreviousChannel, nil)
	require.True(t, decision.found)
	require.Equal(t, 17, decision.owner.ChannelID)
	require.False(t, probe)
	decision, _ = selector.healthGateSessionDecision(matchCtx, biz.TraceStickyDisabled, nil)
	require.False(t, decision.found)
	first.remember(23, []byte(response))
	require.Zero(t, history.begin(ctx, req).previousChannel)
}

func TestGeminiHistoryVariableOutputLimit(t *testing.T) {
	ctx := contexts.WithProjectID(t.Context(), 1)
	ctx = contexts.WithAPIKey(ctx, &ent.APIKey{ID: 2})
	ctx = contexts.WithStreamFormat(ctx, llm.APIFormatGeminiContents)
	const user = `{"role":"user","parts":[{"text":"question"}]}`
	const reply = `{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{}},"thoughtSignature":"sig"}]}`
	const result = `{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"value":1}}}]}`
	const response = `{"candidates":[{"finishReason":"STOP","content":` + reply + `}]}`
	const followup = user + "," + reply + "," + result

	for _, tc := range []struct {
		name, first, next string
		wantChannel       int
	}{
		{"changed limit", `{"maxOutputTokens":4096,"temperature":0.5}`, `{"maxOutputTokens":2048,"temperature":0.5}`, 17},
		{"omitted limit", `{"maxOutputTokens":4096}`, "", 17},
		{"added limit", "", `{"maxOutputTokens":2048}`, 17},
		{"changed temperature", `{"maxOutputTokens":4096,"temperature":0.5}`, `{"maxOutputTokens":2048,"temperature":0.8}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var history geminiHistory
			begin := func(contents, config string) *geminiTurn {
				t.Helper()
				if config != "" {
					config = `,"generationConfig":` + config
				}
				body := `{"contents":[` + contents + `]` + config + `}`
				req := &httpclient.Request{Path: "/v1beta/models/m:streamGenerateContent", Body: []byte(body)}
				turn := history.begin(ctx, req)
				require.NotNil(t, turn)
				require.Equal(t, body, string(req.Body))
				return turn
			}
			begin(user, tc.first).remember(17, []byte(response))
			require.Equal(t, tc.wantChannel, begin(followup, tc.next).previousChannel)
		})
	}
}
