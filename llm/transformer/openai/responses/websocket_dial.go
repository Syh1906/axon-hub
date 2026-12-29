package responses

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

// Each handshake owns its hooks. DNS and parallel address attempts may finish
// concurrently, even after DialContext has returned to the request.
type webSocketDialPhases struct {
	mu                     sync.Mutex
	dns, tcp, tls, upgrade time.Time
	dnsEnd, tcpEnd, tlsEnd time.Time
	started, tlsOK         bool
}

func (p *webSocketDialPhases) trace(ctx context.Context) context.Context {
	mark := func(at *time.Time) {
		p.mu.Lock()
		if at.IsZero() {
			*at = time.Now()
		}
		p.mu.Unlock()
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// Gorilla calls GetConn synchronously after local header and proxy
		// validation, immediately before calling its network dialer.
		GetConn:      func(string) { p.started = true },
		DNSStart:     func(httptrace.DNSStartInfo) { mark(&p.dns) },
		DNSDone:      func(httptrace.DNSDoneInfo) { mark(&p.dnsEnd) },
		ConnectStart: func(string, string) { mark(&p.tcp) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				mark(&p.tcpEnd)
			}
		},
		GotConn:           func(httptrace.GotConnInfo) { mark(&p.upgrade) },
		TLSHandshakeStart: func() { mark(&p.tls) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			p.mu.Lock()
			p.tlsEnd, p.tlsOK = time.Now(), err == nil
			p.mu.Unlock()
		},
	})
}

func (p *webSocketDialPhases) result(o httpclient.WebSocketObservation, end time.Time) httpclient.WebSocketDialTiming {
	p.mu.Lock()
	defer p.mu.Unlock()
	duration := func(from, to time.Time) *int64 {
		if from.IsZero() || from.After(end) {
			return nil
		}
		if to.IsZero() || to.After(end) {
			to = end
		}
		return new(to.Sub(from).Microseconds())
	}
	d := httpclient.WebSocketDialTiming{TotalUs: o.Handshake.Microseconds(), Outcome: o.Reason, Status: o.Status,
		DNSUs: duration(p.dns, p.dnsEnd), TCPUs: duration(p.tcp, p.tcpEnd), TLSUs: duration(p.tls, p.tlsEnd)}
	if p.tls.IsZero() {
		d.UpgradeUs = duration(p.upgrade, end)
	} else if p.tlsOK {
		d.UpgradeUs = duration(p.tlsEnd, end)
	}
	return d
}

func dialFailureReason(parent context.Context, end time.Time, err error) (string, int) {
	if deadline, ok := parent.Deadline(); parent.Err() != nil || ok && !end.Before(deadline) {
		return "canceled", 0
	}
	if response, ok := errors.AsType[*httpclient.Error](err); ok {
		if isUpgradeRejection(response) {
			return "upgrade_rejected", response.StatusCode
		}
		if plainBadRequest(response) {
			return "bad_request", response.StatusCode
		}
		return "other", response.StatusCode
	}
	if failure, ok := errors.AsType[net.Error](err); ok && failure.Timeout() {
		return "timeout", 0
	}
	return "network_error", 0
}

func isUpgradeRejection(response *httpclient.Error) bool {
	switch response.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUpgradeRequired, http.StatusNotImplemented:
		return true
	case http.StatusOK:
		return strings.Contains(strings.ToLower(response.Headers.Get("Content-Type")), "json")
	}
	return false
}

func plainBadRequest(response *httpclient.Error) bool {
	if response.StatusCode != http.StatusBadRequest {
		return false
	}
	body := strings.TrimSpace(string(response.Body))
	return body == "" || body == http.StatusText(http.StatusBadRequest)
}
