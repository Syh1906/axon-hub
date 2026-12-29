package api

import (
	"encoding/json"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

func responsesWarmupBytes(payload map[string]json.RawMessage) int {
	total := 0
	for key, value := range payload {
		total += len(key) + len(value)
	}
	return total
}

func (s *responsesWebSocketSession) releaseWarmup() {
	if s.budget != nil {
		s.budget.Replace(s.warmupBytes, 0)
	}
	s.warmupLease.Release()
	s.warmupLease = nil
	s.warmupBytes = 0
	s.setWarmupID("")
	s.warmupPayload = nil
	s.warmupAt = time.Time{}
}

func (s *responsesWebSocketSession) releaseConsumedWarmup() {
	if s.consumingWarmup {
		s.releaseWarmup()
		s.consumingWarmup = false
	}
}

func responsesWebSocketRetentionLimitError() *httpclient.Error {
	return responsesWebSocketRequestError("The connection or instance has reached its retained context limit.", "input", "websocket_context_limit_reached")
}
