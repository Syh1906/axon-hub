package objects

import (
	"sync/atomic"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

// RequestStreamTiming keeps the selected upstream attempt and downstream delivery
// on their respective clocks. A nil object identifies a legacy request.
type RequestStreamTiming struct {
	SingleAnswerBatch     bool     `json:"single_answer_batch,omitempty"`
	AnswerTokensPerSecond *float64 `json:"answer_tokens_per_second,omitempty"`
	FirstEvent            string   `json:"first_event,omitempty"`
	FirstEventMs          *int64   `json:"first_event_ms,omitempty"`
	DurationMs            *int64   `json:"duration_ms,omitempty"`
	ContentEvent          string   `json:"content_event,omitempty"`
	ContentWriteMs        *int64   `json:"content_write_ms,omitempty"`
	AfterContentMs        *int64   `json:"after_content_ms,omitempty"`
	AnswerWriteMs         *int64   `json:"answer_write_ms,omitempty"`
	Attempts              int      `json:"attempts"`
}

type ChannelWebSocketEvidence struct {
	State      string     `json:"state"`
	Stage      string     `json:"stage,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Source     string     `json:"source,omitempty"`
	Model      string     `json:"model"`
	Endpoint   string     `json:"endpoint,omitempty"`
	Credential string     `json:"credential,omitempty"`
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	StatusCode int        `json:"status_code,omitempty"`
}

// ResponsesTransfer measures application payloads, not TLS or WebSocket overhead.
// A nil count means this phase was not observed, not a zero-byte request.
type ResponsesTransfer struct {
	ClientMode      string `json:"client_mode,omitempty"`
	UpstreamMode    string `json:"upstream_mode,omitempty"`
	History         string `json:"history,omitempty"`
	ClientBytes     *int   `json:"client_bytes,omitempty"`
	RestoredBytes   *int   `json:"restored_bytes,omitempty"`
	UpstreamBytes   *int   `json:"upstream_bytes,omitempty"`
	CompressedBytes *int   `json:"compressed_bytes,omitempty"`
}

// ResponsesCacheEvidence is internal dispatch metadata. Only compare tags
// within a Scope: the diagnostic key rotates when the process starts.
type ResponsesCacheEvidence struct {
	Scope          string `json:"scope"`
	InboundKey     string `json:"in,omitempty"`
	OutboundKey    string `json:"out,omitempty"`
	Tools          string `json:"tools,omitempty"`
	Handshake      string `json:"handshake,omitempty"`
	Connection     string `json:"connection,omitempty"`
	Reason         string `json:"reason,omitempty"`
	PoolMiss       string `json:"pool_miss,omitempty"`
	MismatchAt     string `json:"mismatch_at,omitempty"`
	MismatchDetail string `json:"mismatch_detail,omitempty"`
	MismatchIndex  *int   `json:"mismatch_index,omitempty"`
}

// RequestExecutionSelection is an immutable, credential-free snapshot of the
// selected attempt. A later key remark/channel rename cannot rewrite history.
type RequestExecutionSelection struct {
	GeminiHistoryState      string                    `json:"gemini_history_state,omitempty"`
	ReplyRules              []string                  `json:"reply_rules,omitempty"`
	UseActualModelPrice     bool                      `json:"use_actual_model_price,omitempty"`
	ClientTransport         string                    `json:"client_transport,omitempty"`
	UpstreamTransport       string                    `json:"upstream_transport,omitempty"`
	TransportFallbackReason string                    `json:"transport_fallback_reason,omitempty"`
	Transfer                *ResponsesTransfer        `json:"transfer,omitempty"`
	Cache                   *ResponsesCacheEvidence   `json:"cache,omitempty"`
	ChannelName             string                    `json:"channel_name"`
	Provider                string                    `json:"provider"`
	KeyHint                 string                    `json:"key_hint,omitempty"`
	KeyRemark               string                    `json:"key_remark,omitempty"`
	SessionState            string                    `json:"session_state"`
	Strategy                string                    `json:"strategy"`
	Priority                int                       `json:"priority"`
	Candidates              []RequestRoutingCandidate `json:"candidates"`

	// KeyRef identifies the upstream credential without retaining its value.
	// It is internal routing metadata and is not exposed by GraphQL.
	KeyRef               string                    `json:"key_ref,omitempty"`
	UpstreamRef          string                    `json:"upstream_ref,omitempty"`
	WebSocketProfile     string                    `json:"ws_profile,omitempty"`
	WebSocketEndpoint    string                    `json:"ws_endpoint,omitempty"`
	WebSocketIdentity    string                    `json:"ws_identity,omitempty"`
	WebSocketProbe       bool                      `json:"ws_probe,omitempty"`
	WebSocketEvidence    *ChannelWebSocketEvidence `json:"ws_evidence,omitempty"`
	webSocketObservation *atomic.Pointer[ChannelWebSocketEvidence]
	webSocketFailure     *atomic.Pointer[httpclient.WebSocketFailure]
	historyObservation   *atomic.Pointer[string]
	pendingUpload        func(*RequestExecutionSelection) bool
	selectionDirty       bool

	// An empty dispatch value denotes a legacy row without dispatch tracking.
	Dispatch string `json:"dispatch,omitempty"`
	// A dispatch can start even if the upstream write fails or a local executor answers.
	OutboundTierSent *bool `json:"outbound_tier_sent,omitempty"`
}

// ObserveWebSocket records evidence across selection and dispatch updates. Copies of the
// selection share only this execution's last immutable observation.
func (s *RequestExecutionSelection) ObserveWebSocket() func(*ChannelWebSocketEvidence) {
	s.webSocketObservation = new(atomic.Pointer[ChannelWebSocketEvidence])
	return s.webSocketObservation.Store
}

func (s *RequestExecutionSelection) ObserveWebSocketFailure() func(*httpclient.WebSocketFailure) {
	s.webSocketFailure = new(atomic.Pointer[httpclient.WebSocketFailure])
	return s.webSocketFailure.Store
}

func (s *RequestExecutionSelection) WebSocketFailure() *httpclient.WebSocketFailure {
	if s == nil || s.webSocketFailure == nil {
		return nil
	}
	return s.webSocketFailure.Load()
}

// ObserveResponsesHistory binds the cache commit to this execution, not to
// the lane, which may already be handling the next turn at stream close.
func (s *RequestExecutionSelection) ObserveResponsesHistory() func(string) {
	slot := new(atomic.Pointer[string])
	s.historyObservation = slot
	return func(reason string) { slot.Store(&reason) }
}

// DeferUpload rechecks only attempts whose headers preceded the end of the POST.
func (s *RequestExecutionSelection) DeferUpload(observe func(*RequestExecutionSelection) bool) {
	s.pendingUpload = observe
}

// MarkSelectionDirty folds unsaved dispatch evidence into the terminal update.
func (s *RequestExecutionSelection) MarkSelectionDirty() {
	s.selectionDirty = true
}

func (s *RequestExecutionSelection) FinalExecutionSelection() *RequestExecutionSelection {
	if s == nil {
		return nil
	}
	var evidence *ChannelWebSocketEvidence
	if s.webSocketObservation != nil {
		evidence = s.webSocketObservation.Load()
	}
	var history *string
	if s.historyObservation != nil && s.Transfer.History == "" {
		history = s.historyObservation.Load()
	}
	dirty := s.selectionDirty || s.Transfer != nil && s.Dispatch == RequestExecutionDispatchPending
	if evidence == nil && history == nil && s.pendingUpload == nil {
		if dirty {
			return s
		}
		return nil
	}
	copy := *s
	if s.pendingUpload != nil && !s.pendingUpload(&copy) && !dirty && evidence == nil && history == nil {
		return nil
	}
	if evidence != nil {
		copy.WebSocketEvidence = evidence
	}
	if history != nil && copy.Transfer.History == "" {
		transfer := *copy.Transfer
		transfer.History = *history
		copy.Transfer = &transfer
	}
	return &copy
}

const (
	RequestExecutionDispatchPending = "pending"
	RequestExecutionDispatchStarted = "started"
)

type RequestRoutingCandidate struct {
	ChannelID    int      `json:"channel_id"`
	ChannelName  string   `json:"channel_name"`
	Provider     string   `json:"provider"`
	Priority     int      `json:"priority"`
	Models       []string `json:"models"`
	SessionReuse bool     `json:"session_reuse"`
}

// RequestExecutionFailure distinguishes a real upstream HTTP response from a
// gateway/transport error. Body is sanitized before it reaches persistence.
type RequestExecutionFailure struct {
	WebSocket       *httpclient.WebSocketFailure `json:"websocket,omitempty"`
	MayHaveExecuted bool                         `json:"may_have_executed,omitempty"`
	ConfirmedUnsent bool                         `json:"confirmed_unsent,omitempty"`
	Source          string                       `json:"source"`
	Code            string                       `json:"code,omitempty"`
	Type            string                       `json:"type,omitempty"`
	Body            string                       `json:"body,omitempty"`
	BodyTruncated   bool                         `json:"body_truncated,omitempty"`
	// This is a validated WS refusal, not an HTTP response status. Error bodies
	// may be omitted by storage policy and cannot carry billing evidence.
	WebSocketRejectionStatus int `json:"websocket_rejection_status,omitempty"`
}

// RequestFailure also covers admission failures that have no upstream attempt.
type RequestFailure struct {
	Stage   string `json:"stage"`
	Code    string `json:"code,omitempty"`
	Type    string `json:"type,omitempty"`
	Message string `json:"message"`
}
