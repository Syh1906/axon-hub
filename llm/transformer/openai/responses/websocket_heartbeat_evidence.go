package responses

import (
	"sync"
	"time"
)

// A channel edit can replace the executor between observation and enforcement.
// The key deliberately omits model, session, and connection generation.
var heartbeatScopes webSocketHeartbeatScopes

type webSocketHeartbeatScopes struct {
	mu      sync.Mutex
	entries map[string]*heartbeatEvidence
	sweepAt time.Time
}

type heartbeatEvidence struct {
	matched, business, backoffUntil time.Time
	misses                          [5]time.Time
	lastGeneration                  uint64
	otherGenerationAt               time.Time
}

const heartbeatWindow = 10 * time.Minute

// Caller holds s.mu. Expire inactive credential identities without a background worker.
func (s *webSocketHeartbeatScopes) entry(scope string, now time.Time) *heartbeatEvidence {
	if !now.Before(s.sweepAt) {
		for key, v := range s.entries {
			if now.Sub(v.matched) >= 24*time.Hour && now.Sub(v.business) >= heartbeatWindow && now.Sub(v.misses[0]) >= heartbeatWindow && !now.Before(v.backoffUntil) {
				delete(s.entries, key)
			}
		}
		s.sweepAt = now.Add(heartbeatWindow)
	}
	v := s.entries[scope]
	if v == nil {
		if s.entries == nil {
			s.entries = make(map[string]*heartbeatEvidence)
		}
		v = new(heartbeatEvidence)
		s.entries[scope] = v
	}
	return v
}

func (s *webSocketHeartbeatScopes) match(scope string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.entry(scope, at)
	*v = heartbeatEvidence{matched: at, business: v.business}
}

func (s *webSocketHeartbeatScopes) businessFrame(scope string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.entry(scope, at)
	v.business = at
	v.checkBackoff(at)
}

// Retain the newest five misses and the newest miss from any *other* socket.
// Five consecutive misses on B must not erase a still-recent miss on A.
func (s *webSocketHeartbeatScopes) miss(scope string, generation uint64, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.entry(scope, now)
	if v.lastGeneration != generation {
		v.otherGenerationAt = v.misses[0]
		v.lastGeneration = generation
	}
	copy(v.misses[1:], v.misses[:len(v.misses)-1])
	v.misses[0] = now
	v.checkBackoff(now)
	return now.Sub(v.matched) < 24*time.Hour && !now.Before(v.backoffUntil)
}

func (v *heartbeatEvidence) checkBackoff(now time.Time) {
	if !now.Before(v.backoffUntil) && now.Sub(v.misses[len(v.misses)-1]) < heartbeatWindow && now.Sub(v.otherGenerationAt) < heartbeatWindow && now.Sub(v.business) < heartbeatWindow {
		v.backoffUntil = now.Add(30 * time.Minute)
	}
}
