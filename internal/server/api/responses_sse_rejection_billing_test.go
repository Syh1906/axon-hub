package api

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/pkg/budget"
)

func TestResponsesSSEHistoryRefusalFixedFeeBilling(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		billed         bool
		prompt, output int64
	}{
		{"named flat error", "event: error\ndata: " + `{"type":"error","code":"previous_response_not_found","message":"missing history"}`, false, 0, 0},
		{"named nested error", "event: error\ndata: " + `{"type":"error","error":{"code":"previous_response_not_found","message":"missing history"}}`, false, 0, 0},
		{"generic flat error", "event: message\ndata: " + `{"type":"error","code":"previous_response_not_found","message":"missing history"}`, false, 0, 0},
		{"generic nested error", "event: message\ndata: " + `{"type":"error","error":{"code":"previous_response_not_found","message":"missing history"}}`, false, 0, 0},
		{"failed terminal explicit server error", `data: {"type":"response.failed","status":503,"response":{"status":"failed","error":{"code":"previous_response_not_found","message":"missing history"}}}`, false, 0, 0},
		{"data only error", `data: {"type":"error","code":"previous_response_not_found","message":"missing history"}`, false, 0, 0},
		{"failed terminal", `data: {"type":"response.failed","response":{"id":"failed","model":"synthetic-model","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"missing history"}}}`, false, 0, 0},
		{"failed terminal final usage", "event: message\ndata: " + `{"type":"response.failed","response":{"id":"failed","model":"synthetic-model","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"missing history"},"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, true, 10, 2},
		{"successful invocation without tokens", `data: {"type":"response.completed","response":{"id":"completed","model":"synthetic-model","status":"completed","output":[]}}`, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				// Establish a real streaming response before the failure. This keeps
				// the test on SSE finalization rather than an HTTP error shortcut.
				fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"started","model":"synthetic-model","status":"in_progress"}}`+"\n\n")
				w.(http.Flusher).Flush()
				fmt.Fprint(w, tc.terminal+"\n\n")
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, supplier.URL)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, handlers, project, true)
			policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
			require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			status, body := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","stream":true,"input":"once"}`)
			require.Equal(t, http.StatusOK, status, string(body))
			if tc.name != "successful invocation without tokens" {
				require.Contains(t, string(body), "previous_response_not_found")
			}
			require.EqualValues(t, 1, calls.Load())
			execution := db.RequestExecution.Query().OnlyX(ctx)
			chargeStatus := budgetcharge.StatusUnknown
			if tc.billed {
				chargeStatus = budgetcharge.StatusSettled
			}
			responsesReplayAssertCharge(t, db, execution.ID, chargeStatus)
			account := db.BudgetAccount.Query().OnlyX(ctx)
			if !tc.billed {
				require.Zero(t, db.UsageLog.Query().Where(usagelog.ExecutionIDEQ(execution.ID)).CountX(ctx), "an SSE refusal without final usage must not create a flat-fee bill")
				require.Zero(t, account.State.Counters[budget.Total].Amount)
				return
			}
			usage := db.UsageLog.Query().Where(usagelog.ExecutionIDEQ(execution.ID)).OnlyX(ctx)
			require.Equal(t, tc.prompt, usage.PromptTokens)
			require.Equal(t, tc.output, usage.CompletionTokens)
			require.NotNil(t, usage.TotalCost)
			require.InDelta(t, 1.0, *usage.TotalCost, 1e-9)
			charge := db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(execution.ID)).OnlyX(ctx)
			require.EqualValues(t, 100_000_000, *charge.Actual)
			require.EqualValues(t, 100_000_000, account.State.Counters[budget.Total].Amount)
		})
	}
}
