package biz

import (
	"sync"

	"github.com/hashicorp/golang-lru/v2/simplelru"
)

// WebSocketHealthConsumer identifies independent subscribers to one physical fault.
type WebSocketHealthConsumer uint8

const (
	WebSocketHealthPerformance WebSocketHealthConsumer = 1 << iota
	WebSocketHealthBreaker
	WebSocketHealthGate
	WebSocketHealthTidegate
)

type webSocketFault struct {
	outcome HealthGateOutcome
	seen    WebSocketHealthConsumer
}

type webSocketRouteHealth struct {
	mu      sync.Mutex
	streaks *simplelru.LRU[ChannelModelKey, struct{}]
	faults  *simplelru.LRU[uint64, webSocketFault]
}

// WebSocketRouteFailure records a retired socket once, even if a pre-read
// close, a raw error callback and finalization report it in different orders.
// Generations are process-wide; no connection, credential or error is retained.
func (svc *ChannelService) WebSocketRouteFailure(key ChannelModelKey, generation uint64, eligible bool, consumer WebSocketHealthConsumer) HealthGateOutcome {
	h := &svc.wsHealth
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.faults == nil {
		// Keep health entries separate from the higher-churn notification log.
		// Neither the probe interval nor the unstable window renews grace.
		h.streaks, _ = simplelru.NewLRU[ChannelModelKey, struct{}](4096, nil)
		h.faults, _ = simplelru.NewLRU[uint64, webSocketFault](16384, nil)
	}
	fault, found := h.faults.Get(generation)
	if !found {
		fault.outcome = HealthGateOutcomeFailure
		if eligible && !h.streaks.Contains(key) {
			fault.outcome = HealthGateOutcomeUnstable
		}
		h.streaks.Add(key, struct{}{})
	} else if fault.seen&consumer != 0 {
		return HealthGateOutcomeNeutral
	}
	fault.seen |= consumer
	h.faults.Add(generation, fault)
	return fault.outcome
}

// WebSocketRouteSuccess resets the sequence, not the deduplication log: a
// delayed duplicate must not count as the first fault of the next sequence.
func (svc *ChannelService) WebSocketRouteSuccess(key ChannelModelKey) {
	h := &svc.wsHealth
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streaks != nil {
		h.streaks.Remove(key)
	}
}
