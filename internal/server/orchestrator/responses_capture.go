package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type responsesCompletion struct {
	restoredBytes  int
	observeHistory func(string)
	trace          *httpclient.TransportTrace
	output         responses.HistoryOutput
	mu             sync.Mutex
	body           []byte
	bytes          int
	overflow       bool
	reason         string
	sharedOutput   []json.RawMessage
	wsCommitted    bool
	budget         *shared.ResponsesBudget
	retained       int
	metadataOnly   bool
	pendingVideo   bool
}

func (s *responsesCompletion) observe(event *httpclient.StreamEvent) {
	if event == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bytes += len(event.Data)
	if !s.overflow && s.bytes > responsesSessionMaxResponse {
		s.overflow = true
		if !s.metadataOnly {
			s.reason = "capacity"
		}
		s.output = responses.HistoryOutput{}
	}
	kind := gjson.GetBytes(event.Data, "type").String()
	if kind == "" {
		kind = event.Type
	}
	if kind == "response.output_item.done" || kind == "response.completed" || kind == "response.done" {
		s.pendingVideo = s.pendingVideo || responses.PendingClientVideo(event.Data)
	}
	if !s.overflow && !s.metadataOnly {
		s.output.Observe(kind, event.Data, func(size int) bool {
			if s.budget != nil {
				if !s.budget.Replace(s.retained, s.retained+size) {
					s.reason = "capacity"
					s.overflow = true
					return false
				}
				s.retained += size
			}
			return true
		})
		if s.overflow {
			s.output = responses.HistoryOutput{}
		}
	}
	if kind == "response.completed" || kind == "response.done" {
		body := responsesRawField(event.Data, "response")
		if id, status := completedResponsesID(body); id != "" {
			var completed []byte
			if !s.overflow && !s.metadataOnly {
				var ok bool
				completed, ok = completeResponsesHistory(&s.output, body, status)
				if !ok {
					s.metadataOnly = true
				}
			}
			s.output = responses.HistoryOutput{}
			if !s.overflow && !s.metadataOnly && s.budget != nil {
				if s.budget.Replace(s.retained, len(completed)) {
					s.retained = len(completed)
				} else {
					s.overflow = true
					s.reason = "capacity"
				}
			}
			if s.overflow || s.metadataOnly {
				s.body, _ = json.Marshal(struct {
					ID     string `json:"id"`
					Status string `json:"status"`
				}{id, "completed"})
			} else if &completed[0] == &body[0] {
				// Downstream hooks may rewrite the event before acceptance.
				s.body = bytes.Clone(completed)
			} else {
				s.body = completed
			}
		}
	}
}

// A response.completed or response.done event supplies the success evidence
// when a compatible relay omits status. A bare response still needs its status.
func completedResponsesID(body []byte) (string, string) {
	status := gjson.GetBytes(body, "status")
	if status.Type != gjson.Null && status.String() != "completed" {
		return "", ""
	}
	return gjson.GetBytes(body, "id").Str, status.Str
}

func completeResponsesHistory(output *responses.HistoryOutput, body []byte, status string) ([]byte, bool) {
	completed, ok := output.Complete(body)
	if !ok || status == "completed" {
		return completed, ok
	}
	// Persist explicit success without changing the relayed event.
	completed, err := sjson.SetBytes(completed, "status", "completed")
	return completed, err == nil
}

type responsesProviderStream struct {
	streams.Stream[*httpclient.StreamEvent]

	completion *responsesCompletion
	current    *httpclient.StreamEvent
}

func (s *responsesProviderStream) Next() bool {
	if !s.Stream.Next() {
		s.current = nil
		return false
	}
	s.current = s.Stream.Current()
	s.completion.observe(s.current)
	return true
}

func (s *responsesProviderStream) Current() *httpclient.StreamEvent { return s.current }

func captureResponsesProvider(p *PersistentOutboundTransformer) pipeline.Middleware {
	return &responsesProviderCapture{state: p.state}
}

type responsesProviderCapture struct {
	pipeline.DummyMiddleware

	state *PersistenceState
}

func (m *responsesProviderCapture) Name() string { return "responses_provider_completion" }

func (m *responsesProviderCapture) OnOutboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	if c := m.state.ResponsesContinuation; c != nil {
		c.capture.mu.Lock()
		if attempt := shared.GetResponsesAttempt(ctx); attempt != nil && attempt.HistoryConflict() {
			c.capture.metadataOnly = true
		}
		c.capture.body = response.Body
		c.capture.overflow = len(response.Body) > responsesSessionMaxResponse
		if c.capture.budget != nil && !c.capture.metadataOnly {
			if !c.capture.overflow && c.capture.budget.Replace(0, len(response.Body)) {
				c.capture.retained = len(response.Body)
			} else {
				c.capture.overflow = true
				c.capture.reason = "capacity"
			}
		}
		c.capture.mu.Unlock()
	}
	return response, nil
}

func (m *responsesProviderCapture) OnOutboundRawStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	if c := m.state.ResponsesContinuation; c != nil {
		return httpclient.WithResponseHeaders(&responsesProviderStream{Stream: stream, completion: c.capture}, httpclient.GetResponseHeaders(stream)), nil
	}
	return stream, nil
}

// The lane uses the provider's identity; the independent HTTP history can
// still use a delivered response when no provider snapshot was available.
func (c *responsesContinuation) accept(ctx context.Context) bool {
	c.capture.mu.Lock()
	defer c.capture.mu.Unlock()
	if shared.IsResponsesWebSocket(ctx) {
		if c.capture.wsCommitted {
			return false
		}
		c.capture.wsCommitted = true
	}
	body := c.capture.body
	if gjson.GetBytes(body, "status").String() == "completed" {
		c.remember(ctx, body)
	}
	return true
}

// remember is called with capture.mu held and only with a completed response or
// the API's intentional interruption containing exclusively completed items.
func (c *responsesContinuation) remember(ctx context.Context, body []byte) {
	if len(body) == 0 || !json.Valid(body) {
		return
	}
	id := gjson.GetBytes(body, "id").String()
	if id == "" {
		return
	}
	origin := shared.ResponsesOrigin{}
	attempt := shared.GetResponsesAttempt(ctx)
	if attempt != nil {
		origin = attempt.Origin()
	}
	if lane := shared.GetResponsesLane(ctx); lane != nil {
		c.lane = lane
		record := shared.ResponsesRecord{ID: id, Origin: origin, PendingVideo: c.capture.pendingVideo || responses.PendingClientVideo(body)}
		if origin.Generation != 0 {
			record.PeerMessageLimit = attempt.PeerMessageLimit.Load()
		}
		if c.retain && !c.capture.overflow && !c.capture.metadataOnly {
			retained := c.capture.retained == 0 || c.capture.retained == len(body)
			if c.capture.retained == len(body) {
				c.retentionBytes += c.capture.retained
				c.capture.retained = 0
			}
			var response struct {
				Output []json.RawMessage `json:"output"`
			}
			if retained && json.Unmarshal(body, &response) == nil && responses.ValidHistoryTools(response.Output) {
				if c.replaceInputAtCommit {
					c.input = responseSessionInputItems(responsesRawField(c.effective, "input"))
				}
				record.Snapshot = shared.NewResponsesSnapshot(c.parent, c.input, response.Output)
				c.capture.sharedOutput = response.Output
			}
		}
		if record.Snapshot != nil && origin.Generation != 0 && c.owner != nil && c.previous == c.owner.ID && c.owner.Origin.SameEndpoint(origin) {
			// Only the accepted WS terminal advances the schedule. A native
			// success, independent input or new identity starts at zero.
			switch {
			case c.recoveryOrigin != nil:
				record.RecoveredRefusals = min(c.owner.RecoveredRefusals+1, 4)
				if record.RecoveredRefusals >= 2 {
					// Skip 4, 8, then at most 16 real turns between probes.
					record.FullTurnsLeft = 1 << record.RecoveredRefusals
				}
			case c.complete:
				// A locally restored turn after a socket loss is not evidence
				// of delta success, even when the probe was already due.
				record.RecoveredRefusals = c.owner.RecoveredRefusals
				if c.owner.FullTurnsLeft > 0 {
					record.FullTurnsLeft = c.owner.FullTurnsLeft - 1
				}
			}
		}
		reserved := c.retentionBytes + c.capture.retained
		c.retentionBytes, c.capture.retained = 0, 0
		reason := lane.RememberReserved(record, reserved, c.capture.reason)
		// Transfer.History already describes how this turn was sent. A
		// separate observation explains whether the next one can recover.
		if c.adaptiveFull || c.recoveryOrigin != nil || c.owner != nil && c.owner.RecoveredRefusals > 0 {
			var fullTurnsLeft int
			if reason == "stored" {
				fullTurnsLeft = int(record.FullTurnsLeft)
			}
			nextDeltaSucceeded := !c.interrupted && c.owner != nil && c.owner.RecoveredRefusals > 0 && c.recoveryOrigin == nil && !c.complete
			fields := []log.Field{
				log.Int("channel_id", origin.ChannelID),
				log.String("history", reason),
				log.Bool("recovered", c.recoveryOrigin != nil),
				log.Bool("adaptive_full", c.adaptiveFull),
				log.Bool("interrupted", c.interrupted),
				log.Int("recovered_refusals", int(record.RecoveredRefusals)),
				log.Int("full_turns_left", fullTurnsLeft),
				log.Int("restored_bytes", c.capture.restoredBytes),
				log.Bool("next_delta_succeeded", nextDeltaSucceeded),
			}
			if c.capture.trace != nil {
				if ws := c.capture.trace.Snapshot().WebSocket; ws != nil {
					fields = append(fields,
						log.String("ws_connection", ws.Connection),
						log.String("ws_connection_id", ws.ConnectionID),
						log.Uint64("ws_generation", ws.Generation),
						log.Int64("ws_idle_ms", ws.IdleMs),
						log.Int64("ws_age_ms", ws.AgeMs),
					)
				}
			}
			if c.refusedIdleMs != nil {
				fields = append(fields, log.Int64("refused_idle_ms", *c.refusedIdleMs))
			}
			if c.refusedAgeMs != nil {
				fields = append(fields, log.Int64("refused_age_ms", *c.refusedAgeMs))
			}
			if c.refusedConnection != "" {
				fields = append(fields, log.String("refused_connection", c.refusedConnection))
			}
			if c.refusedConnectionID != "" {
				fields = append(fields, log.String("refused_connection_id", c.refusedConnectionID))
			}
			if c.refusedGeneration != 0 {
				fields = append(fields, log.Uint64("refused_generation", c.refusedGeneration))
			}
			log.Info(ctx, "Responses WS continuation committed", fields...)
		}
		if observe := c.capture.observeHistory; observe != nil && reason != "" {
			observe(reason)
		}
	} else if c.store != nil && !shared.IsResponsesWebSocket(ctx) {
		requestBody := c.effective
		if c.complete {
			requestBody = c.snapshotBody
		}
		if c.capture.overflow || c.capture.metadataOnly {
			requestBody = []byte(`{"previous_response_id":"unavailable"}`)
		}
		if c.holdHTTPHistory && !c.capture.overflow && !c.capture.metadataOnly {
			c.pendingHTTPHistory = &responsesHTTPHistory{input: requestBody, output: body}
		} else {
			c.store.recordCompletion(ctx, requestBody, body, c.capture.pendingVideo, nil)
		}
		if c.capture.budget != nil {
			c.capture.budget.Replace(c.capture.retained, 0)
			c.capture.retained = 0
		}
	}
	c.capture.body = nil
	c.capture.output = responses.HistoryOutput{}
}

func (c *responsesContinuation) acceptInterrupted(ctx context.Context, body []byte) bool {
	c.capture.mu.Lock()
	defer c.capture.mu.Unlock()
	if c.capture.wsCommitted || gjson.GetBytes(body, "incomplete_details.reason").String() != "interrupted" {
		return false
	}
	c.capture.wsCommitted = true
	c.interrupted = true
	// The synthetic response is built from completed downstream items, not from
	// an unfinished provider terminal. Do not reuse its closed upstream ID.
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		origin := attempt.Origin()
		origin.Generation = 0
		attempt.SetOrigin(origin)
	}
	// The delivery boundary saves the interrupted turn under a detached
	// context. Without a lane there is no second history owner to update.
	if shared.GetResponsesLane(ctx) == nil {
		return true
	}
	if c.capture.budget != nil {
		c.capture.budget.Replace(c.capture.retained, 0)
		c.capture.retained = 0
	}
	c.capture.overflow = len(body) > responsesSessionMaxResponse
	c.capture.pendingVideo = false
	c.capture.metadataOnly = !c.retain
	if c.retain {
		// Only the completed downstream items count against the interrupted
		// turn, even when discarded provider deltas exceeded the budget.
		c.capture.reason = ""
		if c.capture.overflow {
			c.capture.reason = "capacity"
		}
	}
	c.remember(ctx, body)
	return true
}

func (c *responsesContinuation) releaseCapture() {
	c.capture.mu.Lock()
	defer c.capture.mu.Unlock()
	if c.capture.budget != nil {
		c.capture.budget.Replace(c.capture.retained, 0)
	}
	c.capture.retained = 0
	c.capture.body = nil
	c.capture.output = responses.HistoryOutput{}
}

// HTTP ingress keeps the provider result even if final reply rules replace
// its terminal. WebSocket ingress instead commits through responsesSessionStream.
type responsesAcceptedStream struct {
	streams.Stream[*httpclient.StreamEvent]

	ctx          context.Context
	continuation *responsesContinuation
	current      *httpclient.StreamEvent
}

func (s *responsesAcceptedStream) Next() bool {
	if !s.Stream.Next() {
		s.current = nil
		return false
	}
	s.current = s.Stream.Current()
	if classifyStreamTerminalEvent(s.current) == streamTerminalCompleted {
		s.continuation.accept(s.ctx)
	}
	return true
}

func (s *responsesAcceptedStream) Current() *httpclient.StreamEvent { return s.current }

func (s *responsesAcceptedStream) Close() error {
	defer s.continuation.releaseRetention()
	defer s.continuation.releaseCapture()
	defer s.continuation.flushHTTPHistory(s.ctx)
	return s.Stream.Close()
}
