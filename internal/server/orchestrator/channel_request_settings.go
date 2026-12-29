package orchestrator

import (
	"time"

	"github.com/looplj/axonhub/internal/server/biz"
)

func channelResponseTimeouts(policy *biz.RetryPolicy, channel *biz.Channel) (time.Duration, time.Duration) {
	firstEvent := time.Duration(policy.StreamFirstEventTimeoutSeconds) * time.Second
	var nonStream time.Duration
	// Non-stream limits historically depend on global retry activation.
	if policy.Enabled {
		nonStream = time.Duration(policy.NonStreamResponseTimeoutSeconds) * time.Second
	}
	if channel != nil && channel.Settings != nil {
		if value := channel.Settings.StreamFirstEventTimeoutSeconds; value != nil {
			firstEvent = time.Duration(*value) * time.Second
		}
		if value := channel.Settings.NonStreamResponseTimeoutSeconds; value != nil {
			nonStream = time.Duration(*value) * time.Second
		}
	}
	return firstEvent, nonStream
}
