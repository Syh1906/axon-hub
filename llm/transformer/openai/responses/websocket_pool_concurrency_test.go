package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestResponsesWebSocketPoolFaultIdleRetirementRechecksClaimedSlot(t *testing.T) {
	for _, reason := range []string{"capacity", "expired", "shutdown"} {
		t.Run(reason, func(t *testing.T) {
			server := newPoolFaultServer(t, true)
			client := newPoolFaultClient(t, nil)
			executor := client.executor
			pc, _ := poolFaultCheckout(t, client, server, "idle-candidate")
			pc.mu.Lock()
			pc.lastUsedAt = pc.lastUsedAt.Add(-time.Second)
			pc.mu.Unlock()
			executor.releasePooled(pc, false, false)
			other, _ := poolFaultCheckout(t, client, server, "spare")
			executor.releasePooled(other, false, false)
			// An idle scanner has selected this candidate under e.mu. A
			// checkout already waiting outside e.mu can claim its slot now.
			executor.mu.Lock()
			selected := executor.oldestIdleLocked()
			claimed := poolFaultAsync(func() (bool, error) {
				select {
				case pc.inFlight <- struct{}{}:
				case <-time.After(poolFaultDeadline):
					return false, fmt.Errorf("idle candidate slot was not available")
				}
				pc.mu.Lock()
				valid := !pc.unusable && !pc.closed && !pc.retired && pc.generation != 0
				pc.mu.Unlock()
				return valid, nil
			})
			var retired bool
			func() {
				defer executor.mu.Unlock()
				require.Same(t, pc, selected)
				require.True(t, poolFaultAwait(t, claimed))
				retired = executor.retireIdleLocked(selected, reason)
				require.Same(t, pc, executor.pool[pc.key])
				require.Same(t, other, executor.oldestIdleLocked())
			}()
			require.False(t, retired, "idle-only retirement must not invalidate a qualified active lease")
			lease := poolFaultLease(executor, pc)
			defer lease.release(true)
			var writes atomic.Int32
			timing := new(httpclient.WebSocketTimings)
			ctx, cancel := context.WithTimeout(t.Context(), poolFaultDeadline)
			defer cancel()
			n, err := lease.write(ctx, webSocketCreatePayload{"input": json.RawMessage(`"business after idle selection"`)}, func() { writes.Add(1) }, timing)
			require.NoError(t, err)
			require.Positive(t, n)
			require.EqualValues(t, 1, writes.Load())
			require.Len(t, pc.inFlight, 1)
			// A genuine fault is different from idle reclamation: it must
			// still retire a busy socket without returning the lease's slot.
			executor.evict(pc)
			poolFaultAssertRetired(t, pc)
			require.Len(t, pc.inFlight, 1)
			lease.release(true)
			require.Empty(t, pc.inFlight)
		})
	}
}

func TestResponsesWebSocketPoolFaultCloseBeforeWriterClaim(t *testing.T) {
	for _, continuation := range []bool{false, true} {
		t.Run(fmt.Sprintf("continuation=%t", continuation), func(t *testing.T) {
			server := newPoolFaultServer(t, false)
			client := newPoolFaultClient(t, nil)
			e := client.executor
			request, url, headers := poolFaultRequest(server, "before-write")
			request.TransportTrace = new(httpclient.TransportTrace)
			ctx, cancel := context.WithTimeout(webSocketTestContext(), poolFaultDeadline)
			defer cancel()
			lease, err := e.acquire(ctx, request, url, headers, nil)
			require.NoError(t, err)
			peer := poolFaultReceive(t, server.accepted)
			if continuation {
				require.True(t, lease.pooled.rememberTurn(nil, "parent", 0))
				lease.release(false)
				prior := request.TransportTrace
				request.TransportTrace = new(httpclient.TransportTrace)
				lease, err = e.acquireContinuation(ctx, request, url, headers, "parent")
				require.NoError(t, err)
				defer func() {
					first := prior.Snapshot().WebSocket
					require.NotNil(t, first)
					require.Nil(t, first.Close)
				}()
			}
			defer lease.release(true)
			require.NoError(t, peer.raw.Close())
			poolFaultReceive(t, lease.pooled.readerDone)
			ws := request.TransportTrace.Snapshot().WebSocket
			require.NotNil(t, ws)
			require.NotNil(t, ws.Close)
			require.Equal(t, "read_error", ws.Close.Reason)
			require.True(t, ws.Close.RawClose)
			require.Nil(t, ws.Write)
		})
	}
}

func TestResponsesWebSocketPoolFault1011DuringPartialWritePreservesEvidence(t *testing.T) {
	for _, bufferSize := range []int{0, 16 << 10, 32 << 10, 64 << 10} {
		for _, peerClose := range []bool{false, true} {
			t.Run(fmt.Sprintf("buffer=%d/peer-close=%t", bufferSize, peerClose), func(t *testing.T) {
				// Zero intentionally exercises Gorilla's default 4 KiB buffer,
				// not the executor's configured production write-buffer size.
				frameSize := bufferSize
				if frameSize == 0 {
					frameSize = 4096
				}
				readEnough := make(chan struct{})
				sendClose := make(chan struct{})
				stop := make(chan struct{})
				var upgrades, messages atomic.Int32
				serverResult := make(chan error, 1)
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
					if err != nil {
						serverResult <- err
						return
					}
					upgrades.Add(1)
					raw := poolFaultRaw(conn.NetConn())
					defer raw.Close()
					// Set the receive window before the client can fill an
					// auto-tuned loopback buffer with the whole request.
					if bufferErr := raw.(*net.TCPConn).SetReadBuffer(64 << 10); bufferErr != nil {
						serverResult <- bufferErr
						return
					}
					_, reader, err := conn.NextReader()
					if err != nil {
						serverResult <- err
						return
					}
					messages.Add(1)
					// Consume complete client fragments before applying backpressure.
					// A fixture that never reads may fail in its very first frame,
					// which cannot prove positive partial flush accounting.
					_, err = io.CopyN(io.Discard, reader, int64(4*frameSize))
					if err != nil {
						serverResult <- err
						return
					}
					close(readEnough)
					select {
					case <-sendClose:
					case <-stop:
						return
					}
					serverResult <- conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "sensitive-upstream-close-detail"), time.Now().Add(poolFaultDeadline))
					<-stop
				}))
				t.Cleanup(server.Close)
				t.Cleanup(func() { close(stop) })
				client := newPoolFaultClient(t, nil)
				client.executor.dialer.WriteBufferSize = bufferSize
				// A shared pool can return another subtest's larger buffer;
				// isolate actual Gorilla frame sizes as well as dialer metadata.
				client.executor.dialer.WriteBufferPool = nil
				trace := new(httpclient.TransportTrace)
				var unsafeWrites atomic.Int32
				body, err := json.Marshal(map[string]string{"model": "fault-test", "input": strings.Repeat("x", 13<<20)})
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(webSocketTestContext(), 4*time.Second)
				defer cancel()
				request := &httpclient.Request{URL: server.URL, Headers: http.Header{webSocketSessionHeader: {"partial-1011"}}, Body: body, TransportTrace: trace, OnReplayUnsafe: func() { unsafeWrites.Add(1) }}
				failed := poolFaultAsync(func() (struct{}, error) {
					stream, err := client.executor.DoStream(ctx, request)
					if stream != nil {
						_ = stream.Close()
					}
					return struct{}{}, err
				})
				poolFaultReceive(t, readEnough)
				raw := poolFaultReceive(t, client.raws)
				var lastBytes int64 = -1
				var stalledSince time.Time
				require.Eventually(t, func() bool {
					current := raw.bytes.Load()
					if raw.pending.Load() == 0 || current != lastBytes {
						lastBytes, stalledSince = current, time.Now()
						return false
					}
					// Wait past delayed ACKs, or the next WS fragment can
					// replace our injected deadline before it expires.
					return time.Since(stalledSince) >= 150*time.Millisecond
				}, 3*time.Second, time.Millisecond, "failure must interrupt a blocked real TCP write, not a transient flush")
				if peerClose {
					close(sendClose)
					require.NoError(t, poolFaultReceive(t, serverResult))
				} else {
					// Expire the genuine blocked TCP write without closing its
					// handle, so the deferred TCP end snapshot is still observable.
					require.NoError(t, raw.SetWriteDeadline(time.Now()))
				}
				result := poolFaultReceive(t, failed)
				require.ErrorIs(t, result.err, httpclient.ErrRequestMayHaveExecuted)
				require.NotErrorIs(t, result.err, httpclient.ErrRequestNotSent)
				if peerClose {
					var closeError *websocket.CloseError
					require.ErrorAs(t, result.err, &closeError)
					require.Equal(t, websocket.CloseInternalServerErr, closeError.Code)
					require.Empty(t, closeError.Text, "failure chains must not expose upstream Close text")
					require.NotContains(t, result.err.Error(), "sensitive-upstream-close-detail")
				} else {
					var timeout net.Error
					require.ErrorAs(t, result.err, &timeout)
					require.True(t, timeout.Timeout())
				}
				// TLS may notice a concurrent Close between record writes
				// (net.ErrClosed) or in a blocked write (*net.OpError).
				if !peerClose || !errors.Is(result.err, net.ErrClosed) {
					var writeError *net.OpError
					require.ErrorAs(t, result.err, &writeError)
					require.Equal(t, "write", writeError.Op)
				}
				require.EqualValues(t, 1, unsafeWrites.Load(), "a partial write must not trigger a replay")
				require.EqualValues(t, 1, upgrades.Load())
				require.EqualValues(t, 1, messages.Load())
				ws := trace.Snapshot().WebSocket
				require.NotNil(t, ws)
				require.NotNil(t, ws.Write)
				m := ws.Write
				require.Positive(t, m.Flushed)
				require.Zero(t, m.Flushed%frameSize)
				require.GreaterOrEqual(t, m.Flushed, 4*frameSize)
				require.Less(t, m.Flushed, m.Submitted)
				require.NotNil(t, m.FirstFlushUs)
				require.GreaterOrEqual(t, m.LastFlushUs, *m.FirstFlushUs)
				require.GreaterOrEqual(t, m.DurationUs, m.LastFlushUs)
				require.Positive(t, m.DurationUs)
				if !peerClose && runtime.GOOS == "linux" {
					require.NotNil(t, m.TCPStart)
					require.NotNil(t, m.TCPEnd)
					require.NotNil(t, m.TCPDelta)
					require.NotNil(t, m.TCPStart.OutQueue)
					require.NotNil(t, m.TCPEnd.OutQueue)
					require.Equal(t, m.TCPEnd.OffsetUs-m.TCPStart.OffsetUs, m.TCPDelta.WindowUs)
					require.Positive(t, m.TCPDelta.WindowUs)
				}
			})
		}
	}
}
