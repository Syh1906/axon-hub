package api

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func cacheTestLane(c *responsesWebSocketCache) *responsesWebSocketLane {
	budget := shared.NewConnectionBudget(64<<20, c.adjust, c.expire)
	return &responsesWebSocketLane{index: -1, owner: shared.NewResponsesLane("lane", budget), session: responsesWebSocketSession{budget: budget}}
}

func cacheTestRecord(id string) shared.ResponsesRecord {
	return shared.ResponsesRecord{ID: id, Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`"input"`)}, nil)}
}

func TestResponsesCacheIdleClockAndNativeLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newResponsesWebSocketCache(nil)
		l := cacheTestLane(c)
		defer c.detach(l)
		c.pin(l)
		r := cacheTestRecord("valid")
		l.owner.Remember(r)
		require.True(t, l.owner.RegisterLease(r.Origin, func(id string) bool { return id == r.ID }, func() {}))
		c.unpin(l)
		time.Sleep(6 * time.Minute)
		c.pin(l)
		c.pin(l)
		policy := *c.policy.Load()
		policy.IdleMinutes = 5
		c.configure(&policy)
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		c.unpin(l)
		require.Same(t, r.Snapshot, l.owner.Record().Snapshot, "queue still references the turn")
		c.unpin(l)
		require.Nil(t, l.owner.Record().Snapshot, "a failed turn cannot refresh the original TTL")
		require.Equal(t, "expired", l.owner.HistoryReason(r.ID))
		require.True(t, l.owner.CanContinue(l.owner.Record()))
		require.Zero(t, c.used.Load())
		c.pin(l)
		l.owner.Remember(cacheTestRecord("next"))
		c.unpin(l)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.Nil(t, l.owner.Record().Snapshot, "no new request is needed for expiry")
		require.Zero(t, c.used.Load())
	})
}

func TestResponsesCacheCapacityAcrossConnections(t *testing.T) {
	c := newResponsesWebSocketCache(nil)
	policy := *c.policy.Load()
	policy.CacheMiB, policy.IdleMinutes = 1, 0
	c.configure(&policy)
	a, b, active := cacheTestLane(c), cacheTestLane(c), cacheTestLane(c)
	for _, l := range []*responsesWebSocketLane{a, b} {
		c.pin(l)
		l.owner.Remember(cacheTestRecord("old"))
		c.unpin(l)
	}
	c.pin(active)
	budget := active.owner.Budget()
	n := int(c.used.Load()) / 2
	require.True(t, budget.Replace(0, 1<<20-n))
	require.Equal(t, "evicted", a.owner.HistoryReason("old"))
	require.NotNil(t, b.owner.Record().Snapshot)
	c.pin(b)
	require.False(t, budget.Replace(0, 1))
	require.EqualValues(t, 1<<20, c.used.Load())
	require.True(t, budget.Replace(1<<20-n, 0))
	c.unpin(b)
	c.unpin(active)
	for _, l := range []*responsesWebSocketLane{a, b, active} {
		c.detach(l)
	}
	require.Empty(t, c.idle)
	require.Zero(t, c.used.Load())
}

func TestResponsesCacheWarmupLeaseAndLivePolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newResponsesWebSocketCache(nil)
		l := cacheTestLane(c)
		defer c.detach(l)
		c.pin(l)
		bodyBudget := httpclient.NewBodyBudget(1 << 20)
		frame := responsesFrame{raw: []byte(`{"type":"response.create","generate":false,"model":"test","input":"` + strings.Repeat("x", 1<<20) + `"}`)}
		lease, err := bodyBudget.Admit(t.Context(), int64(len(frame.raw)))
		require.NoError(t, err)
		frame.lease = lease
		_, warmup, failure := l.session.prepareFrame(httptest.NewRequest(http.MethodGet, "/responses", nil), frame)
		require.Nil(t, failure)
		lease.Release()
		c.unpin(l)
		policy := *c.policy.Load()
		policy.IdleMinutes, policy.CacheEnabled = 0, false
		c.configure(&policy)
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		require.Equal(t, warmup.ID, l.session.warmupID)
		require.Positive(t, c.used.Load())
		short := policy
		short.IdleMinutes = 5
		c.configure(&short)
		require.Empty(t, l.session.warmupID)
		require.Equal(t, "expired", l.owner.HistoryReason(warmup.ID))
		require.Zero(t, c.used.Load())
		available, err := bodyBudget.Admit(t.Context(), 1<<20)
		require.NoError(t, err)
		available.Release()
	})
}

func TestResponsesCacheHTTPMissAndFullResubmit(t *testing.T) {
	var calls atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := httpclient.ReadHTTPRequest(r)
		if err != nil || gjson.GetBytes(body.Body, "previous_response_id").Exists() {
			t.Error("unrestored request reached HTTP")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r%d\",\"model\":\"synthetic-model\",\"status\":\"completed\",\"output\":[]}}\n\n", calls.Add(1))
	}))
	db, h, project := newResponsesIntegrationFixture(t, upstream.URL)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, h, project))
	cache := h.responsesCache
	const full = `{"type":"response.create","model":"synthetic-model","input":[{"role":"user","content":"question"}]}`
	const delta = `{"type":"response.create","model":"synthetic-model","input":"more","previous_response_id":"r%d"}`
	for i, reason := range []string{"expired", "disabled"} {
		id := fmt.Sprintf("r%d", i+1)
		got := responsesIntegrationTurn(t, conn, full)
		require.Equal(t, id, gjson.GetBytes(got, "response.id").String(), string(got))
		require.Eventually(t, func() bool { cache.mu.Lock(); defer cache.mu.Unlock(); return len(cache.idle) == 1 }, 3*time.Second, time.Millisecond)
		if i == 0 {
			cache.mu.Lock()
			cache.sweepLocked(time.Now().Add(time.Hour))
			cache.mu.Unlock()
		} else {
			require.NoError(t, cache.system.UpdateResponsesWebSocketSettings(ctx, biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}))
		}
		got = responsesIntegrationTurn(t, conn, fmt.Sprintf(delta, i+1))
		require.Equal(t, "previous_response_not_found", gjson.GetBytes(got, "error.code").String(), string(got))
		require.EqualValues(t, i+1, calls.Load())
		failure := db.Request.Query().Order(ent.Desc("id")).FirstX(ctx).Failure
		require.NotNil(t, failure)
		require.Contains(t, failure.Message, reason)
	}
	got := responsesIntegrationTurn(t, conn, full)
	require.Equal(t, "r3", gjson.GetBytes(got, "response.id").String(), string(got))
	require.Zero(t, cache.used.Load())
	require.Equal(t, 3, db.RequestExecution.Query().CountX(ctx))
}

func TestResponsesWebSocketCodexFrameBoundaries(t *testing.T) {
	const header = "X-Codex-Websocket-Max-Message-Bytes"
	data := []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("x", 16<<20) + `"}`)
	server := newResponsesWebSocketTestServer(t, func(ctx context.Context, r *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if r.Headers.Get(header) != "" {
			t.Error("client negotiation header leaked upstream")
		}
		return orchestrator.ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{{Data: data}})}, nil
	}, nil)
	conn, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{header: {"1"}})
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, "67108864", res.Header.Get(header))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"m","input":"hello"}`)))
	// Read frames rather than Gorilla's reassembled message. A second text
	// opcode here would split one JSON event into invalid messages.
	var total int64
	for {
		var h [2]byte
		_, err := io.ReadFull(conn.NetConn(), h[:])
		require.NoError(t, err)
		if total == 0 {
			require.Equal(t, byte(1), h[0]&15)
		} else {
			require.Zero(t, h[0]&15)
		}
		n := int64(h[1])
		switch n {
		case 126:
			var size uint16
			require.NoError(t, binary.Read(conn.NetConn(), binary.BigEndian, &size))
			n = int64(size)
		case 127:
			require.NoError(t, binary.Read(conn.NetConn(), binary.BigEndian, &n))
		}
		require.LessOrEqual(t, n, int64(16<<20))
		_, err = io.CopyN(io.Discard, conn.NetConn(), n)
		require.NoError(t, err)
		total += n
		if h[0]&128 != 0 {
			break
		}
	}
	require.EqualValues(t, len(data)+len(`,"sequence_number":0`), total)
}

func TestResponsesCacheShrinkProtectsActiveReservations(t *testing.T) {
	c := newResponsesWebSocketCache(nil)
	lanes := []*responsesWebSocketLane{cacheTestLane(c), cacheTestLane(c), cacheTestLane(c)}
	for _, l := range lanes {
		c.pin(l)
		require.True(t, l.owner.Budget().Replace(0, 64<<20))
		require.False(t, l.owner.Budget().Replace(0, 1))
	}
	reduced := *c.policy.Load()
	reduced.CacheMiB = 128
	c.configure(&reduced)
	require.EqualValues(t, 192<<20, c.used.Load())
	require.False(t, c.adjust(1))
	for _, l := range lanes {
		require.True(t, l.owner.Budget().Replace(64<<20, 0))
		c.unpin(l)
		c.detach(l)
	}
	require.Zero(t, c.used.Load())
}

func TestResponsesWebSocketMessageLimitDoesNotAcknowledgePartialData(t *testing.T) {
	var written int
	writer := &responsesWebSocketWriter{conn: &responsesWebSocketDeliveryWriter{write: func(data []byte) error { written += len(data); return nil }}}
	body := make([]byte, (64<<20)+1)
	require.NoError(t, writeResponsesWebSocketMessage(writer, websocket.TextMessage, body[:64<<20]))
	require.ErrorIs(t, writeResponsesWebSocketMessage(writer, websocket.TextMessage, body), errResponsesMessageTooLarge)
	require.Equal(t, 64<<20, written)
}

func TestResponsesCacheImpossibleAdmissionProtectsIdle(t *testing.T) {
	c := newResponsesWebSocketCache(nil)
	policy := *c.policy.Load()
	policy.CacheMiB = 128
	c.configure(&policy)
	for _, size := range []int{60, 50} {
		active := cacheTestLane(c)
		require.True(t, active.owner.Budget().Replace(0, size<<20))
		defer active.owner.Budget().Replace(size<<20, 0)
	}
	idle := cacheTestLane(c)
	defer c.detach(idle)
	c.pin(idle)
	idle.owner.Remember(cacheTestRecord("other"))
	c.unpin(idle)
	before := c.used.Load()
	applicant := cacheTestLane(c)
	require.False(t, applicant.owner.Budget().Replace(0, 20<<20))
	require.Equal(t, before, c.used.Load())
	require.NotNil(t, idle.owner.Record().Snapshot)
	require.True(t, applicant.owner.Budget().Replace(0, 18<<20))
	require.Equal(t, "evicted", idle.owner.HistoryReason("other"))
	require.Zero(t, c.idleBytes)
	require.True(t, applicant.owner.Budget().Replace(18<<20, 0))
}

func TestResponsesCacheConnectionOnlyReclaimsExpired(t *testing.T) {
	c := newResponsesWebSocketCache(nil)
	d := newResponsesWebSocketDispatcher(t.Context(), nil, nil, nil, nil, 0, nil, nil, c)
	a, err := d.lane("a")
	require.Nil(t, err)
	b, err := d.lane("b")
	require.Nil(t, err)
	defer c.detach(a)
	defer c.detach(b)
	c.pin(a)
	a.owner.Remember(cacheTestRecord("parent"))
	c.unpin(a)
	c.pin(b)
	require.False(t, b.owner.Budget().Replace(0, 64<<20))
	require.NotNil(t, a.owner.Record().Snapshot)
	c.mu.Lock()
	a.last = time.Now().Add(-time.Hour) // timer has not fired yet
	c.mu.Unlock()
	require.True(t, b.owner.Budget().Replace(0, 64<<20))
	require.Equal(t, "expired", a.owner.HistoryReason("parent"))
	require.True(t, b.owner.Budget().Replace(64<<20, 0))
	c.unpin(b)
	require.Zero(t, c.used.Load())
}

type responsesPingRecorder chan time.Time

func (p responsesPingRecorder) WriteControl(kind int, _ []byte, _ time.Time) error {
	if kind != websocket.PingMessage {
		return fmt.Errorf("unexpected control message %d", kind)
	}
	p <- time.Now()
	return nil
}

func TestResponsesCachePingIntervalChangesOnLiveConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newResponsesWebSocketCache(nil)
		initial := *c.policy.Load()
		initial.PingSeconds = 150
		c.configure(&initial)
		pings := make(responsesPingRecorder, 1)
		done := make(chan struct{})
		defer close(done)
		go runResponsesWebSocketPings(t.Context(), pings, done, c, nil)
		synctest.Wait()
		next := *c.policy.Load()
		next.PingSeconds = 15
		start := time.Now()
		c.configure(&next)
		require.Equal(t, 15*time.Second, (<-pings).Sub(start))
	})
}

func TestResponsesCacheColdLoadSurvivesFirstDisconnect(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ws-cold-start?mode=memory&_fk=1")
	defer db.Close()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	service := biz.NewSystemService(biz.SystemServiceParams{Ent: db})
	require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, biz.UpdateResponsesWebSocketSettingsInput{PingSeconds: new(60)}))
	cache := newResponsesWebSocketCache(service)
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	var reads atomic.Int32
	db.System.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			if reads.Add(1) == 1 {
				close(started)
				<-release
			}
			return next.Query(ctx, query)
		})
	}))
	done := make(chan error, 1)
	go func() { done <- cache.refresh(first) }()
	<-started
	cancel()
	canceled, abort := context.WithCancel(ctx)
	abort()
	waitErr := cache.refresh(canceled)
	close(release)
	<-done
	require.ErrorIs(t, waitErr, context.Canceled)
	require.NoError(t, cache.refresh(ctx))
	require.EqualValues(t, 1, reads.Load(), "the next handshake must receive the shared result")
	require.Equal(t, 60, cache.policy.Load().PingSeconds)
}

func TestResponsesCacheSlowSettingsRead(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ws-refresh?mode=memory&_fk=1")
	defer db.Close()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	service := biz.NewSystemService(biz.SystemServiceParams{Ent: db})
	c := newResponsesWebSocketCache(service)
	require.NoError(t, c.refresh(ctx))
	require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, biz.UpdateResponsesWebSocketSettingsInput{PingSeconds: new(60)}))
	started := make(chan time.Duration, 1)
	unblock := make(chan struct{})
	db.System.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			select {
			case <-unblock:
				return next.Query(ctx, query)
			default:
			}
			deadline, _ := ctx.Deadline()
			started <- time.Until(deadline)
			select {
			case <-unblock:
				return next.Query(ctx, query)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	}))
	read := make(chan error, 1)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				read <- fmt.Errorf("refresh panicked: %v", v)
			}
		}()
		read <- c.refresh(ctx)
	}()
	select {
	case timeout := <-started:
		require.Positive(t, timeout)
		require.LessOrEqual(t, timeout, 2*time.Second)
	case <-time.After(3 * time.Second):
		t.Fatal("settings refresh did not start")
	}
	require.NoError(t, c.refresh(ctx))
	require.Equal(t, 30, c.policy.Load().PingSeconds)
	close(unblock)
	require.NoError(t, <-read)
	require.Equal(t, 60, c.policy.Load().PingSeconds)
	require.NoError(t, db.Close())
	stale := *c.policy.Load()
	// Zero means no successful load. Expire the existing policy instead.
	stale.refreshAt = time.Now().Add(-time.Second)
	c.configure(&stale)
	require.NoError(t, c.refresh(ctx))
	require.Equal(t, 60, c.policy.Load().PingSeconds)
	require.Error(t, newResponsesWebSocketCache(service).refresh(ctx))
}

func TestResponsesWebSocketRejectedParentIsLaneLocal(t *testing.T) {
	for _, code := range []int{400, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			process := func(ctx context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
				lane := shared.GetResponsesLane(ctx)
				input := gjson.GetBytes(req.Body, "input")
				if input.IsArray() {
					input = input.Get("0.content")
				}
				switch input.Str {
				case "parent":
					lane.Remember(cacheTestRecord("parent"))
				case "reject":
					return orchestrator.ChatCompletionResult{}, fmt.Errorf("provider rejected the continuation")
				}
				body, _ := json.Marshal(map[string]any{"id": "check", "status": "completed", "cached": lane.Record().Snapshot != nil})
				return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: body}}, nil
			}
			server := newResponsesWebSocketTestServer(t, process, func(context.Context, error) *httpclient.Error {
				return &httpclient.Error{StatusCode: code}
			})
			conn := dialResponsesWebSocket(t, server.URL, nil)
			defer conn.Close()
			for _, lane := range []string{"a", "b", "chained"} {
				responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","stream_id":%q,"input":"parent"}`, lane))
			}
			warm := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"chained","model":"m","generate":false,"previous_response_id":"parent","input":[]}`)
			id := gjson.GetBytes(warm, "response.id").Str
			require.NotEmpty(t, id)
			rejected := responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","stream_id":"chained","input":"reject","previous_response_id":%q}`, id))
			require.EqualValues(t, code, gjson.GetBytes(rejected, "status").Int())
			failed := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"a","input":"reject","previous_response_id":"parent"}`)
			require.EqualValues(t, code, gjson.GetBytes(failed, "status").Int())
			for _, lane := range []string{"a", "b", "chained"} {
				event := responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","stream_id":%q,"input":"probe"}`, lane))
				require.Equal(t, lane == "b", gjson.GetBytes(event, "response.cached").Bool())
			}
		})
	}
}

type delayedHistoryStream struct {
	streams.Stream[*httpclient.StreamEvent]

	lane    *shared.ResponsesLane
	release <-chan struct{}
}

func (s *delayedHistoryStream) Deliver(ctx context.Context, write func() (bool, error)) error {
	terminal, err := write()
	if err != nil || !terminal {
		return err
	}
	select {
	case <-s.release:
		s.lane.Remember(cacheTestRecord("delivered"))
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestResponsesWebSocketQueueRejectsOnlyReferencedParent(t *testing.T) {
	blocked := make(chan struct{})
	unblock := make(chan struct{})
	process := func(ctx context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		lane := shared.GetResponsesLane(ctx)
		switch gjson.GetBytes(req.Body, "input").Str {
		case "start":
			lane.Remember(cacheTestRecord("parent"))
		case "publish":
			return orchestrator.ChatCompletionResult{ChatCompletionStream: &delayedHistoryStream{
				Stream: streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(`{"type":"response.completed","response":{"id":"delivered","status":"completed"}}`)}}),
				lane:   lane, release: unblock,
			}}, nil
		case "block":
			close(blocked)
			select {
			case <-unblock:
			case <-ctx.Done():
				return orchestrator.ChatCompletionResult{}, ctx.Err()
			}
		}
		body, _ := json.Marshal(map[string]any{"id": "reply", "status": "completed", "parent": lane.Record().ID})
		return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: body}}, nil
	}
	conn := dialResponsesWebSocket(t, newResponsesWebSocketTestServer(t, process, nil).URL, nil)
	defer conn.Close()
	for _, id := range []string{"a", "b"} {
		responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","stream_id":%q,"input":"start"}`, id))
	}
	// The client has received the ID, but Deliver has not published it yet.
	delivered := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"publishing","input":"publish"}`)
	require.Equal(t, "delivered", gjson.GetBytes(delivered, "response.id").Str)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"slow","input":"block"}`)))
	<-blocked
	for i := 2; i < responsesWebSocketMaxPending; i++ {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"slow","input":"queued"}`)))
	}
	for _, parent := range []string{"other", "parent", "parent"} {
		rejected := responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","stream_id":"a","previous_response_id":%q,"input":"next"}`, parent))
		require.EqualValues(t, 429, gjson.GetBytes(rejected, "status").Int())
	}
	for range 2 {
		rejected := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"publishing","previous_response_id":"delivered","input":"next"}`)
		require.EqualValues(t, 429, gjson.GetBytes(rejected, "status").Int())
	}
	close(unblock)
	for range responsesWebSocketMaxPending - 1 {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").Str)
	}
	for _, id := range []string{"a", "b", "publishing"} {
		event := responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","stream_id":%q,"input":"probe"}`, id))
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").Str)
		if id == "b" {
			require.Equal(t, "parent", gjson.GetBytes(event, "response.parent").Str)
		} else {
			require.Empty(t, gjson.GetBytes(event, "response.parent").Str)
		}
	}
}

func BenchmarkResponsesCacheTurn(b *testing.B) {
	c := newResponsesWebSocketCache(nil)
	l := cacheTestLane(c)
	defer c.detach(l)
	record := cacheTestRecord("turn")
	b.ReportAllocs()
	for b.Loop() {
		c.pin(l)
		l.owner.BeginUpload(256, "delta", true)
		if !l.owner.Budget().Replace(0, 256) {
			b.Fatal("capacity")
		}
		l.owner.RememberReserved(record, 256, "")
		c.unpin(l)
	}
}
