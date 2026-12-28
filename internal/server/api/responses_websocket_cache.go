package api

import (
	"container/heap"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
)

// A cache owns only idle references. Pinning at enqueue (not execution) keeps a
// slow turn or a queued continuation out of both expiry and capacity eviction.
type responsesWebSocketCache struct {
	system    *biz.SystemService
	loadMu    sync.Mutex
	loading   *responsesSettingsLoad
	policy    atomic.Pointer[responsesCachePolicy]
	used      atomic.Int64
	mu        sync.Mutex
	idle      idleResponsesLanes
	idleBytes int64
	timer     *time.Timer
	deadline  time.Time
}

type responsesSettingsLoad struct {
	done chan struct{}
	err  error
}

type responsesCachePolicy struct {
	biz.ResponsesWebSocketSettings

	revision    uint64
	refreshAt   time.Time
	pingChanged chan struct{}
}

func newResponsesWebSocketCache(system *biz.SystemService) *responsesWebSocketCache {
	c := &responsesWebSocketCache{system: system}
	c.policy.Store(&responsesCachePolicy{ResponsesWebSocketSettings: biz.DefaultResponsesWebSocketSettings(), pingChanged: make(chan struct{})})
	return c
}

// Only one socket refreshes the instance policy. Neither a model token nor a
// heartbeat needs a per-connection settings query. Local writes bypass the TTL.
func (c *responsesWebSocketCache) refresh(ctx context.Context) (loadErr error) {
	if c.system == nil {
		return nil
	}
	current := c.policy.Load()
	if current.revision == c.system.ResponsesWebSocketRevision() && time.Now().Before(current.refreshAt) {
		return nil
	}
	c.loadMu.Lock()
	current = c.policy.Load()
	revision := c.system.ResponsesWebSocketRevision()
	if current.revision == revision && time.Now().Before(current.refreshAt) {
		c.loadMu.Unlock()
		return nil
	}
	if loading := c.loading; loading != nil {
		c.loadMu.Unlock()
		if !current.refreshAt.IsZero() {
			return nil
		}
		select {
		case <-loading.done:
			return loading.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.loading = &responsesSettingsLoad{done: make(chan struct{})}
	c.loadMu.Unlock()
	defer func() {
		c.loadMu.Lock()
		c.loading.err = loadErr
		close(c.loading.done)
		c.loading = nil
		c.loadMu.Unlock()
	}()
	// Keep the settings read shorter than the minimum ping interval, even
	// when the socket itself has no request deadline.
	// A shared refresh belongs to the instance, not to the first socket.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	settings, err := c.system.ResponsesWebSocketSettings(readCtx)
	if err != nil {
		if current.refreshAt.IsZero() {
			return err
		}
		// A settings outage must not break already negotiated sessions or
		// trigger a retry for every new turn on the instance.
		log.Warn(ctx, "Keeping last known Responses WebSocket settings", log.Cause(err))
		settings = current.ResponsesWebSocketSettings
	}
	c.configure(&responsesCachePolicy{ResponsesWebSocketSettings: settings, revision: revision, refreshAt: time.Now().Add(10 * time.Second)})
	return nil
}

func (c *responsesWebSocketCache) configure(next *responsesCachePolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.policy.Load()
	next.pingChanged = old.pingChanged
	if next.PingSeconds != old.PingSeconds {
		next.pingChanged = make(chan struct{})
	}
	c.policy.Store(next)
	if next.pingChanged != old.pingChanged {
		close(old.pingChanged)
	}
	if old.ResponsesWebSocketSettings == next.ResponsesWebSocketSettings {
		return
	}
	if old.CacheEnabled && !next.CacheEnabled {
		// generate=false owns an outstanding protocol promise, not a
		// replayable model response. It stays subject to TTL and capacity.
		kept := c.idle[:0]
		c.idleBytes = 0
		for _, l := range c.idle {
			l.owner.DropHistory("disabled")
			l.index = -1
			l.idleBytes = int64(l.session.warmupBytes)
			c.idleBytes += l.idleBytes
			if l.session.warmupID != "" {
				l.last = l.session.warmupAt
				l.index = len(kept)
				kept = append(kept, l)
			}
		}
		clear(c.idle[len(kept):])
		c.idle = kept
		heap.Init(&c.idle)
	}
	c.sweepLocked(time.Now())
}

func (c *responsesWebSocketCache) pin(l *responsesWebSocketLane) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.queued == 0 && l.index >= 0 {
		if c.expired(l, time.Now()) {
			c.drop(l, "expired")
		} else {
			c.removeIdle(l)
		}
	}
	l.queued++
}

func (c *responsesWebSocketCache) unpin(l *responsesWebSocketLane) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l.queued--
	if l.queued != 0 {
		return
	}
	if !c.policy.Load().CacheEnabled {
		l.owner.DropHistory("disabled")
	}
	at, size := l.owner.RetainedHistory()
	l.last = at
	if l.session.warmupAt.After(l.last) {
		l.last = l.session.warmupAt
	}
	if !l.last.IsZero() {
		l.idleBytes = int64(size + l.session.warmupBytes)
		c.idleBytes += l.idleBytes
		heap.Push(&c.idle, l)
		c.sweepLocked(time.Now())
	}
}

func (c *responsesWebSocketCache) detach(l *responsesWebSocketLane) {
	c.mu.Lock()
	if l.index >= 0 {
		c.removeIdle(l)
	}
	if len(c.idle) == 0 && c.timer != nil {
		c.timer.Stop()
		c.deadline = time.Time{}
	}
	c.mu.Unlock()
	l.owner.Close()
	l.session.releaseWarmup()
}

// Releases must not take mu: eviction can release the same connection's budget.
func (c *responsesWebSocketCache) adjust(delta int) bool {
	if delta < 0 {
		c.used.Add(int64(delta))
		return true
	}
	if c.tryGrow(int64(delta)) {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(time.Now())
	limit := int64(c.policy.Load().CacheMiB) << 20
	// Claim the space before dropping idle entries. Concurrent uploads
	// cannot take the freed bytes between two evictions.
	for {
		n := c.used.Load()
		if n-c.idleBytes+int64(delta) > limit {
			return false
		}
		if c.used.CompareAndSwap(n, n+int64(delta)) {
			break
		}
	}
	for c.used.Load() > limit {
		c.drop(c.idle[0], "evicted")
	}
	return true
}

func (c *responsesWebSocketCache) tryGrow(delta int64) bool {
	for {
		n := c.used.Load()
		if n+delta > int64(c.policy.Load().CacheMiB)<<20 {
			return false
		}
		if c.used.CompareAndSwap(n, n+delta) {
			return true
		}
	}
}

func (c *responsesWebSocketCache) removeIdle(l *responsesWebSocketLane) {
	heap.Remove(&c.idle, l.index)
	c.idleBytes -= l.idleBytes
	l.idleBytes = 0
}

func (c *responsesWebSocketCache) drop(l *responsesWebSocketLane, reason string) {
	c.removeIdle(l)
	l.owner.DropHistory(reason)
	if l.session.warmupID != "" {
		l.owner.ForgetWarmup(l.session.warmupID, reason)
		l.session.releaseWarmup()
	}
}

func (c *responsesWebSocketCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(time.Now())
}

func (c *responsesWebSocketCache) expireLocked(now time.Time) {
	for len(c.idle) > 0 && c.expired(c.idle[0], now) {
		c.drop(c.idle[0], "expired")
	}
}

func (c *responsesWebSocketCache) expired(l *responsesWebSocketLane, now time.Time) bool {
	ttl := time.Duration(c.policy.Load().IdleMinutes) * time.Minute
	return ttl > 0 && now.Sub(l.last) >= ttl
}

// A single timer per instance wakes at the oldest idle deadline. Removing the
// oldest entry may wake it early; do not retime on every turn in that case.
func (c *responsesWebSocketCache) sweepLocked(now time.Time) {
	policy := c.policy.Load()
	for len(c.idle) > 0 {
		l := c.idle[0]
		switch {
		case c.expired(l, now):
			c.drop(l, "expired")
		case c.used.Load() > int64(policy.CacheMiB)<<20:
			c.drop(l, "evicted")
		default:
			if policy.IdleMinutes == 0 {
				return
			}
			next := l.last.Add(time.Duration(policy.IdleMinutes) * time.Minute)
			if c.deadline.IsZero() || next.Before(c.deadline) {
				c.deadline = next
				if c.timer == nil {
					c.timer = time.AfterFunc(next.Sub(now), c.sweep)
				} else {
					c.timer.Reset(next.Sub(now))
				}
			}
			return
		}
	}
}

func (c *responsesWebSocketCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = time.Time{}
	c.sweepLocked(time.Now())
}

type idleResponsesLanes []*responsesWebSocketLane

func (h idleResponsesLanes) Len() int           { return len(h) }
func (h idleResponsesLanes) Less(i, j int) bool { return h[i].last.Before(h[j].last) }
func (h idleResponsesLanes) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}

func (h *idleResponsesLanes) Push(v any) {
	l, ok := v.(*responsesWebSocketLane)
	if !ok {
		panic("idle Responses heap requires a WebSocket lane")
	}
	l.index = len(*h)
	*h = append(*h, l)
}

func (h *idleResponsesLanes) Pop() any {
	i := len(*h) - 1
	l := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	l.index = -1
	return l
}
