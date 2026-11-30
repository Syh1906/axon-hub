package lifecycle

import (
	"context"
	"errors"
	"sync"
)

type contextKey struct{}

// Manager owns cancellation that is independent from net/http connection
// lifetime. It is attached to request contexts by the server and canceled
// before HTTP shutdown starts.
type Manager struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	once     sync.Once
	mu       sync.Mutex
	detached int
	idle     chan struct{}
}

func New() *Manager {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Manager{ctx: ctx, cancel: cancel}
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
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
