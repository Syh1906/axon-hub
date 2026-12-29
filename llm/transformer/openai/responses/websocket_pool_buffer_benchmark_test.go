package responses

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

// The plaintext counter sits above tls.Conn and the record counter below it.
// TLS write-call counts are not record counts: one call can contain multiple
// records, and TCP may accept a record across several partial writes.
type poolBufferWireCounter struct {
	mu        sync.Mutex
	websocket bool
	enabled   bool
	header    [14]byte
	have      int
	need      int
	remaining uint64
	units     uint64
	bytes     uint64
}

func (c *poolBufferWireCounter) enable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enabled = true
	c.have, c.remaining = 0, 0
	c.need = 5
	if c.websocket {
		c.need = 2
	}
}

func (c *poolBufferWireCounter) snapshot() (uint64, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.units, c.bytes
}

func (c *poolBufferWireCounter) record(data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled {
		return
	}
	c.bytes += uint64(len(data))
	for len(data) > 0 {
		if c.remaining != 0 {
			n := min(uint64(len(data)), c.remaining)
			c.remaining -= n
			data = data[int(n):]
			continue
		}
		n := copy(c.header[c.have:c.need], data)
		c.have += n
		data = data[n:]
		if c.have < c.need {
			continue
		}
		if c.websocket && c.need == 2 {
			length := c.header[1] & 0x7f
			if length == 126 {
				c.need += 2
			} else if length == 127 {
				c.need += 8
			}
			if c.header[1]&0x80 != 0 {
				c.need += 4
			}
			if c.have < c.need {
				continue
			}
		}
		if c.websocket {
			c.remaining = uint64(c.header[1] & 0x7f)
			if c.remaining == 126 {
				c.remaining = uint64(binary.BigEndian.Uint16(c.header[2:4]))
			} else if c.remaining == 127 {
				c.remaining = binary.BigEndian.Uint64(c.header[2:10])
			}
			c.units++
			c.need = 2
		} else {
			c.remaining = uint64(binary.BigEndian.Uint16(c.header[3:5]))
			// With TLS 1.3, the outer application-data type also covers
			// encrypted control traffic; the baseline excludes handshakes.
			if c.header[0] == 23 {
				c.units++
			}
			c.need = 5
		}
		c.have = 0
	}
}

type poolBufferWireConn struct {
	net.Conn
	counter *poolBufferWireCounter
}

func (c *poolBufferWireConn) NetConn() net.Conn { return c.Conn }

func (c *poolBufferWireConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	c.counter.record(data[:n])
	return n, err
}

func newPoolBufferAckServer(tb testing.TB) *poolFaultServer {
	tb.Helper()
	fixture := &poolFaultServer{accepted: make(chan *poolFaultPeer, 512), stop: make(chan struct{})}
	upgrader := websocket.Upgrader{}
	fixture.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			tb.Errorf("write-buffer benchmark upgrade: %v", err)
			return
		}
		raw := poolFaultRaw(conn.NetConn())
		fixture.mu.Lock()
		fixture.peers = append(fixture.peers, &poolFaultPeer{conn: conn, raw: raw})
		fixture.mu.Unlock()
		defer raw.Close()
		for {
			_, reader, err := conn.NextReader()
			if err != nil {
				return
			}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, []byte{1}); err != nil {
				return
			}
		}
	}))
	tb.Cleanup(func() {
		fixture.mu.Lock()
		for _, peer := range fixture.peers {
			_ = peer.raw.Close()
		}
		fixture.mu.Unlock()
		fixture.server.Close()
	})
	return fixture
}

func poolBufferConsumeAck(lease *webSocketLease) error {
	reader, consumed, err := lease.nextReader()
	if err != nil {
		return err
	}
	if consumed != nil {
		defer close(consumed)
	}
	var ack [2]byte
	n, err := io.ReadFull(reader, ack[:])
	if err != io.ErrUnexpectedEOF || n != 1 || ack[0] != 1 {
		return fmt.Errorf("invalid benchmark acknowledgement: bytes=%d error=%v", n, err)
	}
	return nil
}

func BenchmarkResponsesWebSocketWriteBuffers(b *testing.B) {
	for _, size := range []int{16 << 10, 32 << 10, 64 << 10} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			server := newPoolBufferAckServer(b)
			client := newPoolFaultClient(b, nil)
			executor := client.executor
			var writePool sync.Pool
			executor.dialer.WriteBufferSize = size
			executor.dialer.WriteBufferPool = &writePool
			frames := &poolBufferWireCounter{websocket: true}
			records := &poolBufferWireCounter{}
			records.enable()
			executor.dialer.NetDialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				raw, err := (&net.Dialer{Timeout: poolFaultDeadline}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				client.mu.Lock()
				client.allRaw = append(client.allRaw, raw)
				client.mu.Unlock()
				secure := tls.Client(&poolBufferWireConn{Conn: raw, counter: records}, &tls.Config{InsecureSkipVerify: true})
				if err := secure.HandshakeContext(ctx); err != nil {
					_ = raw.Close()
					return nil, err
				}
				return &poolBufferWireConn{Conn: secure, counter: frames}, nil
			}
			request, wsURL, headers := poolFaultRequest(server, "write-buffer-benchmark")
			key, _ := executor.poolKey(webSocketTestContext(), request, wsURL, headers)
			pc, err := executor.checkout(context.Background(), request, headers, key, false, false)
			require.NoError(b, err)
			lease := poolFaultLease(executor, pc)
			defer lease.release(true)
			frames.enable()
			payload := webSocketCreatePayload{
				"type":  json.RawMessage(`"response.create"`),
				"input": json.RawMessage(`"` + strings.Repeat("x", 13<<20) + `"`),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			warmBytes, err := lease.write(ctx, payload, nil, &httpclient.WebSocketTimings{})
			require.NoError(b, err)
			require.NoError(b, poolBufferConsumeAck(lease))
			b.SetBytes(int64(warmBytes))
			b.ReportAllocs()
			beforeFrames, _ := frames.snapshot()
			beforeRecords, beforeWire := records.snapshot()
			beforeCPU := poolBufferCPUSeconds(b)
			b.ResetTimer()
			for range b.N {
				_, err := lease.write(ctx, payload, nil, &httpclient.WebSocketTimings{})
				if err != nil {
					b.Fatal(err)
				}
				if err := poolBufferConsumeAck(lease); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			afterCPU := poolBufferCPUSeconds(b)
			afterFrames, _ := frames.snapshot()
			afterRecords, afterWire := records.snapshot()
			require.GreaterOrEqual(b, afterFrames-beforeFrames, uint64(b.N))
			require.GreaterOrEqual(b, afterRecords-beforeRecords, uint64(b.N)*uint64(warmBytes/16384), "TLS records must be counted independently from larger WS frames")
			b.ReportMetric(float64(afterFrames-beforeFrames)/float64(b.N), "WS-frames/op")
			b.ReportMetric(float64(afterRecords-beforeRecords)/float64(b.N), "TLS-records/op")
			b.ReportMetric(float64(afterWire-beforeWire)/float64(b.N), "TLS-wire-B/op")
			if afterCPU > beforeCPU {
				b.ReportMetric((afterCPU-beforeCPU)*float64(time.Second)/float64(b.N), "CPU-ns/op")
			}
		})
	}
}

func BenchmarkResponsesWebSocketIdle128(b *testing.B) {
	for _, size := range []int{16 << 10, 32 << 10, 64 << 10} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.ReportAllocs()
			server := newPoolFaultServer(b, true)
			client := newPoolFaultClient(b, nil)
			var writePool sync.Pool
			dialer := *client.executor.dialer
			dialer.WriteBufferSize = size
			dialer.WriteBufferPool = &writePool
			var idleHeap, cleanupCPU float64
			for iteration := range b.N {
				b.StopTimer()
				client.executor = NewWebSocketExecutor(nil)
				client.executor.dialer = &dialer
				runtime.GC()
				var before, idle runtime.MemStats
				runtime.ReadMemStats(&before)
				b.StartTimer()
				connections := make([]*pooledWebSocketConn, 128)
				for i := range connections {
					pc, _ := poolFaultCheckout(b, client, server, fmt.Sprintf("idle-benchmark-%d-%d", iteration, i))
					lease := poolFaultLease(client.executor, pc)
					_, err := lease.write(context.Background(), webSocketCreatePayload{"input": json.RawMessage(`"warm"`)}, nil, &httpclient.WebSocketTimings{})
					require.NoError(b, err)
					lease.release(false)
					connections[i] = pc
				}
				b.StopTimer()
				runtime.GC()
				runtime.ReadMemStats(&idle)
				idleHeap += float64(int64(idle.HeapAlloc) - int64(before.HeapAlloc))
				beforeCPU := poolBufferCPUSeconds(b)
				started := time.Now()
				require.NoError(b, client.executor.Close())
				elapsed := time.Since(started)
				cleanupCPU += poolBufferCPUSeconds(b) - beforeCPU
				for _, pc := range connections {
					poolFaultAssertRetired(b, pc)
					require.Empty(b, pc.inFlight)
				}
				require.Eventually(b, func() bool { return server.active.Load() == 0 }, poolFaultDeadline, time.Millisecond)
				b.ReportMetric(float64(elapsed.Nanoseconds()), "last-close-ns/128")
				server.mu.Lock()
				server.peers = nil
				server.mu.Unlock()
				client.mu.Lock()
				client.allRaw = nil
				client.mu.Unlock()
			}
			b.ReportMetric(idleHeap/float64(b.N*128), "idle-live-B/conn")
			if cleanupCPU > 0 {
				b.ReportMetric(cleanupCPU*float64(time.Second)/float64(b.N), "close-CPU-ns/128")
			}
		})
	}
}
