package pipeline

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestWebSocketAddressDeadlineBeforeGuardCallback(t *testing.T) {
	for _, cause := range []error{ErrStreamFirstEventTimeout, ErrNonStreamResponseTimeout} {
		synctest.Test(t, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := &httpclient.Request{StartDeadline: time.Now().Add(time.Second)}
			ctx, guard := newResponsePhaseGuard(parent, r, time.Minute, 0, cause)
			r.ReportWebSocketProgress(httpclient.TransportWebSocketPreparing, time.Now())
			// Hold back the timer to force the socket-first ordering.
			require.True(t, guard.timer.Stop())
			time.Sleep(time.Second)
			require.NoError(t, ctx.Err())
			r.ReportWebSocketProgress(httpclient.TransportWebSocketStartExpired, time.Now())
			raw := errors.Join(httpclient.ErrRequestNotSent, context.DeadlineExceeded)
			for _, err := range []error{requestTimeoutCause(ctx, raw), guard.finishBeforeFirstEvent(raw)} {
				require.ErrorIs(t, err, cause)
				require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
				require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
			}
			require.Equal(t, "start_deadline", r.TransportTrace.Snapshot().Timeout.Timer)
			require.NoError(t, parent.Err())
		})
	}
}

func TestWebSocketAggregateTimeoutPreservesTransportVerdict(t *testing.T) {
	relay := &httpclient.Error{StatusCode: 502, Body: []byte(`{"error":{"code":"upstream_websocket_closed_1011"}}`)}
	for _, verdict := range []error{httpclient.ErrWebSocketHeartbeatTimeout, &websocket.CloseError{Code: websocket.CloseInternalServerErr}, errors.Join(httpclient.ErrWebSocketPeerClosed1011, relay)} {
		synctest.Test(t, func(t *testing.T) {
			r := new(httpclient.Request)
			ctx, outer := newResponsePhaseGuard(t.Context(), r, time.Second, 0, ErrNonStreamResponseTimeout)
			streamCtx, inner := newResponsePhaseGuard(ctx, r, 0, 0, ErrStreamFirstEventTimeout)
			r.ReportWebSocketProgress(httpclient.TransportWebSocketPreparing, time.Now())
			r.ReportWebSocketProgress(httpclient.TransportUploaded, time.Now())
			raw := &continuationRawStream{err: errors.Join(httpclient.ErrRequestMayHaveExecuted, verdict)}
			stream := &responseTimeoutStream{Stream: raw, ctx: streamCtx}
			<-ctx.Done()
			require.True(t, outer.timedOut())
			require.False(t, inner.timedOut())
			source := streams.Map(stream, func(*httpclient.StreamEvent) *llm.Response { return nil })
			p := &pipeline{emptyResponseDetection: true}
			_, err := p.preReadLlmStream(ctx, source, inner)
			err = outer.finishBeforeFirstEvent(inner.finishBeforeFirstEvent(err))
			require.ErrorIs(t, err, verdict)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, ErrNonStreamResponseTimeout)
			if errors.Is(verdict, httpclient.ErrWebSocketPeerClosed1011) {
				require.ErrorIs(t, err, relay)
			}
		})
	}
}

func TestWebSocketPhaseTimeoutPreservesTransportVerdict(t *testing.T) {
	for _, verdict := range []error{httpclient.ErrWebSocketHeartbeatTimeout, &websocket.CloseError{Code: websocket.CloseInternalServerErr}, errors.Join(httpclient.ErrWebSocketPeerClosed1011, &httpclient.Error{StatusCode: 502})} {
		synctest.Test(t, func(t *testing.T) {
			r := new(httpclient.Request)
			ctx, g := newResponsePhaseGuard(t.Context(), r, time.Second, 0, ErrStreamFirstEventTimeout)
			r.ReportWebSocketProgress(httpclient.TransportWebSocketPreparing, time.Now())
			r.ReportWebSocketProgress(httpclient.TransportUploaded, time.Now())
			raw := &continuationRawStream{err: errors.Join(httpclient.ErrRequestMayHaveExecuted, verdict)}
			stream := &responseTimeoutStream{Stream: raw, ctx: ctx}
			<-ctx.Done()
			llmStream := streams.Map(stream, func(*httpclient.StreamEvent) *llm.Response { return nil })
			ok, err := nextLlmStreamEvent(ctx, llmStream, true, g)
			require.False(t, ok)
			for _, got := range []error{stream.Err(), err, g.finishBeforeFirstEvent(err)} {
				require.ErrorIs(t, got, verdict)
				require.ErrorIs(t, got, httpclient.ErrRequestMayHaveExecuted)
				require.NotErrorIs(t, got, ErrStreamFirstEventTimeout)
			}
		})
	}
	rejection := errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrHTTPUploadBudget)
	require.ErrorIs(t, responseTimeoutError(ErrRequestUploadTimeout, rejection), httpclient.ErrHTTPUploadBudget)
	mixed := responseTimeoutError(ErrRequestUploadTimeout, errors.Join(rejection, httpclient.ErrRequestMayHaveExecuted))
	require.ErrorIs(t, mixed, httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, mixed, httpclient.ErrRequestNotSent)
}

func TestWebSocketResponseClockStartsAtUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var events []httpclient.TransportPhase
		r := &httpclient.Request{OnHTTPProgress: func(phase httpclient.TransportPhase, _ time.Time) { events = append(events, phase) }}
		ctx, guard := newResponsePhaseGuard(t.Context(), r, time.Second, time.Second, ErrStreamFirstEventTimeout)
		defer guard.cancelStream()
		r.ReportWebSocketProgress(httpclient.TransportWebSocketPreparing, time.Now())
		time.Sleep(3 * time.Second)
		require.NoError(t, ctx.Err())
		r.TransportTrace.WebSocketFrameWritten()
		r.ReportWebSocketProgress(httpclient.TransportUploaded, time.Now())
		time.Sleep(900 * time.Millisecond)
		require.NoError(t, ctx.Err())
		time.Sleep(200 * time.Millisecond)
		require.ErrorIs(t, context.Cause(ctx), ErrStreamFirstEventTimeout)
		require.ErrorIs(t, context.Cause(ctx), httpclient.ErrRequestMayHaveExecuted)
		require.NotErrorIs(t, guard.finishBeforeFirstEvent(ctx.Err()), httpclient.ErrRequestNotSent)
		require.Equal(t, []httpclient.TransportPhase{httpclient.TransportWebSocketPreparing, httpclient.TransportUploaded}, events)
		timing := r.TransportTrace.Snapshot()
		require.False(t, timing.HTTPObserved)
		require.True(t, timing.UploadCompleted)
		require.Equal(t, "first_event", timing.Timeout.Timer)
	})
}

func TestWebSocketPreparationFallbackAndNestedGuards(t *testing.T) {
	for _, mode := range []string{"fallback", "aggregate", "address", "parent"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := t.Context()
				r := new(httpclient.Request)
				if mode == "parent" {
					var cancel context.CancelFunc
					parent, cancel = context.WithTimeout(parent, time.Second)
					defer cancel()
				}
				if mode == "address" {
					r.StartDeadline = time.Now().Add(time.Second)
				}
				outer, full := newResponsePhaseGuard(parent, r, 2*time.Second, time.Second, ErrNonStreamResponseTimeout)
				defer full.cancelStream()
				ctx, inner := newResponsePhaseGuard(outer, r, 0, time.Second, ErrStreamFirstEventTimeout)
				defer inner.cancelStream()
				r.ReportWebSocketProgress(httpclient.TransportWebSocketPreparing, time.Now())
				time.Sleep(3 * time.Second)
				switch mode {
				case "address":
					require.Error(t, ctx.Err())
					require.Equal(t, "start_deadline", r.TransportTrace.Snapshot().Timeout.Timer)
					require.NotErrorIs(t, context.Cause(ctx), httpclient.ErrRequestMayHaveExecuted)
				case "parent":
					require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
				case "fallback":
					require.NoError(t, ctx.Err())
					r.ReportHTTPProgress(httpclient.TransportStarted, time.Now())
					time.Sleep(1500 * time.Millisecond)
					require.ErrorIs(t, context.Cause(ctx), ErrRequestUploadTimeout)
					require.NotErrorIs(t, context.Cause(ctx), httpclient.ErrRequestMayHaveExecuted)
					require.True(t, r.TransportTrace.Snapshot().HTTPObserved)
				case "aggregate":
					require.NoError(t, ctx.Err())
					r.ReportWebSocketProgress(httpclient.TransportUploaded, time.Now())
					r.ReportWebSocketProgress(httpclient.TransportWebSocketReasoningStarted, time.Now())
					require.True(t, inner.acceptFirstEvent())
					time.Sleep(3 * time.Second)
					require.ErrorIs(t, context.Cause(outer), ErrNonStreamResponseTimeout)
					require.ErrorIs(t, context.Cause(ctx), httpclient.ErrRequestMayHaveExecuted)
				}
			})
		})
	}
}

func TestWebSocketNegotiatedReasoningBudget(t *testing.T) {
	for _, mode := range []string{"reset_expired", "reset_remaining", "no_limit", "disabled", "address_limit", "first_event", "before_write"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := t.Context()
				r := new(httpclient.Request)
				if mode == "address_limit" {
					r.StartDeadline = time.Now().Add(5 * time.Second)
				} else if mode != "no_limit" {
					var cancel context.CancelFunc
					parent, cancel = context.WithTimeout(parent, 10*time.Second)
					defer cancel()
				}
				first := 2 * time.Second
				if mode == "disabled" {
					first = 0
				}
				ctx, g := newResponsePhaseGuard(parent, r, first, 0, ErrStreamFirstEventTimeout)
				defer g.cancelStream()
				signal := func(p httpclient.TransportPhase) { r.ReportWebSocketProgress(p, time.Now()) }
				signal(httpclient.TransportWebSocketPreparing)
				signal(httpclient.TransportWebSocketReasoningStarted)
				signal(httpclient.TransportUploaded)
				time.Sleep(time.Second)
				if mode != "before_write" {
					signal(httpclient.TransportWebSocketReasoningStarted)
				}
				if mode == "reset_remaining" {
					signal(httpclient.TransportWebSocketReasoningReset)
				}
				time.Sleep(1500 * time.Millisecond)
				switch mode {
				case "no_limit", "before_write", "reset_remaining":
					require.ErrorIs(t, context.Cause(ctx), ErrStreamFirstEventTimeout)
				case "reset_expired":
					require.NoError(t, ctx.Err())
					signal(httpclient.TransportWebSocketReasoningReset)
					require.ErrorIs(t, context.Cause(ctx), ErrStreamFirstEventTimeout)
					require.False(t, g.acceptFirstEvent())
				case "address_limit":
					require.NoError(t, ctx.Err())
					time.Sleep(3 * time.Second)
					require.ErrorIs(t, context.Cause(ctx), ErrStreamFirstEventTimeout)
					require.Equal(t, "start_deadline", r.TransportTrace.Snapshot().Timeout.Timer)
				case "disabled", "first_event":
					if mode == "first_event" {
						require.True(t, g.acceptFirstEvent())
					}
					signal(httpclient.TransportWebSocketReasoningReset)
					time.Sleep(4 * time.Second)
					require.NoError(t, ctx.Err())
				}
			})
		})
	}
}
