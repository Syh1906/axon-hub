package shared

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

var ErrResponsesContinuationUnavailable = errors.New("Responses continuation unavailable")

// ErrUpstreamContinuationRejected is reserved for a WS delta explicitly
// refused before generation. Other errors with the same public 400 code
// do not carry this identity.
var ErrUpstreamContinuationRejected = errors.New("upstream Responses continuation rejected")

func IsResponsesRecoveryError(err error) bool {
	if errors.Is(err, ErrUpstreamContinuationRejected) {
		return true
	}
	var response *llm.ResponseError
	var wire *httpclient.Error
	if errors.As(err, &response) {
		wire = response.RawUpstream
		if wire == nil && !errors.As(response.Cause, &wire) {
			return (response.StatusCode == 0 || response.StatusCode == http.StatusBadRequest) && response.Detail.Code == "previous_response_not_found"
		}
	} else if !errors.As(err, &wire) {
		return errors.Is(err, ErrResponsesContinuationUnavailable)
	}
	if wire.StatusCode != 0 && wire.StatusCode != http.StatusBadRequest {
		return false
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(wire.Body, &body) == nil && body.Error.Code == "previous_response_not_found"
}

func ResponsesRecoveryError() error {
	return responsesRecoveryError(http.StatusBadRequest)
}

// RejectedContinuation is only for a proven first-frame delta refusal.
// Use a safe public message even when no complete history is available.
func RejectedContinuation(status int) error {
	if status == 0 {
		status = http.StatusBadRequest
	}
	return errors.Join(ErrUpstreamContinuationRejected, responsesRecoveryError(status))
}

func responsesRecoveryError(status int) error {
	return errors.Join(ErrResponsesContinuationUnavailable, &httpclient.Error{
		StatusCode: status,
		Status:     http.StatusText(status),
		Body:       []byte(`{"error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"Continuation context is unavailable; resend the full input without previous_response_id."}}`),
	})
}

type ResponsesOrigin struct {
	ChannelID  int
	Endpoint   string
	Format     string
	Model      string
	Auth       string
	Generation uint64
}

func (o ResponsesOrigin) SameEndpoint(other ResponsesOrigin) bool {
	o.Generation, other.Generation = 0, 0
	return o == other
}

type ResponsesAttempt struct {
	// Negotiated per socket, not part of the upstream identity.
	PeerMessageLimit atomic.Int64
	// Set before dispatch. A non-nil empty seed pins an intentionally absent
	// affinity header just as a non-empty digest pins an existing one.
	AffinitySeed    *string
	historyConflict bool
	mu              sync.Mutex
	origin          ResponsesOrigin
}

func (a *ResponsesAttempt) Origin() ResponsesOrigin {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.origin
}

func (a *ResponsesAttempt) SetOrigin(origin ResponsesOrigin) {
	a.mu.Lock()
	a.origin = origin
	a.mu.Unlock()
}

// MarkHistoryConflict prevents a deliverable terminal from certifying
// contradictory output as a reusable continuation.
func (a *ResponsesAttempt) MarkHistoryConflict() {
	a.mu.Lock()
	a.historyConflict = true
	a.mu.Unlock()
}

func (a *ResponsesAttempt) HistoryConflict() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.historyConflict
}

type responsesAttemptKey struct{}
type responsesLaneKey struct{}

func WithResponsesAttempt(ctx context.Context, attempt *ResponsesAttempt) context.Context {
	return context.WithValue(ctx, responsesAttemptKey{}, attempt)
}

func GetResponsesAttempt(ctx context.Context) *ResponsesAttempt {
	attempt, _ := ctx.Value(responsesAttemptKey{}).(*ResponsesAttempt)
	return attempt
}

func WithResponsesLane(ctx context.Context, lane *ResponsesLane) context.Context {
	return WithSessionID(context.WithValue(ctx, responsesLaneKey{}, lane), lane.ID())
}

func GetResponsesLane(ctx context.Context) *ResponsesLane {
	lane, _ := ctx.Value(responsesLaneKey{}).(*ResponsesLane)
	return lane
}
