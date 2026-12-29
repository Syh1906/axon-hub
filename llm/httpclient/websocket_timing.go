package httpclient

import "time"

// Durations are microseconds so loopback handshakes and TCP aborts remain visible.
type WebSocketDialTiming struct {
	DNSUs       *int64 `json:"dns_us,omitempty"`
	TCPUs       *int64 `json:"tcp_us,omitempty"`
	TLSUs       *int64 `json:"tls_us,omitempty"`
	UpgradeUs   *int64 `json:"upgrade_us,omitempty"`
	TotalUs     int64  `json:"total_us"`
	Outcome     string `json:"outcome"`
	ProtectedMs int64  `json:"protected_ms,omitempty"`
	Status      int    `json:"status,omitempty"`
}

type WebSocketCloseTiming struct {
	Reason     string `json:"reason"`
	DurationUs int64  `json:"duration_us"`
	RawClose   bool   `json:"raw_close"`
	Graceful   bool   `json:"graceful,omitempty"`
}

type WebSocketWriteTiming struct {
	Submitted    int                `json:"submitted_bytes"`
	Flushed      int                `json:"flushed_bytes"`
	FirstFlushUs *int64             `json:"first_flush_us,omitempty"`
	LastFlushUs  int64              `json:"last_flush_us,omitempty"`
	DurationUs   int64              `json:"duration_us"`
	TCPStart     *WebSocketTCPInfo  `json:"tcp_start,omitempty"`
	TCPEnd       *WebSocketTCPInfo  `json:"tcp_end,omitempty"`
	TCPDelta     *WebSocketTCPDelta `json:"tcp_delta,omitempty"`
}

// A late checkpoint covers only the slow tail. Queue and window sizes are
// gauges, so their changes can be negative even when ACKs keep advancing.
type WebSocketTCPDelta struct {
	WindowUs   int64  `json:"sample_window_us"`
	Acked      uint64 `json:"bytes_acked"`
	NotSent    int64  `json:"notsent_bytes"`
	Unacked    int64  `json:"unacked_packets"`
	Retrans    uint32 `json:"total_retrans"`
	SendWindow int64  `json:"snd_wnd"`
	OutQueue   *int   `json:"out_queue_bytes,omitempty"`
}

// Counters describe the whole socket, not application delivery. In particular
// OutQueue includes both unacknowledged data and bytes not yet transmitted.
type WebSocketTCPInfo struct {
	OffsetUs   int64  `json:"offset_us"`
	Acked      uint64 `json:"bytes_acked"`
	NotSent    uint32 `json:"notsent_bytes"`
	Unacked    uint32 `json:"unacked_packets"`
	Retrans    uint32 `json:"total_retrans"`
	SendWindow uint32 `json:"snd_wnd"`
	OutQueue   *int   `json:"out_queue_bytes,omitempty"`
}

// The reader can retire a socket either before the writer publishes the
// turn, or after a caller has already taken an immutable Snapshot.
func (t *TransportTrace) RecordWebSocketClose(closeTime WebSocketCloseTiming) {
	if t == nil {
		return
	}
	t.mu.Lock()
	var ws WebSocketTimings
	if t.webSocket != nil {
		ws = *t.webSocket
	}
	ws.Close = &closeTime
	t.webSocket = &ws
	t.mu.Unlock()
}

func (t *TransportTrace) RecordWebSocketPong(at time.Time, generation uint64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	var ws WebSocketTimings
	if t.webSocket != nil {
		ws = *t.webSocket
	}
	if ws.Generation != 0 && ws.Generation != generation {
		t.mu.Unlock()
		return
	}
	ws.Generation = generation
	ws.LastPongAt = &at
	t.webSocket = &ws
	t.mu.Unlock()
}

func (t *TransportTrace) RecordWebSocketDial(dial WebSocketDialTiming) {
	if t == nil {
		return
	}
	t.mu.Lock()
	var ws WebSocketTimings
	if t.webSocket != nil {
		ws.Close = t.webSocket.Close
	}
	ws.Dial = &dial
	t.webSocket = &ws
	t.mu.Unlock()
}
