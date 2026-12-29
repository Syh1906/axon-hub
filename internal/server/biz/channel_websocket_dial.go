package biz

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

type wsProtocolEvidence struct {
	ChannelWebSocketEvidence

	protocol string
}

func protocolEvidence(evidence ChannelWebSocketEvidence) wsProtocolEvidence {
	protocol := "unknown"
	if evidence.Source == "" || evidence.Stage == "" || evidence.ExpiresAt == nil {
		evidence.State = "unknown"
		return wsProtocolEvidence{ChannelWebSocketEvidence: evidence, protocol: protocol}
	}
	if evidence.Reason == "upgrade_rejected" {
		protocol = "upgrade_rejected"
		evidence.State = "unavailable"
	} else if evidence.State == "verified" && evidence.Reason == "verified" {
		protocol = "verified"
	} else if evidence.State != "handshake_only" {
		evidence.State = "unknown"
	}
	return wsProtocolEvidence{ChannelWebSocketEvidence: evidence, protocol: protocol}
}

func (v wsProtocolEvidence) publicEvidence(now time.Time) ChannelWebSocketEvidence {
	evidence := v.ChannelWebSocketEvidence
	if evidence.ExpiresAt != nil && !now.Before(*evidence.ExpiresAt) {
		evidence.State = "unknown"
	} else if v.protocol == "upgrade_rejected" {
		evidence.State = "unavailable"
	}
	return evidence
}

// The latest sample selects the route/alias; only a newer decisive sample may
// replace its protocol conclusion. Concurrent session-local failures are skips.
func (v *wsSample) applyEvidence(evidence ChannelWebSocketEvidence, at time.Time, id int) {
	latest := evidenceAtLeast(at, id, v.started, v.executionID)
	if latest {
		v.started, v.executionID = at, id
	}
	if evidence.Reason == "rate_limited" {
		v.mergeRateLimit(evidence, id, time.Now())
	}
	if !preservesWebSocketVerification(evidence.Source, evidence.Stage, evidence.Reason) {
		if evidenceAtLeast(at, id, v.decisiveAt, v.decisiveID) {
			v.wsProtocolEvidence = protocolEvidence(evidence)
			v.decisiveAt, v.decisiveID = at, id
		}
	} else if v.decisiveAt.IsZero() && latest {
		v.wsProtocolEvidence = protocolEvidence(evidence)
	}
}

func evidenceAtLeast(at time.Time, id int, previous time.Time, previousID int) bool {
	return id != 0 && id == previousID || at.After(previous) || at.Equal(previous) && id >= previousID
}

type wsDialProtection struct {
	failures             [3]time.Time
	count                int
	lastSuccess          time.Time
	lastFailure          time.Time
	until                time.Time
	level                int
	accepted             bool
	handshakes           [32]time.Duration
	countHandshake, next int
	budget               time.Duration
	legacyBudget         time.Duration
}

type wsDialToken struct {
	recovery bool
}

type webSocketDialProtectedError struct {
	retryAfter time.Duration
}

func (e *webSocketDialProtectedError) Error() string {
	return "new WebSocket connection is temporarily protected"
}

func (e *webSocketDialProtectedError) Unwrap() error             { return httpclient.ErrWebSocketDialProtected }
func (e *webSocketDialProtectedError) RetryAfter() time.Duration { return e.retryAfter }

// BeginWebSocketDial is called only when the transport is about to create a
// physical connection. adaptiveBudget describes the deadline applied to this
// dial, not the channel's potentially changed setting when it completes.
func (s *ChannelService) BeginWebSocketDial(ctx context.Context, key WebSocketScope, adaptiveBudget bool) (func(httpclient.WebSocketObservation), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache := &s.wsEvidence
	cache.mu.Lock()
	sample := cache.entries[key]
	now := time.Now()
	if now.Before(sample.dial.until) || cache.trials[key] != nil {
		cache.mu.Unlock()
		return nil, &webSocketDialProtectedError{retryAfter: max(time.Duration(0), sample.dial.until.Sub(now))}
	}
	reason, _ := sample.decision(false)
	token := &wsDialToken{recovery: sample.dial.level > 0}
	trial := token.recovery || reason == "websocket_unverified" && !sample.dial.accepted
	if trial {
		if cache.trials == nil {
			cache.trials = make(map[WebSocketScope]*wsDialToken)
		}
		cache.trials[key] = token
	}
	cache.mu.Unlock()
	release := func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.trials[key] == token {
			delete(cache.trials, key)
		}
	}
	stop := context.AfterFunc(ctx, release)
	var once sync.Once
	return func(observation httpclient.WebSocketObservation) {
		once.Do(func() {
			completed := time.Now()
			stop()
			cache.mu.Lock()
			defer cache.mu.Unlock()
			if cache.trials[key] == token {
				delete(cache.trials, key)
			}
			deadline, hasDeadline := ctx.Deadline()
			if ctx.Err() != nil || hasDeadline && !completed.Before(deadline) || observation.Stage != "handshake" || observation.Reason == "canceled" {
				return
			}
			sample := cache.entries[key]
			sample.dial.observeHandshake(adaptiveBudget, observation)
			sample.dial.complete(completed, token, observation)
			cache.put(key, sample)
		})
	}, nil
}

func (d *wsDialProtection) complete(at time.Time, token *wsDialToken, observation httpclient.WebSocketObservation) {
	if observation.Reason == "accepted" {
		if at.Before(d.lastSuccess) {
			return
		}
		d.lastSuccess, d.accepted = at, true
		remaining := 0
		for _, failure := range d.failures[:d.count] {
			if failure.After(at) {
				d.failures[remaining] = failure
				remaining++
			}
		}
		d.count = remaining
		// Reconstruct the sequence after this physical success, not after
		// delivery of its callback: older protection no longer applies.
		if remaining < len(d.failures) {
			d.until, d.level = time.Time{}, 0
		} else {
			d.level, d.until = 1, d.lastFailure.Add(10*time.Second)
		}
		if remaining == 0 {
			d.lastFailure = time.Time{}
		}
		return
	}
	// Several local handshakes can finish on the same clock tick. Break
	// ties in settlement order: a success clears prior failures, not later ones.
	if at.Before(d.lastSuccess) || !countWebSocketDialFailure(observation) {
		return
	}
	if at.After(d.lastFailure) {
		d.lastFailure = at
	}
	cutoff := d.lastFailure.Add(-30 * time.Second)
	if at.Before(cutoff) {
		return
	}
	remaining := 0
	for _, failure := range d.failures[:d.count] {
		if !failure.Before(cutoff) {
			d.failures[remaining] = failure
			remaining++
		}
	}
	if remaining == len(d.failures) {
		oldest := 0
		for i := 1; i < remaining; i++ {
			if d.failures[i].Before(d.failures[oldest]) {
				oldest = i
			}
		}
		if at.After(d.failures[oldest]) {
			d.failures[oldest] = at
		}
	} else {
		d.failures[remaining] = at
		remaining++
	}
	d.count = remaining
	if token.recovery || d.level == 0 && d.count == len(d.failures) {
		d.level = min(d.level+1, 3)
		until := d.lastFailure.Add([3]time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}[d.level-1])
		if until.After(d.until) {
			d.until = until
		}
	}
}

func (d *wsDialProtection) handshakeBudget(legacy bool) time.Duration {
	if legacy {
		if d.legacyBudget != 0 {
			return d.legacyBudget
		}
		return 3 * time.Second
	}
	if d.budget != 0 {
		return d.budget
	}
	return 8 * time.Second
}

func (d *wsDialProtection) observeHandshake(adaptiveBudget bool, observation httpclient.WebSocketObservation) {
	switch observation.Reason {
	case "accepted":
		if observation.Handshake <= 0 {
			return
		}
		d.handshakes[d.next] = observation.Handshake
		d.next = (d.next + 1) % len(d.handshakes)
		d.countHandshake = min(d.countHandshake+1, len(d.handshakes))
		sorted := d.handshakes
		slices.Sort(sorted[:d.countHandshake])
		p95 := sorted[(d.countHandshake*95+99)/100-1]
		d.budget = min(12*time.Second, max(5*time.Second, 4*p95))
		d.legacyBudget = min(5*time.Second, max(2*time.Second, 4*p95))
	case "timeout":
		if adaptiveBudget {
			d.budget = min(12*time.Second, d.handshakeBudget(false)+2*time.Second)
		}
	}
}

func countWebSocketDialFailure(observation httpclient.WebSocketObservation) bool {
	switch observation.Reason {
	case "timeout", "network_error":
		return true
	case "bad_request":
		return observation.Status == http.StatusBadRequest
	default:
		return observation.Status == http.StatusBadGateway || observation.Status == http.StatusServiceUnavailable || observation.Status == http.StatusGatewayTimeout
	}
}
