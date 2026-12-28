package biz

import (
	"context"
	"net/http"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/llm/httpclient"
)

// BillingTransactionIDHeader carries the caller-generated per-request billing
// correlation ID persisted on requests.correlation_id.
const BillingTransactionIDHeader = httpclient.BillingTransactionIDHeader

const maxBillingCorrelationIDLen = 128

// BillingReceiptUsage summarizes settled token usage for a single logical request.
type BillingReceiptUsage struct {
	PromptTokens        int64    `json:"prompt_tokens"`
	CompletionTokens    int64    `json:"completion_tokens"`
	TotalTokens         int64    `json:"total_tokens"`
	CachedTokens        int64    `json:"cached_tokens,omitempty"`
	CacheCreationTokens int64    `json:"cache_creation_tokens,omitempty"`
	ReasoningTokens     int64    `json:"reasoning_tokens,omitempty"`
	TotalCost           *float64 `json:"total_cost,omitempty"`
}

// BillingReceipt is the read-only execution and usage receipt returned for a
// caller's billing correlation ID.
type BillingReceipt struct {
	CorrelationID     string               `json:"correlation_id"`
	RequestID         int                  `json:"request_id"`
	Status            string               `json:"status"`
	Confirmed         bool                 `json:"confirmed"`
	ModelID           string               `json:"model_id"`
	Format            string               `json:"format"`
	Stream            bool                 `json:"stream"`
	ResultExecutionID *int                 `json:"result_execution_id,omitempty"`
	ClientStatusCode  *int                 `json:"client_status_code,omitempty"`
	UsageSource       string               `json:"usage_source"`
	Usage             *BillingReceiptUsage `json:"usage,omitempty"`
	UpdatedAt         time.Time            `json:"updated_at"`
}

// BillingRequestRejected identifies provider rejections shared by sequential
// failover and settlement. A timeout or malformed response cannot prove rejection.
func BillingRequestRejected(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return true
	}
	return false
}

func extractBillingTransactionID(headers http.Header) string {
	if headers == nil {
		return ""
	}
	value := strings.TrimSpace(headers.Get(BillingTransactionIDHeader))
	if value == "" || len(value) > maxBillingCorrelationIDLen {
		return ""
	}
	return value
}

// GetBillingReceiptByCorrelationID looks up the read-only billing receipt for
// a single request owned by apiKeyID. Callers must authenticate apiKeyID before
// invoking this method.
func (s *RequestService) GetBillingReceiptByCorrelationID(
	ctx context.Context,
	apiKeyID int,
	correlationID string,
) (*BillingReceipt, error) {
	correlationID = strings.TrimSpace(correlationID)
	client := s.entFromContext(ctx)
	return authz.RunAsHost(ctx, client, "billing-receipt-lookup", func(ctx context.Context) (*BillingReceipt, error) {
		req, err := client.Request.Query().
			Where(request.APIKeyIDEQ(apiKeyID), request.CorrelationIDEQ(correlationID)).
			Select(request.FieldID, request.FieldStatus, request.FieldClientStatusCode, request.FieldUpdatedAt, request.FieldModelID, request.FieldFormat, request.FieldStream, request.FieldResultExecutionID).
			Only(ctx)
		if err != nil {
			return nil, err
		}
		receipt := &BillingReceipt{
			CorrelationID: correlationID, RequestID: req.ID,
			ModelID: req.ModelID, Format: req.Format, Stream: req.Stream,
			ClientStatusCode: req.ClientStatusCode, UpdatedAt: req.UpdatedAt,
			Status: "in_progress", UsageSource: "none",
		}
		if req.Status == request.StatusPending || req.Status == request.StatusProcessing {
			return receipt, nil
		}

		// Use the same dispatch and winner rules as request history, including legacy rows.
		ex, err := client.RequestExecution.Query().
			Where(requestexecution.RequestIDEQ(req.ID), func(q *sql.Selector) {
				owner := sql.Table(request.Table).As("receipt_request")
				q.Join(owner).On(q.C(requestexecution.FieldRequestID), owner.C(request.FieldID))
				q.Where(RequestSessionAttemptMatches(q.C(requestexecution.FieldID), FinalRequestChannelAttempt(q.Dialect(), owner, requestexecution.FieldID)))
			}).
			Select(requestexecution.FieldID, requestexecution.FieldStatus, requestexecution.FieldResponseStatusCode, requestexecution.FieldFailure).
			Only(ctx)
		if ent.IsNotFound(err) {
			// A rejection before dispatch has no provider usage. Missing evidence of an
			// adopted execution is different: it must not settle another attempt's usage.
			if req.ResultExecutionID == nil && req.Status == request.StatusFailed {
				attempted, err := client.RequestExecution.Query().Where(requestexecution.RequestIDEQ(req.ID)).Exist(ctx)
				if err != nil {
					return nil, err
				}
				if !attempted {
					receipt.Confirmed, receipt.Status = true, string(req.Status)
				}
			}
			return receipt, nil
		}
		if err != nil {
			return nil, err
		}
		receipt.ResultExecutionID = &ex.ID
		if ex.Status == requestexecution.StatusPending || ex.Status == requestexecution.StatusProcessing {
			return receipt, nil
		}

		// A request can already be canceled when a detached reader or the budget
		// recovery worker is still persisting the provider's usage.
		pending, err := client.BudgetCharge.Query().Where(
			budgetcharge.ExecutionIDEQ(ex.ID),
			budgetcharge.Or(
				budgetcharge.StatusIn(budgetcharge.StatusPrepared, budgetcharge.StatusSent),
				budgetcharge.And(budgetcharge.StatusEQ(budgetcharge.StatusUnknown),
					budgetcharge.Or(budgetcharge.ReservationReleasedAtIsNil(), budgetcharge.UsageNotNil(),
						budgetcharge.ActualNotNil(), budgetcharge.AsyncTaskNotNil())),
			),
		).Exist(ctx)
		if err != nil {
			return nil, err
		}
		if pending {
			return receipt, nil
		}
		usage, err := client.UsageLog.Query().Where(usagelog.RequestIDEQ(req.ID),
			usagelog.APIKeyIDEQ(apiKeyID), usagelog.ExecutionIDEQ(ex.ID)).Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, err
		}
		if !hasNonZeroUsageLog(usage) {
			// A failure after generation started may carry the same status as a
			// first-frame rejection. Do not confirm zero usage for that attempt.
			if ex.Failure != nil && ex.Failure.MayHaveExecuted {
				return receipt, nil
			}
			rejected := ex.Status == requestexecution.StatusFailed && ex.ResponseStatusCode != nil &&
				BillingRequestRejected(*ex.ResponseStatusCode)
			if req.Status == request.StatusFailed && ex.Status == requestexecution.StatusFailed && ex.ResponseStatusCode == nil && ex.Failure != nil &&
				ex.Failure.Source == "upstream_stream" &&
				(ex.Failure.Code == "previous_response_not_found" || BillingRequestRejected(ex.Failure.WebSocketRejectionStatus)) {
				// A WS refusal is not an HTTP response. Require the owned release as
				// well, rather than confirming zero usage from an error code alone.
				rejected, err = client.BudgetCharge.Query().Where(
					budgetcharge.ExecutionIDEQ(ex.ID), budgetcharge.StatusEQ(budgetcharge.StatusReleased),
					budgetcharge.ReservationReleasedAtNotNil(),
				).Exist(ctx)
				if err != nil {
					return nil, err
				}
			}
			if req.Status != request.StatusCompleted && (ex.Status == requestexecution.StatusCanceled || rejected) {
				receipt.Confirmed, receipt.Status = true, string(req.Status)
			}
			return receipt, nil
		}
		receipt.Status, receipt.Confirmed = string(req.Status), true
		receipt.UsageSource = "partial"
		if req.Status == request.StatusCompleted {
			receipt.UsageSource = "actual"
		}
		if usage.UpdatedAt.After(receipt.UpdatedAt) {
			receipt.UpdatedAt = usage.UpdatedAt
		}
		receipt.Usage = &BillingReceiptUsage{
			PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens, TotalTokens: usage.TotalTokens,
			CachedTokens: usage.PromptCachedTokens, CacheCreationTokens: usage.PromptWriteCachedTokens,
			ReasoningTokens: usage.CompletionReasoningTokens, TotalCost: usage.TotalCost,
		}
		return receipt, nil
	})
}

func hasNonZeroUsageLog(u *ent.UsageLog) bool {
	if u == nil {
		return false
	}
	return u.PromptTokens > 0 ||
		u.CompletionTokens > 0 ||
		u.TotalTokens > 0 ||
		u.PromptCachedTokens > 0 ||
		u.PromptWriteCachedTokens > 0 ||
		u.CompletionReasoningTokens > 0
}
