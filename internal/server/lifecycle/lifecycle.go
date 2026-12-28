package lifecycle

import (
	"context"
	"errors"
	"sync"
)

type contextKey struct{}

// Manager separates graceful admission shutdown from forced cancellation,
// including upgraded handlers that net/http no longer tracks.
type Manager struct {
	ctx          context.Context
	cancel       context.CancelCauseFunc
	drain        context.Context
	beginDrain   context.CancelFunc
	once         sync.Once
	mu           sync.Mutex
	handlers     int
	handlersIdle chan struct{}
	detached     int
	idle         chan struct{}
}

func New() *Manager {
	ctx, cancel := context.WithCancelCause(context.Background())
	drain, beginDrain := context.WithCancel(context.Background())
	return &Manager{ctx: ctx, cancel: cancel, drain: drain, beginDrain: beginDrain}
}

func (m *Manager) Context() context.Context {
	if m == nil {
		return context.Background()
	}
	return m.ctx
}

func (m *Manager) Attach(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKey{}, m)
}

func FromContext(ctx context.Context) *Manager {
	manager, _ := ctx.Value(contextKey{}).(*Manager)
	return manager
}

// DrainContext ends when admission stops, before execution is canceled.
func (m *Manager) DrainContext() context.Context {
	return m.drain
}

func (m *Manager) BeginDrain() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beginDrain()
}

// TrackHandler registers a hijacking handler before it can escape net/http's
// shutdown wait. A nil release means admission has already closed.
func (m *Manager) TrackHandler() func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drain.Err() != nil {
		return nil
	}
	if m.handlers == 0 {
		m.handlersIdle = make(chan struct{})
	}
	m.handlers++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.handlers--
		if m.handlers == 0 {
			close(m.handlersIdle)
		}
	}
}

// WaitHandlers is called after BeginDrain seals the registration set.
func (m *Manager) WaitHandlers(ctx context.Context) error {
	m.mu.Lock()
	idle := m.handlersIdle
	m.mu.Unlock()
	return waitIdle(ctx, idle)
}

func (m *Manager) Shutdown(cause error) {
	if m == nil {
		return
	}
	if cause == nil {
		cause = errors.New("server shutdown")
	}
	m.once.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.beginDrain()
		m.cancel(cause)
	})
}

// TrackDetached registers billing cleanup before the HTTP handler may return.
// Shutdown refuses new registrations while allowing admitted work to finish.
func (m *Manager) TrackDetached() func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return nil
	}
	if m.detached == 0 {
		m.idle = make(chan struct{})
	}
	m.detached++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.detached--
		if m.detached == 0 {
			close(m.idle)
		}
	}
}

func (m *Manager) WaitDetached(ctx context.Context) error {
	m.mu.Lock()
	idle := m.idle
	m.mu.Unlock()
	return waitIdle(ctx, idle)
}

func waitIdle(ctx context.Context, idle <-chan struct{}) error {
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	default:
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
