package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func newTransferAttempt(ctx context.Context, db *ent.Client) *ent.RequestExecution {
	req := db.Request.Create().SetModelID("model").SetStatus("processing").SetRequestBody([]byte(`{}`)).SaveX(ctx)
	return db.RequestExecution.Create().SetRequestID(req.ID).SetModelID("model").SetRequestBody([]byte(`{}`)).SetStatus(requestexecution.StatusProcessing).
		SetSelection(&objects.RequestExecutionSelection{Dispatch: objects.RequestExecutionDispatchPending, ClientTransport: "websocket", Transfer: &objects.ResponsesTransfer{ClientMode: "delta"}}).SaveX(ctx)
}

func TestResponsesTransferLateHTTP2UploadAfterHandshakeFallback(t *testing.T) {
	ctx, db := setupTest(t)
	_, service, _, _ := setupTestServices(t, db)
	ctx, cancel := context.WithTimeout(shared.WithResponsesWebSocket(ctx), 5*time.Second)
	defer cancel()
	read := make(chan struct{})
	startReading := sync.OnceFunc(func() { close(read) })
	wire := make(chan int64, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Header.Get("Content-Encoding") != "zstd" {
			t.Errorf("expected a compressed HTTP/2 POST, got %s %s", r.Proto, r.Header.Get("Content-Encoding"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-read
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Error(err)
		}
		wire <- n
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer startReading()
	upgrade := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusMethodNotAllowed) }))
	defer upgrade.Close()
	// Incompressible image bytes ensure the base64 shrinks under zstd but
	// still exceeds the receiver's initial HTTP/2 stream window.
	image := make([]byte, 5<<20)
	_, err := rand.NewChaCha8([32]byte{}).Read(image)
	require.NoError(t, err)
	body := base64.StdEncoding.AppendEncode([]byte(`{"model":"model","input":"`), image)
	body = append(body, '"', '}')
	client := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, httpclient.WithInsecureSkipVerify(true))
	defer client.CloseIdleConnections()
	ws := responses.NewWebSocketExecutor(client)
	defer ws.Close()
	exec := newTransferAttempt(ctx, db)
	exec.Selection.Transfer.ClientMode = "full"
	commitHistory := exec.Selection.ObserveResponsesHistory()
	request := &httpclient.Request{
		URL: upgrade.URL, Method: http.MethodPost, Body: body, ContentType: "application/json", TransportTrace: new(httpclient.TransportTrace),
		ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{HTTPURL: server.URL}, ZstdEndpoints: []string{server.URL},
	}
	request.OnTransportSelected = func(protocol, reason string) {
		exec.Selection.UpstreamTransport, exec.Selection.TransportFallbackReason = protocol, reason
	}
	recorder := dispatchRecordingExecutor{Executor: responses.NewTransportExecutor(client, ws, false), service: service, execution: exec}
	stream, err := recorder.DoStream(ctx, request)
	require.NoError(t, err)
	defer stream.Close()
	pending := db.RequestExecution.GetX(ctx, exec.ID).Selection
	require.Equal(t, "websocket_handshake_failed", pending.TransportFallbackReason)
	require.Nil(t, pending.Transfer.UpstreamBytes)
	require.Empty(t, pending.Transfer.UpstreamMode)
	startReading()
	for stream.Next() {
	}
	require.NoError(t, stream.Err())
	commitHistory("stored")
	require.NoError(t, service.UpdateRequestExecutionFinalized(ctx, exec, requestexecution.StatusCompleted, "", "ok", []byte(`{}`), nil, "", nil))
	final := db.RequestExecution.GetX(ctx, exec.ID).Selection
	require.Equal(t, "http", final.UpstreamTransport)
	require.Equal(t, "full", final.Transfer.UpstreamMode)
	require.Equal(t, "stored", final.Transfer.History)
	require.Equal(t, new(len(body)), final.Transfer.UpstreamBytes)
	select {
	case n := <-wire:
		require.Equal(t, new(int(n)), final.Transfer.CompressedBytes)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestResponsesTransferTerminalRepairsFailedDispatch(t *testing.T) {
	ctx, db := setupTest(t)
	_, service, _, _ := setupTestServices(t, db)
	fail := false
	db.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if fail && m.Op() == ent.OpUpdateOne {
				fail = false
				return nil, errors.New("transient dispatch update failure")
			}
			return next.Mutate(ctx, m)
		})
	})
	for _, status := range []requestexecution.Status{requestexecution.StatusCompleted, requestexecution.StatusFailed} {
		exec := newTransferAttempt(ctx, db)
		fail = true
		wire := &httpclient.Request{TransportTrace: new(httpclient.TransportTrace)}
		wire.TransportTrace.RecordWebSocket(httpclient.WebSocketTimings{FrameBytes: 321, Payload: "delta"})
		wire.TransportTrace.WebSocketFrameWritten()
		dispatchRecordingExecutor{service: service, execution: exec}.record(ctx, wire, nil)
		require.False(t, fail)
		require.Equal(t, objects.RequestExecutionDispatchPending, db.RequestExecution.GetX(ctx, exec.ID).Selection.Dispatch)
		if status == requestexecution.StatusCompleted {
			require.NoError(t, service.UpdateRequestExecutionFinalized(ctx, exec, status, "", "ok", []byte(`{}`), nil, "", nil))
		} else {
			require.NoError(t, service.UpdateRequestExecutionStatusWithMetrics(ctx, exec, status, "failed", nil, nil, "", nil))
		}
		final := db.RequestExecution.GetX(ctx, exec.ID).Selection
		require.Equal(t, objects.RequestExecutionDispatchStarted, final.Dispatch)
		require.Equal(t, "websocket", final.UpstreamTransport)
		require.Equal(t, new(321), final.Transfer.UpstreamBytes)
	}
}

func TestResponsesTransferRejectedRecoveryIsNotMissing(t *testing.T) {
	ctx, db, ch, service, _, usage, key := setupBudgetRequest(t)
	for _, history := range []string{"rejected", ""} {
		exec := newTransferAttempt(ctx, db)
		wire := &httpclient.Request{Body: []byte(`{"model":"model","previous_response_id":"old","input":"next"}`), TransportTrace: new(httpclient.TransportTrace)}
		turn := newResponsesContinuation(nil, wire.Body)
		turn.owner = &shared.ResponsesRecord{ID: "old", Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"role":"user","content":"root"}`)}, nil)}
		p := &PersistentOutboundTransformer{state: &PersistenceState{
			RequestExec: exec, RequestService: service, ResponsesContinuation: turn,
			CurrentCandidate: &ChannelModelsCandidate{Channel: ch}, LlmRequest: &llm.Request{Model: "model"},
		}}
		if history == "rejected" {
			// A plugin dropped the previously validated audio input.
			p.media.Audio = true
		} else {
			// A held attempt cannot be repriced without its price snapshot.
			require.NoError(t, usage.BudgetService.Reserve(ctx, key.ProjectID, key.ID, exec.RequestID, exec.ID, 1, nil))
			require.NoError(t, usage.BudgetService.MarkSent(ctx, exec.ID))
			p.state.APIKey, p.state.UsageLogService = key, usage
		}
		err := p.restoreNativeContinuation(ctx, wire)
		if history == "rejected" {
			require.ErrorIs(t, err, errResponsesHistoryRejected)
		} else {
			require.True(t, biz.IsBudgetDenied(err))
			require.NoError(t, usage.BudgetService.ReleaseUnwrittenAttempt(ctx, exec.ID))
		}
		err = errors.Join(httpclient.ErrRequestNotSent, err)
		dispatchRecordingExecutor{service: service, execution: exec}.record(ctx, wire, err)
		require.NoError(t, persistRequestExecutionFailure(ctx, service, exec, err, nil, nil, "", nil))
		row := db.RequestExecution.GetX(ctx, exec.ID)
		require.Equal(t, objects.RequestExecutionDispatchPending, row.Selection.Dispatch)
		require.Nil(t, row.Selection.Transfer.RestoredBytes)
		require.Nil(t, row.Selection.Transfer.UpstreamBytes)
		require.Equal(t, history, row.Selection.Transfer.History)
		require.Equal(t, "gateway", row.Failure.Source)
		require.Nil(t, row.ResponseStatusCode)
	}
}
