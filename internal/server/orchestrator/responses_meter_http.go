package orchestrator

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

const httpMeterTimeout = time.Minute

// 只在断开后占用名额；满额时关闭该连接，正常请求无需排队。
var httpMeterSlots = make(chan struct{}, 64)

// 同一个读取者负责等待响应头和读取事件。上游静默时，交付方也能单独退出。
type meteredHTTPStream struct {
	parent           context.Context
	cancelWire       context.CancelFunc
	mayDrain         func() bool
	timeout          time.Duration
	slots            chan struct{}
	meter            *httpAttemptMeter
	shutdown         context.Context
	once             sync.Once
	left             chan struct{}
	ready            chan struct{}
	done             chan struct{}
	events           chan *httpclient.StreamEvent
	current          *httpclient.StreamEvent
	headers          http.Header
	openErr, readErr error
	closeErr         error
	draining         bool
	timer            *time.Timer
	stopShutdown     func() bool
	finishShutdown   func()
}

func (m *httpAttemptMeter) startHTTP(ctx context.Context, owner *streamLifecycle, req *httpclient.Request, send httpclient.StreamFunc, timeout time.Duration, slots chan struct{}) (streams.Stream[*httpclient.StreamEvent], error) {
	if err := owner.downstream.Err(); err != nil {
		return nil, errors.Join(httpclient.ErrRequestNotSent, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(httpclient.ErrRequestNotSent, err)
	}
	wire, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s := &meteredHTTPStream{
		parent: ctx, cancelWire: cancel, timeout: timeout, slots: slots, shutdown: owner.shutdown, meter: m,
		left: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{}),
		events: make(chan *httpclient.StreamEvent),
	}
	s.mayDrain = func() bool {
		if m.correlated || requestWasInterrupted(ctx) {
			return false
		}
		if m.settled.Load() || !req.TransportTrace.UploadedBody() || owner.DeliveryAcknowledged() || owner.shutdown != nil && owner.shutdown.Err() != nil {
			return false
		}
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			return false
		}
		if cause := context.Cause(owner.downstream); cause != nil {
			return cause == context.Canceled //nolint:errorlint // 仅普通客户端断开允许续读，带业务原因的取消仍须停读。
		}
		err := owner.DeliveryError()
		return errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
	}
	wire = httpclient.WithStreamDispatchGuard(wire, func() error {
		if err := owner.downstream.Err(); err != nil {
			return err
		}
		select {
		case <-s.left:
			return context.Canceled
		default:
			return ctx.Err()
		}
	}, cancel)
	stop := context.AfterFunc(ctx, s.leave)
	go func() {
		defer close(s.done)
		defer func() {
			if v := recover(); v != nil {
				s.readErr = errors.New("upstream meter reader failed")
				log.Error(wire, "读取上游计费流异常", log.Any("panic", v))
				select {
				case <-s.ready:
				default:
					s.openErr = s.readErr
					close(s.ready)
				}
			}
		}()
		defer func() {
			stop()
			s.once.Do(func() {})
			s.mayDrain = nil
			cancel()
			if s.draining {
				defer func() { <-slots }()
				if s.finishShutdown != nil {
					defer s.finishShutdown()
				}
				defer m.finishDetachedBudget(wire)
				m.stopAfterSettlement.Store(nil)
				s.timer.Stop()
				if s.stopShutdown != nil {
					s.stopShutdown()
				}
				if err := m.saveFinal(wire); err != nil {
					log.Warn(wire, "保存中断请求的最终用量失败", log.Int("execution_id", m.executionID), log.Cause(err))
				}
			}
		}()
		s.read(wire, req, send)
	}()
	select {
	case <-s.ready:
		if s.openErr != nil {
			return nil, s.openErr
		}
		if err := ctx.Err(); err != nil {
			_ = s.Close()
			return nil, err
		}
		return httpclient.WithResponseHeaders(s, s.headers), nil
	case <-s.left:
		_ = s.Close()
		return nil, ctx.Err()
	}
}

func (s *meteredHTTPStream) read(ctx context.Context, req *httpclient.Request, send httpclient.StreamFunc) {
	source, err := send(ctx, req)
	s.openErr = err
	if err != nil {
		close(s.ready)
		return
	}
	defer func() { s.closeErr = source.Close() }()
	s.headers = httpclient.GetResponseHeaders(source)
	close(s.ready)
	for source.Next() {
		event := source.Current()
		terminal := s.meter.observe(event)
		select {
		case <-s.left:
			s.readErr = s.parent.Err()
		case s.events <- event:
			continue
		}
		if s.draining {
			for !terminal && ctx.Err() == nil && source.Next() {
				terminal = s.meter.observe(source.Current())
			}
		}
		return
	}
	s.readErr = source.Err()
}

func (s *meteredHTTPStream) leave() {
	s.once.Do(func() {
		delay := s.timeout
		if deadline, ok := s.parent.Deadline(); ok {
			delay = min(delay, time.Until(deadline))
		}
		if delay > 0 && s.mayDrain() {
			select {
			case s.slots <- struct{}{}:
				if manager := lifecycle.FromContext(s.parent); manager != nil {
					s.finishShutdown = manager.TrackDetached()
					if s.finishShutdown == nil {
						<-s.slots
						break
					}
				}
				s.draining = true
				s.meter.detached.Store(true)
				s.meter.stopAfterSettlement.Store(&s.cancelWire)
				if s.meter.settled.Load() || s.meter.final.Load() != nil {
					s.cancelWire()
				}
				s.timer = time.AfterFunc(delay, s.cancelWire)
				if s.shutdown != nil {
					s.stopShutdown = context.AfterFunc(s.shutdown, s.cancelWire)
				}
			default:
			}
		}
		if !s.draining {
			s.cancelWire()
		}
		close(s.left)
	})
}

func (s *meteredHTTPStream) Next() bool {
	select {
	case <-s.left:
		return false
	default:
	}
	select {
	case e := <-s.events:
		s.current = e
		return true
	case <-s.left:
		return false
	case <-s.done:
		return false
	}
}

func (s *meteredHTTPStream) Current() *httpclient.StreamEvent { return s.current }

func (s *meteredHTTPStream) Err() error {
	// 读完后，预算清理会取消本次执行的上下文。保留读取结束时的实际结果。
	select {
	case <-s.done:
		return s.readErr
	default:
		return s.parent.Err()
	}
}

func (s *meteredHTTPStream) Close() error {
	s.leave()
	if !s.draining {
		<-s.done
		return s.closeErr
	}
	return nil
}
