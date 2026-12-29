package responses

import (
	"math/rand/v2"
	"net"
	"time"

	"golang.org/x/sys/unix"

	"github.com/looplj/axonhub/llm/httpclient"
)

func measureWebSocketTCP(conn net.Conn, start time.Time, timing *httpclient.WebSocketWriteTiming) func() {
	return measureWebSocketTCPWindow(conn, start, timing, timing.Submitted >= 256<<10 || rand.IntN(32) == 0)
}

func measureWebSocketTCPWindow(conn net.Conn, start time.Time, timing *httpclient.WebSocketWriteTiming, baseline bool) func() {
	tcp, ok := webSocketRawConn(conn).(*net.TCPConn)
	if !ok {
		return nil
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return nil
	}
	sample := func() *httpclient.WebSocketTCPInfo {
		var result *httpclient.WebSocketTCPInfo
		_ = raw.Control(func(fd uintptr) {
			info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
			if err != nil {
				return
			}
			result = &httpclient.WebSocketTCPInfo{OffsetUs: time.Since(start).Microseconds(), Acked: info.Bytes_acked,
				NotSent: info.Notsent_bytes, Unacked: info.Unacked, Retrans: info.Total_retrans, SendWindow: info.Snd_wnd}
			// Linux TIOCOUTQ is the socket SIOCOUTQ ioctl, not TCP_INFO's packet count.
			if n, err := unix.IoctlGetInt(int(fd), unix.TIOCOUTQ); err == nil {
				result.OutQueue = &n
			}
		})
		return result
	}
	var slow *time.Timer
	var done chan struct{}
	if baseline {
		timing.TCPStart = sample()
	} else {
		done = make(chan struct{})
		slow = time.AfterFunc(5*time.Second, func() {
			defer close(done)
			defer recoverWebSocketWorker("TCP checkpoint")
			timing.TCPStart = sample()
		})
	}
	return func() {
		if slow != nil {
			if slow.Stop() {
				return
			}
			<-done
		}
		first := timing.TCPStart
		if first == nil {
			return
		}
		last := sample()
		if last == nil {
			return
		}
		timing.TCPEnd = last
		timing.TCPDelta = &httpclient.WebSocketTCPDelta{
			WindowUs:   last.OffsetUs - first.OffsetUs,
			Acked:      last.Acked - first.Acked,
			NotSent:    int64(last.NotSent) - int64(first.NotSent),
			Unacked:    int64(last.Unacked) - int64(first.Unacked),
			Retrans:    last.Retrans - first.Retrans,
			SendWindow: int64(last.SendWindow) - int64(first.SendWindow),
		}
		if last.OutQueue != nil && first.OutQueue != nil {
			timing.TCPDelta.OutQueue = new(*last.OutQueue - *first.OutQueue)
		}
	}
}
