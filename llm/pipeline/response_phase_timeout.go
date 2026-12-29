package pipeline

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

var ErrRequestUploadTimeout = errors.New("upstream request upload timeout")

// responsePhaseGuard separates transport preparation from the response budget.
// Executors without progress callbacks retain the initial response timer.
// Every phase still inherits the caller's overall deadline and cancellation.
type responsePhaseGuard struct {
	mu                 sync.Mutex
	parent             context.Context
	request            *httpclient.Request
	cancel             context.CancelCauseFunc
	timer              *time.Timer
	generation         uint64
	done               bool
	failure            error
	phase              httpclient.TransportPhase
	responseTimeout    time.Duration
	uploadTimeout      time.Duration
	responseCause      error
	wsUploaded         bool
	firstEventDeadline time.Time
	reasoning          bool
}

func newResponsePhaseGuard(ctx context.Context, request *httpclient.Request, responseTimeout, uploadTimeout time.Duration, cause error) (context.Context, *responsePhaseGuard) {
	// Copies made by executors share the attempt's transport recovery handle.
	if request.TransportTrace == nil {
		request.TransportTrace = new(httpclient.TransportTrace)
	}
	if uploadTimeout < 0 {
		uploadTimeout = responseTimeout
	}
	child, cancel := context.WithCancelCause(ctx)
	g := &responsePhaseGuard{parent: ctx, request: request, cancel: cancel, responseTimeout: responseTimeout, uploadTimeout: uploadTimeout, responseCause: cause}
	g.arm(responseTimeout, cause)
	previous := request.OnHTTPProgress
	request.OnHTTPProgress = func(phase httpclient.TransportPhase, at time.Time) {
		g.progress(phase, at)
		if previous != nil {
			previous(phase, at)
		}
	}
	return child, g
}

func (g *responsePhaseGuard) arm(timeout time.Duration, cause error) {
	g.generation++
	if g.timer != nil {
		g.timer.Stop()
	}
	timer := "first_event"
	switch cause {
	case ErrRequestUploadTimeout:
		timer = "upload"
	case ErrNonStreamResponseTimeout:
		timer = "non_stream"
	}
	if limit := g.request.StartDeadline; !limit.IsZero() {
		remaining := max(time.Nanosecond, time.Until(limit))
		if timeout <= 0 || remaining < timeout {
			timeout = remaining
			timer = "start_deadline"
		}
	}
	if timeout <= 0 {
		return
	}
	generation := g.generation
	g.timer = time.AfterFunc(timeout, func() {
		g.mu.Lock()
		if g.done || g.generation != generation || g.parent.Err() != nil {
			g.mu.Unlock()
			return
		}
		failure := g.expireLocked(cause, timer)
		g.mu.Unlock()
		if cause == ErrRequestUploadTimeout {
			g.request.RecoverHTTPUpload()
		}
		g.cancel(failure)
	})
}

// The first error observer can persist the cancellation cause before the
// pipeline sees the socket error. Include replay evidence at that boundary.
func (g *responsePhaseGuard) expireLocked(cause error, timer string) error {
	deadline, _ := g.parent.Deadline()
	g.request.TransportTrace.RecordResponseTimeout(timer, deadline)
	if g.wsUploaded {
		cause = afterUnsafeDispatch(cause)
	}
	g.failure, g.done = cause, true
	return cause
}

func (g *responsePhaseGuard) progress(phase httpclient.TransportPhase, at time.Time) {
	var expired error
	g.mu.Lock()
	defer func() {
		g.mu.Unlock()
		if expired != nil {
			g.cancel(expired)
		}
	}()
	if g.done {
		return
	}
	switch phase {
	case httpclient.TransportWebSocketPreparing:
		g.phase = phase
		g.arm(0, g.responseCause)
	case httpclient.TransportWebSocketStartExpired:
		if g.parent.Err() == nil {
			expired = g.expireLocked(g.responseCause, "start_deadline")
		}
	case httpclient.TransportWebSocketReasoningStarted:
		if g.firstEventDeadline.IsZero() || g.reasoning || !at.Before(g.firstEventDeadline) {
			return
		}
		if _, bounded := g.parent.Deadline(); !bounded && g.request.StartDeadline.IsZero() {
			return
		}
		g.reasoning = true
		g.arm(0, g.responseCause)
	case httpclient.TransportWebSocketReasoningReset:
		if !g.reasoning || g.parent.Err() != nil {
			return
		}
		g.reasoning = false
		if remaining := time.Until(g.firstEventDeadline); remaining > 0 {
			g.arm(remaining, g.responseCause)
		} else {
			// A reset cannot give an expired attempt one more event while
			// waiting for a zero-duration timer to be scheduled.
			if g.timer != nil {
				g.timer.Stop()
			}
			expired = g.expireLocked(g.responseCause, "first_event")
		}
	case httpclient.TransportEncoding:
		// Local optional encoding still inherits the total request deadline.
		// Socket upload and response deadlines start with the next network phase.
		g.phase = phase
		g.arm(0, ErrRequestUploadTimeout)
	case httpclient.TransportStarted:
		if g.phase == httpclient.TransportStarted {
			return
		}
		// Redirects and standard-library safe retries may start a new upload
		// after an earlier attempt was fully written. Keep phase attribution
		// current; the caller's total deadline still bounds all attempts.
		g.phase = phase
		g.arm(g.uploadTimeout, ErrRequestUploadTimeout)
	case httpclient.TransportUploaded, httpclient.TransportHeaders:
		if g.phase == httpclient.TransportWebSocketPreparing && phase == httpclient.TransportUploaded {
			g.phase, g.wsUploaded = phase, true
			wait := g.responseTimeout
			if wait > 0 && g.responseCause == ErrStreamFirstEventTimeout {
				g.firstEventDeadline = at.Add(wait)
				wait = max(time.Nanosecond, time.Until(g.firstEventDeadline))
			}
			g.arm(wait, g.responseCause)
			return
		}
		if g.phase != httpclient.TransportStarted {
			return
		}
		// An early HTTP response (for example a 413) also ends the upload phase.
		g.phase = phase
		g.arm(g.responseTimeout, g.responseCause)
	}
}

func (g *responsePhaseGuard) timeoutError() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failure
}

func (g *responsePhaseGuard) timedOut() bool { return g.timeoutError() != nil }

func (g *responsePhaseGuard) stop() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.done = true
	g.generation++
	if g.timer != nil {
		g.timer.Stop()
	}
}

func (g *responsePhaseGuard) cancelStream() {
	if g != nil {
		g.stop()
		g.cancel(nil)
	}
}

func (g *responsePhaseGuard) completeFirstEventPhase() { g.stop() }

func (g *responsePhaseGuard) acceptFirstEvent() bool {
	g.stop()
	if g.timedOut() {
		return false
	}
	g.request.ReportHTTPProgress(httpclient.TransportFirstEvent, time.Now())
	return true
}

func (g *responsePhaseGuard) finishBeforeFirstEvent(err error) error {
	if g == nil {
		return err
	}
	g.stop()
	if failure := g.timeoutError(); failure != nil {
		err = responseTimeoutError(failure, err)
	} else {
		err = requestTimeoutCause(g.parent, err)
	}
	g.cancel(nil)
	return err
}

func requestTimeoutCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); err != nil && isResponseTimeoutError(cause) {
		return responseTimeoutError(cause, err)
	}
	return err
}

// The first persistence callback runs before the deferred dispatch guard.
func responseTimeoutError(cause, err error) error {
	// A published socket verdict wins over the timer that woke the reader.
	// Keep the replay barrier even if another layer also claimed "not sent".
	if httpclient.IsWebSocketTransportVerdict(err) {
		return afterUnsafeDispatch(err)
	}
	if errors.Is(err, httpclient.ErrRequestMayHaveExecuted) || errors.Is(cause, httpclient.ErrRequestMayHaveExecuted) {
		return afterUnsafeDispatch(cause)
	}
	if httpclient.IsLocalWebSocketRejection(err) {
		return err
	}
	if errors.Is(err, httpclient.ErrRequestNotSent) {
		return errors.Join(httpclient.ErrRequestNotSent, cause)
	}
	return cause
}

// Normalize transport cancellation before persistence and other stream observers
// see it, including a non-stream timeout inherited by an auto-aggregated stream.
type responseTimeoutStream struct {
	streams.Stream[*httpclient.StreamEvent]
	ctx context.Context
}

func (s *responseTimeoutStream) Err() error {
	return requestTimeoutCause(s.ctx, s.Stream.Err())
}
