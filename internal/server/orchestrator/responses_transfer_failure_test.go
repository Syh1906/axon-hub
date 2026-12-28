package orchestrator

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesSSEPreviousIDRejection(t *testing.T) {
	for _, tc := range []struct {
		name, wire, history string
	}{
		{"data only", `data: {"type":"error","code":"previous_response_not_found"}`, "upstream_missing"},
		{"nested code", `data: {"type":"error","error":{"code":"previous_response_not_found"}}`, "upstream_missing"},
		{"event line", "event: error\n" + `data: {"error":{"code":"previous_response_not_found"}}`, "upstream_missing"},
		{"generic event", "event: message\n" + `data: {"type":"error","error":{"code":"previous_response_not_found"}}`, "upstream_missing"},
		{"generic flat code", "event: message\n" + `data: {"type":"error","code":"previous_response_not_found"}`, "upstream_missing"},
		{"response failed", `data: {"type":"response.failed","response":{"status":"failed","error":{"code":"previous_response_not_found"}}}`, "upstream_missing"},
		{"real server failure", `data: {"type":"error","status":500,"code":"previous_response_not_found"}`, "native"},
		{"real nested auth failure", "event: message\n" + `data: {"type":"error","error":{"status":401,"code":"previous_response_not_found"}}`, "native"},
		{"other error", `data: {"type":"error","code":"rate_limit_exceeded","message":"previous_response_not_found"}`, "native"},
		{"success", `data: {"type":"response.completed","response":{"status":"completed","output":[]},"code":"previous_response_not_found"}`, "native"},
	} {
		for _, tail := range []bool{false, true} {
			name := "current/"
			if tail {
				name = "tail/"
			}
			t.Run(name+tc.name, func(t *testing.T) {
				decoder := httpclient.NewDefaultSSEDecoder(t.Context(), io.NopCloser(strings.NewReader(tc.wire+"\n\n")))
				defer decoder.Close()
				exec := &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{
					Dispatch: objects.RequestExecutionDispatchStarted, UpstreamTransport: "http",
					Transfer: &objects.ResponsesTransfer{UpstreamMode: "delta", UpstreamBytes: new(110), History: "native"},
				}}
				perf := new(biz.PerformanceRecord)
				state := &PersistenceState{}
				stream := NewOutboundPersistentStream(t.Context(), decoder, nil, exec, nil, nil, new(responses.OutboundTransformer), perf, state)
				if tail {
					require.True(t, decoder.Next())
					require.NoError(t, stream.consumeTailEvent(decoder.Current()))
				} else {
					require.True(t, stream.Next())
					stream.Current()
				}
				require.Equal(t, tc.history, exec.Selection.Transfer.History)
				require.Equal(t, tc.history == "upstream_missing", upstreamHistoryRejected(state.StreamTerminalError), "billing and health must use the same rejection evidence as audit")
				if tc.history == "upstream_missing" {
					require.False(t, perf.RequestCompleted, "history refusal must not enqueue a channel performance failure")
					final := exec.Selection.FinalExecutionSelection()
					require.NotNil(t, final)
					require.Equal(t, new(110), final.Transfer.UpstreamBytes)
					require.Equal(t, "upstream_missing", final.Transfer.History)
				}
			})
		}
	}
}

func TestResponsesAggregatedHistoryRefusalSkipsPerformance(t *testing.T) {
	perf := new(biz.PerformanceRecord)
	state := &PersistenceState{
		Perf: perf,
		ResponseTerminalError: nonStreamingResponseError(llm.APIFormatOpenAIResponseWebSocket,
			[]byte(`{"status":"failed","error":{"code":"previous_response_not_found"}}`)),
	}
	recorder := withPerformanceRecording(&PersistentOutboundTransformer{state: state})
	_, err := recorder.OnOutboundLlmResponse(t.Context(), &llm.Response{})
	require.NoError(t, err)
	require.False(t, perf.RequestCompleted)
	require.Zero(t, perf.ResponseStatusCode)
}

func TestResponsesProcessPersistsEarlyMediaRejection(t *testing.T) {
	const model = "gpt-6.3-astra"
	const audio = `{"type":"message","role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,YQ=="}]}`
	const text = `{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}`
	for _, cause := range []string{"credential", "endpoint", "dated model", "channel", "missing owner"} {
		t.Run(cause, func(t *testing.T) {
			executor := &mockExecutor{}
			ctx, processor, db, candidate := responsesOriginGateway(t, executor)
			candidate.Models = []biz.ChannelModelEntry{{RequestModel: model, ActualModel: model}}
			candidate.Channel.Settings = &objects.ChannelSettings{TransformOptions: objects.TransformOptions{ResponsesAudio: true}}
			lane := shared.NewResponsesLane("media", shared.NewResponsesBudget(1<<20))
			t.Cleanup(lane.Close)
			ctx = shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane)

			origin := shared.ResponsesOrigin{ChannelID: candidate.Channel.ID, Model: model, Format: candidate.APIFormat}
			// With media only in history the rejection occurs in the raw request
			// middleware; media in the delta exercises the earlier origin check.
			parent, current := audio, text
			switch cause {
			case "credential":
				origin.Auth = "old-credential"
			case "endpoint":
				origin.Endpoint = "https://other.invalid/v1/responses"
			case "dated model":
				origin.Model = model + "-2026-12-01"
				parent, current = text, audio
			case "channel":
				origin.ChannelID++
				parent, current = text, audio
			case "missing owner":
				current = audio
			}
			if cause != "missing owner" {
				lane.Remember(shared.ResponsesRecord{
					ID: "parent", Origin: origin,
					Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(parent)}, nil),
				})
			}
			body := []byte(`{"model":"gpt-6.3-astra","stream":true,"previous_response_id":"parent","input":[` + current + `]}`)
			lane.BeginUpload(len(body), "delta", true)
			result, err := processor.Process(ctx, &httpclient.Request{Method: http.MethodPost, Headers: make(http.Header), Body: body})
			require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
			var wire *httpclient.Error
			require.ErrorAs(t, err, &wire)
			require.Equal(t, "previous_response_not_found", gjson.GetBytes(wire.Body, "error.code").Str)
			require.Zero(t, db.RequestExecution.Query().CountX(ctx))
			failure := db.Request.GetX(ctx, result.RequestID).Failure
			require.NotNil(t, failure)
			require.Equal(t, "previous_response_not_found", failure.Code)
			if cause == "missing owner" {
				require.Contains(t, failure.Message, "No usable history")
			} else {
				require.Contains(t, failure.Message, "failed validation")
			}
		})
	}
}

func TestResponsesEarlyRestoredMediaRejection(t *testing.T) {
	ctx := shared.WithSessionScope(t.Context(), "media")
	const model = "gpt-6.3-astra"
	for _, cause := range []string{"credential", "endpoint", "protocol", "missing file", "unrestored", "recovery"} {
		t.Run(cause, func(t *testing.T) {
			raw := &httpclient.Request{
				URL: "https://example.invalid/v1/responses", APIFormat: string(llm.APIFormatOpenAIResponse), Headers: http.Header{},
				Auth: &httpclient.AuthConfig{Type: httpclient.AuthTypeBearer, APIKey: "fixture"},
				Body: []byte(`{"model":"gpt-6.3-astra","previous_response_id":"old","input":[{"role":"user","content":[{"type":"input_audio","file_id":"file-A"}]}]}`),
			}
			origin := shared.ResponsesOrigin{Model: model, ChannelID: 1, Format: raw.APIFormat, Endpoint: raw.URL, Auth: responses.ContinuationAuthIdentity(raw)}
			if cause == "recovery" {
				raw.APIFormat = string(llm.APIFormatOpenAIResponseWebSocket)
				origin.Format, origin.Generation = raw.APIFormat, 1
			}
			turn := newResponsesContinuation(nil, raw.Body)
			turn.owner = &shared.ResponsesRecord{ID: "old", Origin: origin}
			if cause != "unrestored" {
				turn.owner.Snapshot = shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"role":"user","content":"root"}`)}, nil)
			}
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{}}}
			ch.Settings.TransformOptions.ResponsesAudio = cause != "protocol" && cause != "recovery"
			p := &PersistentOutboundTransformer{state: &PersistenceState{
				ResponsesContinuation: turn,
				CurrentCandidate:      &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: model}}},
			}}
			if cause == "recovery" {
				delta, err := prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: origin, forwardsID: true})
				require.NoError(t, err)
				require.Equal(t, "old", gjson.GetBytes(delta, "previous_response_id").Str)
				turn.recoveryOrigin = &origin
			}
			body, err := prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: origin, forwardsID: true})
			require.NoError(t, err)
			raw.Body = body
			parsed, err := responses.NewInboundTransformer().TransformRequest(ctx, raw)
			require.NoError(t, err)
			p.media = parsed.ResponsesMedia
			switch cause {
			case "credential", "unrestored":
				raw.Auth.APIKey = "rotated"
			case "endpoint":
				raw.URL = "https://other.invalid/v1/responses"
			}
			_, err = prepareVideoRound(p).OnOutboundRawRequest(ctx, raw)
			if cause == "missing file" {
				var file *llm.ResponseError
				require.ErrorAs(t, err, &file)
				require.Equal(t, http.StatusNotFound, file.StatusCode)
				require.Equal(t, "file_error", file.Detail.Type)
				require.Empty(t, turn.capture.reason)
				return
			}
			require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
			var wire *httpclient.Error
			require.ErrorAs(t, err, &wire)
			require.Equal(t, "previous_response_not_found", gjson.GetBytes(wire.Body, "error.code").Str)
			if cause == "unrestored" {
				require.Empty(t, turn.capture.reason)
				return
			}
			require.Equal(t, "rejected", turn.capture.reason)
			_, err = prepareResponsesAttemptBody(ctx, p, responsesAttemptTarget{origin: origin, forwardsID: true})
			require.NoError(t, err)
			require.Empty(t, turn.capture.reason, "a new attempt must not inherit a validation rejection")
		})
	}
}
