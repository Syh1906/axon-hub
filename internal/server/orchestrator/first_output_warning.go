package orchestrator

import (
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm/httpclient"
)

// Deliver holds streamLifecycle.mu through a client write. The warning must
// still run while that write is blocked, without changing delivery ownership.
type firstOutputWatch struct {
	mu      sync.Mutex
	owner   *streamLifecycle
	attempt *contexts.AttemptClock
	timer   *time.Timer
}

func (w *firstOutputWatch) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clearLocked()
}

func (w *firstOutputWatch) clearLocked() {
	w.owner, w.attempt = nil, nil
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

func (s *streamLifecycle) observeFirstOutput(r *httpclient.Request, a *contexts.AttemptClock, first time.Duration) {
	// The 180s/240s first-event tiers use a 120s/180s diagnostic window.
	// Custom timeouts never turn this warning into another cancellation.
	window := min(3*time.Minute, max(2*time.Minute, first-time.Minute))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.progressClock != a {
		return
	}
	// HTTP progress hooks and attempt clocks may outlive delivery. Both
	// must capture only the detachable watch, never the request or stream.
	w := &firstOutputWatch{owner: s, attempt: a}
	s.outputWatch = w
	a.OnProtocolOutput = w.stop
	previous := r.OnHTTPProgress
	r.OnHTTPProgress = func(phase httpclient.TransportPhase, at time.Time) {
		if previous != nil {
			previous(phase, at)
		}
		if phase != httpclient.TransportFirstEvent {
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.owner == nil || w.timer != nil || !w.attempt.ProtocolFirstOutput().IsZero() {
			return
		}
		w.timer = time.AfterFunc(time.Until(at.Add(window)), func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			s, a := w.owner, w.attempt
			w.clearLocked()
			if s == nil || !a.ProtocolFirstOutput().IsZero() || s.execution.Err() != nil {
				return
			}
			ws := a.Trace.Snapshot().WebSocket
			var pong *time.Time
			if ws != nil {
				pong = ws.LastPongAt
			}
			log.Warn(s.execution, "上游首个事件后仍未收到有效模型输出",
				log.Int("execution_id", a.ID), log.Int("channel_id", a.ChannelID),
				log.Duration("wait", time.Since(at)), log.Bool("response_created", a.ReceivedResponseCreated()),
				log.Any("last_matched_pong", pong), log.Bool("downstream_writing", s.writing.Load()))
		})
	}
}
