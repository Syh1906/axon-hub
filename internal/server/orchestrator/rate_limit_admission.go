package orchestrator

import (
	"context"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

// withRateLimitAdmission enforces provider cooldowns and per-instance RPM before
// each upstream attempt. It runs after concurrency admission so queue rejections
// never consume RPM, and cooldowns received while waiting are checked before send.
func withRateLimitAdmission(outbound *PersistentOutboundTransformer, tracker *ChannelRequestTracker) pipeline.Middleware {
	if tracker == nil {
		return &noopRateLimitAdmission{}
	}

	return &rateLimitAdmissionMiddleware{
		outbound: outbound,
		tracker:  tracker,
	}
}

type rateLimitAdmissionMiddleware struct {
	pipeline.DummyMiddleware

	outbound *PersistentOutboundTransformer
	tracker  *ChannelRequestTracker
}

func (m *rateLimitAdmissionMiddleware) Name() string {
	return "rate-limit-admission"
}

func (m *rateLimitAdmissionMiddleware) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	channel := m.outbound.GetCurrentChannel()
	if channel == nil {
		return request, nil
	}
	if until, cooling := m.tracker.GetCooldownUntil(channel.ID); cooling {
		return nil, newChannelCooldownError(until)
	}

	var limit int64
	if channel.Settings != nil && channel.Settings.RateLimit != nil && channel.Settings.RateLimit.RPM != nil {
		limit = *channel.Settings.RateLimit.RPM
	}

	rateStart := time.Now()
	allowed := m.tracker.TryAcquireRequest(channel.ID, limit)
	if m.outbound != nil && m.outbound.state != nil {
		m.outbound.state.PhaseTiming.addRateLimitCheck(time.Since(rateStart))
	}
	if !allowed {
		log.Debug(ctx, "channel local RPM admission rejected",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Int64("rpm_limit", limit),
		)

		return nil, newLocalRPMExhaustedError(channel, limit)
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "channel local RPM admission acquired",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Int64("rpm_limit", limit),
		)
	}

	return request, nil
}

type noopRateLimitAdmission struct {
	pipeline.DummyMiddleware
}

func (m *noopRateLimitAdmission) Name() string {
	return "rate-limit-admission-noop"
}
