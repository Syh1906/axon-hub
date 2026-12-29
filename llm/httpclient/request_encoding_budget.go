package httpclient

import (
	"context"
	"errors"
	"time"
)

var ErrHTTPUploadBudget = errors.New("insufficient time for HTTP upload")

// HTTPUploadBudgetTiming reports only the final dispatch size and local evidence.
// An unbounded request skips estimation but still seeds future measurements.
type HTTPUploadBudgetTiming struct {
	Outcome     string `json:"outcome"`
	BodyBytes   int    `json:"body_bytes"`
	RemainingUs int64  `json:"remaining_us,omitempty"`
	PredictedUs int64  `json:"predicted_us,omitempty"`
	PreferZstd  bool   `json:"prefer_zstd,omitempty"`
}

// PrepareHTTPUpload runs after protocol adaptation, before opening a stream or
// sending a POST. The original request remains available for attempt accounting.
func (r *Request) PrepareHTTPUpload(ctx context.Context, estimate func(*Request) UploadEstimate) (*Request, bool) {
	if len(r.Body) < minZstdRequestBytes {
		return r, true
	}
	dispatch := *r
	dispatch.MeasurePlainUpload = true
	limit := r.StartDeadline
	if deadline, ok := ctx.Deadline(); ok && (limit.IsZero() || deadline.Before(limit)) {
		limit = deadline
	}
	timing := HTTPUploadBudgetTiming{Outcome: "unbounded", BodyBytes: len(r.Body)}
	allowed := true
	if !limit.IsZero() {
		dispatch.ResponsesWebSocket = nil
		evidence := estimate(&dispatch)
		dispatch.ResponsesWebSocket = r.ResponsesWebSocket
		predicted := evidence.DurationNS
		remaining := time.Until(limit)
		timing.PreferZstd = evidence.PreferZstd
		timing.RemainingUs = remaining.Microseconds()
		timing.PredictedUs = time.Duration(predicted).Microseconds()
		switch {
		case predicted == 0:
			timing.Outcome = "unmeasured"
		case predicted >= float64(remaining):
			allowed = false
			timing.Outcome = "rejected"
		default:
			timing.Outcome = "admitted"
		}
	}
	if trace := r.TransportTrace; trace != nil {
		trace.mu.Lock()
		trace.uploadBudget = &timing
		trace.mu.Unlock()
	}
	return &dispatch, allowed
}
