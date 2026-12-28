package biz

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func setupBillingReceiptTestService(t *testing.T) (context.Context, *ent.Client, *RequestService) {
	t.Helper()
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	sysSvc := NewSystemService(SystemServiceParams{
		CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
		Ent:         client,
	})
	dsSvc := NewDataStorageService(DataStorageServiceParams{
		SystemService: sysSvc,
		CacheConfig:   xcache.Config{Mode: xcache.ModeMemory},
		Client:        client,
	})
	payloadSvc := NewRequestPayloadService(RequestPayloadConfig{Directory: t.TempDir()})
	reqSvc := NewRequestService(client, xcache.Config{Mode: xcache.ModeMemory}, sysSvc, nil, dsSvc, nil, payloadSvc)
	return ctx, client, reqSvc
}

func TestRequestService_CorrelationIDUniquenessAndReceiptLookup(t *testing.T) {
	ctx, client, reqSvc := setupBillingReceiptTestService(t)

	project := client.Project.Create().SetName("receipt-proj").SetDescription("test").SaveX(ctx)
	keyA := client.APIKey.Create().SetProjectID(project.ID).SetName("key-a").SetKey("ah-key-a").SaveX(ctx)
	keyB := client.APIKey.Create().SetProjectID(project.ID).SetName("key-b").SetKey("ah-key-b").SaveX(ctx)

	ctxA := contexts.WithAPIKey(contexts.WithProjectID(ctx, project.ID), keyA)
	ctxB := contexts.WithAPIKey(contexts.WithProjectID(ctx, project.ID), keyB)

	// Create request with X-Billing-Transaction-Id under keyA.
	reqA, err := reqSvc.CreateRequest(ctxA, &llm.Request{Model: "pilot-model"}, &httpclient.Request{
		Method:  http.MethodPost,
		Headers: http.Header{BillingTransactionIDHeader: {"tx-001"}},
		Body:    []byte(`{"model":"pilot-model"}`),
	}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)
	require.NotNil(t, reqA.CorrelationID)
	require.Equal(t, "tx-001", *reqA.CorrelationID)

	// Duplicate (api_key_id, correlation_id) under the same key must fail unique constraint.
	_, dupErr := reqSvc.CreateRequest(ctxA, &llm.Request{Model: "pilot-model"}, &httpclient.Request{
		Method:  http.MethodPost,
		Headers: http.Header{BillingTransactionIDHeader: {"tx-001"}},
		Body:    []byte(`{"model":"pilot-model"}`),
	}, llm.APIFormatOpenAIChatCompletion)
	require.Error(t, dupErr, "duplicate (api_key_id, correlation_id) must be rejected")
	var httpErr *httpclient.Error
	require.ErrorAs(t, dupErr, &httpErr)
	require.Equal(t, http.StatusConflict, httpErr.StatusCode)

	// Same correlation_id under a different API key is allowed (scoped per key).
	reqB, err := reqSvc.CreateRequest(ctxB, &llm.Request{Model: "pilot-model"}, &httpclient.Request{
		Method:  http.MethodPost,
		Headers: http.Header{BillingTransactionIDHeader: {"tx-001"}},
		Body:    []byte(`{"model":"pilot-model"}`),
	}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)
	require.NotEqual(t, reqA.ID, reqB.ID)

	// Requests without correlation_id may repeat freely (NULL uniqueness).
	_, err = reqSvc.CreateRequest(ctxA, &llm.Request{Model: "pilot-model"}, &httpclient.Request{
		Method: http.MethodPost,
		Body:   []byte(`{"model":"pilot-model"}`),
	}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)
	_, err = reqSvc.CreateRequest(ctxA, &llm.Request{Model: "pilot-model"}, &httpclient.Request{
		Method: http.MethodPost,
		Body:   []byte(`{"model":"pilot-model"}`),
	}, llm.APIFormatOpenAIChatCompletion)
	require.NoError(t, err)

	// Lookup while in progress returns in_progress & confirmed=false.
	inProgress, err := reqSvc.GetBillingReceiptByCorrelationID(ctx, keyA.ID, "tx-001")
	require.NoError(t, err)
	require.Equal(t, "in_progress", inProgress.Status)
	require.False(t, inProgress.Confirmed)
	require.Equal(t, "none", inProgress.UsageSource)
	require.Nil(t, inProgress.Usage)

	// Missing correlation_id returns ent.NotFoundError (HTTP 404).
	_, notFoundErr := reqSvc.GetBillingReceiptByCorrelationID(ctx, keyA.ID, "tx-missing")
	require.True(t, ent.IsNotFound(notFoundErr))

	// Complete request with adopted execution and usage log.
	ch := client.Channel.Create().
		SetType("openai").
		SetName("ch-receipt").
		SetBaseURL("https://upstream.example/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "k"}).
		SetSupportedModels([]string{"pilot-model"}).
		SetDefaultTestModel("pilot-model").
		SaveX(ctx)
	exec1 := client.RequestExecution.Create().
		SetProjectID(project.ID).
		SetRequestID(reqA.ID).
		SetChannelID(ch.ID).
		SetModelID("pilot-model").
		SetStatus(requestexecution.StatusCompleted).
		SetSelection(&objects.RequestExecutionSelection{Dispatch: objects.RequestExecutionDispatchStarted}).
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SaveX(ctx)
	client.Request.UpdateOneID(reqA.ID).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetResultExecutionID(exec1.ID).
		SetClientStatusCode(http.StatusOK).
		ExecX(ctx)
	cost := 0.0123
	client.UsageLog.Create().
		SetProjectID(project.ID).
		SetRequestID(reqA.ID).
		SetExecutionID(exec1.ID).
		SetAPIKeyID(keyA.ID).
		SetChannelID(ch.ID).
		SetModelID("pilot-model").
		SetPromptTokens(120).
		SetCompletionTokens(45).
		SetTotalTokens(165).
		SetPromptCachedTokens(80).
		SetPromptWriteCachedTokens(20).
		SetCompletionReasoningTokens(10).
		SetTotalCost(cost).
		SaveX(ctx)

	completed, err := reqSvc.GetBillingReceiptByCorrelationID(ctx, keyA.ID, "tx-001")
	require.NoError(t, err)
	require.Equal(t, "completed", completed.Status)
	require.True(t, completed.Confirmed)
	require.NotNil(t, completed.ResultExecutionID)
	require.Equal(t, exec1.ID, *completed.ResultExecutionID)
	require.Equal(t, "actual", completed.UsageSource)
	require.NotNil(t, completed.Usage)
	require.EqualValues(t, 120, completed.Usage.PromptTokens)
	require.EqualValues(t, 45, completed.Usage.CompletionTokens)
	require.EqualValues(t, 80, completed.Usage.CachedTokens)
	require.EqualValues(t, 20, completed.Usage.CacheCreationTokens)
	require.EqualValues(t, 10, completed.Usage.ReasoningTokens)
	require.NotNil(t, completed.Usage.TotalCost)
	require.InDelta(t, 0.0123, *completed.Usage.TotalCost, 1e-9)

	// Canceled request with partial usage returns status=canceled, confirmed=true, usage_source=partial.
	execB := receiptAttempt(t, ctx, client, reqB, ch.ID, requestexecution.StatusCanceled)
	client.Request.UpdateOneID(reqB.ID).
		SetResultExecutionID(execB.ID).
		SetStatus(request.StatusCanceled).
		SetChannelID(ch.ID).
		ExecX(ctx)
	client.UsageLog.Create().
		SetProjectID(project.ID).
		SetRequestID(reqB.ID).
		SetExecutionID(execB.ID).
		SetAPIKeyID(keyB.ID).
		SetChannelID(ch.ID).
		SetModelID("pilot-model").
		SetPromptTokens(50).
		SetCompletionTokens(12).
		SetTotalTokens(62).
		SaveX(ctx)

	partial, err := reqSvc.GetBillingReceiptByCorrelationID(ctx, keyB.ID, "tx-001")
	require.NoError(t, err)
	require.Equal(t, "canceled", partial.Status)
	require.True(t, partial.Confirmed)
	require.Equal(t, "partial", partial.UsageSource)
	require.NotNil(t, partial.Usage)
	require.EqualValues(t, 50, partial.Usage.PromptTokens)
	require.EqualValues(t, 12, partial.Usage.CompletionTokens)
}

func receiptAttempt(t *testing.T, ctx context.Context, db *ent.Client, req *ent.Request, channelID int, status requestexecution.Status) *ent.RequestExecution {
	t.Helper()
	return db.RequestExecution.Create().SetProjectID(req.ProjectID).SetRequestID(req.ID).
		SetChannelID(channelID).SetModelID("provider-model").SetStatus(status).
		SetSelection(&objects.RequestExecutionSelection{Dispatch: objects.RequestExecutionDispatchStarted}).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
}

func TestBillingReceiptOnlyReportsAdoptedAttempt(t *testing.T) {
	ctx, db, svc := setupBillingReceiptTestService(t)
	req := db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetChannelID(3).
		SetModelID("public-model").SetStatus(request.StatusCompleted).SetCorrelationID("tx_retry").
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	first := receiptAttempt(t, ctx, db, req, 3, requestexecution.StatusFailed)
	last := receiptAttempt(t, ctx, db, req, 3, requestexecution.StatusCompleted)
	receiptAttempt(t, ctx, db, req, 4, requestexecution.StatusFailed)
	save := func(ex *ent.RequestExecution, tokens int64) {
		db.UsageLog.Create().SetProjectID(1).SetRequestID(req.ID).SetAPIKeyID(2).SetChannelID(ex.ChannelID).
			SetExecutionID(ex.ID).SetModelID(ex.ModelID).SetPromptTokens(tokens).SetTotalTokens(tokens).SaveX(ctx)
	}
	save(first, 11)
	get := func() *BillingReceipt {
		receipt, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_retry")
		require.NoError(t, err)
		require.NotNil(t, receipt.ResultExecutionID)
		require.Equal(t, last.ID, *receipt.ResultExecutionID)
		return receipt
	}
	// A provider can finish before the budget recovery worker publishes usage.
	wait := get()
	require.False(t, wait.Confirmed)
	require.Nil(t, wait.Usage)
	db.Request.UpdateOne(req).SetResultExecutionID(last.ID).ExecX(ctx)
	wait = get()
	require.False(t, wait.Confirmed)
	require.Nil(t, wait.Usage)
	save(last, 20)
	save(first, 33)
	final := get()
	require.True(t, final.Confirmed)
	require.EqualValues(t, 20, final.Usage.PromptTokens)
	require.Equal(t, "actual", final.UsageSource)
}

func TestBillingReceiptWaitsForLateUsage(t *testing.T) {
	ctx, db, svc := setupBillingReceiptTestService(t)
	req := db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetChannelID(3).
		SetModelID("public-model").SetStatus(request.StatusCanceled).SetCorrelationID("tx_tail").
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	ex := receiptAttempt(t, ctx, db, req, 3, requestexecution.StatusCanceled)
	charge := db.BudgetCharge.Create().SetProjectID(1).SetRequestID(req.ID).SetKeyID(2).SetExecutionID(ex.ID).
		SetKeyAccountID(1).SetEstimate(10).SetKeyVersions(map[budget.Period]int64{}).SetGroupVersions(map[budget.Period]int64{}).
		SetStatus(budgetcharge.StatusSent).SetCheckAfter(time.Now()).SaveX(ctx)
	pending, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_tail")
	require.NoError(t, err)
	require.False(t, pending.Confirmed)
	require.Nil(t, pending.Usage)
	db.BudgetCharge.UpdateOne(charge).SetStatus(budgetcharge.StatusUnknown).SetUsage(&llm.Usage{PromptTokens: 20}).ExecX(ctx)
	pending, err = svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_tail")
	require.NoError(t, err)
	require.False(t, pending.Confirmed)
	log := db.UsageLog.Create().SetProjectID(1).SetRequestID(req.ID).SetAPIKeyID(2).SetChannelID(3).
		SetExecutionID(ex.ID).SetModelID(ex.ModelID).SetPromptTokens(20).SetTotalTokens(20).SaveX(ctx)
	db.BudgetCharge.UpdateOne(charge).SetStatus(budgetcharge.StatusSettled).SetUsageLogID(log.ID).ExecX(ctx)
	final, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_tail")
	require.NoError(t, err)
	require.True(t, final.Confirmed)
	require.Equal(t, "partial", final.UsageSource)
	require.EqualValues(t, 20, final.Usage.PromptTokens)
}

func TestBillingReceiptSchemaUpgrade(t *testing.T) {
	ctx, db, _ := setupBillingReceiptTestService(t)
	req := db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetChannelID(3).
		SetModelID("public-model").SetStatus(request.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	row := db.UsageLog.Create().SetProjectID(1).SetRequestID(req.ID).SetAPIKeyID(2).SetChannelID(3).
		SetModelID("provider-model").SetPromptTokens(20).SetTotalTokens(20).SaveX(ctx)
	var result sql.Result
	require.NoError(t, db.Driver().Exec(ctx, "DROP INDEX requests_by_api_key_correlation_id", []any{}, &result))
	require.NoError(t, db.Driver().Exec(ctx, "ALTER TABLE requests DROP COLUMN correlation_id", []any{}, &result))
	require.NoError(t, db.Driver().Exec(ctx, "ALTER TABLE usage_logs DROP COLUMN execution_id", []any{}, &result))
	require.NoError(t, db.Schema.Create(ctx, migrate.WithForeignKeys(false)))
	require.NoError(t, db.Schema.Create(ctx, migrate.WithForeignKeys(false)))
	require.Nil(t, db.Request.GetX(ctx, req.ID).CorrelationID)
	old := db.UsageLog.GetX(ctx, row.ID)
	require.Nil(t, old.ExecutionID)
	require.EqualValues(t, 20, old.TotalTokens)
	create := func() error {
		return db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetCorrelationID("tx_repeat").
			SetModelID("public-model").SetStatus(request.StatusCompleted).
			SetRequestBody(objects.JSONRawMessage(`{}`)).Exec(ctx)
	}
	require.NoError(t, create())
	require.True(t, ent.IsConstraintError(create()))
}

func TestBillingReceiptTerminalCancellationAndReadFailure(t *testing.T) {
	ctx, db, svc := setupBillingReceiptTestService(t)
	req := db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetChannelID(3).
		SetModelID("public-model").SetStatus(request.StatusCanceled).SetCorrelationID("tx_stopped").
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	ex := receiptAttempt(t, ctx, db, req, 3, requestexecution.StatusCanceled)
	db.UsageLog.Create().SetProjectID(1).SetRequestID(req.ID).SetAPIKeyID(2).SetChannelID(3).
		SetExecutionID(ex.ID).SetModelID(ex.ModelID).SaveX(ctx)
	done, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_stopped")
	require.NoError(t, err)
	require.True(t, done.Confirmed)
	require.Equal(t, "canceled", done.Status)
	require.Equal(t, "none", done.UsageSource)
	require.Nil(t, done.Usage)

	failure := errors.New("execution lookup interrupted")
	db.RequestExecution.Intercept(ent.InterceptFunc(func(ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(context.Context, ent.Query) (ent.Value, error) { return nil, failure })
	}))
	result, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_stopped")
	require.ErrorIs(t, err, failure)
	require.Nil(t, result)
}

func TestBillingReceiptConfirmsOnlyReleasedContinuationRejection(t *testing.T) {
	ctx, db, svc := setupBillingReceiptTestService(t)
	for _, tc := range []struct {
		name                    string
		requestStatus           request.Status
		executionStatus         requestexecution.Status
		failure                 *objects.RequestExecutionFailure
		missingFailure          bool
		chargeStatus            budgetcharge.Status
		noCharge                bool
		missingReleaseTimestamp bool
		earlierCharge           bool
		confirmed               bool
	}{
		{name: "released refusal", confirmed: true},
		{name: "released WS missing history 409", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "previous_response_not_found", WebSocketRejectionStatus: http.StatusConflict}, confirmed: true},
		{name: "ordinary WS conflict", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "conflict", WebSocketRejectionStatus: http.StatusConflict}},
		{name: "released websocket rate limit", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "rate_limit", WebSocketRejectionStatus: http.StatusTooManyRequests}, confirmed: true},
		{name: "released websocket bad request without code", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", WebSocketRejectionStatus: http.StatusBadRequest}, confirmed: true},
		{name: "websocket refusal missing charge", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", WebSocketRejectionStatus: http.StatusTooManyRequests}, noCharge: true},
		{name: "websocket refusal unknown charge", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", WebSocketRejectionStatus: http.StatusTooManyRequests}, chargeStatus: budgetcharge.StatusUnknown},
		{name: "websocket refusal missing release timestamp", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", WebSocketRejectionStatus: http.StatusTooManyRequests}, missingReleaseTimestamp: true},
		{name: "websocket refusal earlier charge", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", WebSocketRejectionStatus: http.StatusTooManyRequests}, earlierCharge: true},
		{name: "websocket refusal after execution", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", WebSocketRejectionStatus: http.StatusTooManyRequests, MayHaveExecuted: true}},
		{name: "gateway with websocket status", failure: &objects.RequestExecutionFailure{Source: "gateway", WebSocketRejectionStatus: http.StatusTooManyRequests}},
		{name: "non-rejection websocket status", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "rate_limit", WebSocketRejectionStatus: http.StatusInternalServerError}},
		{name: "no charge", noCharge: true},
		{name: "unknown outcome", chargeStatus: budgetcharge.StatusUnknown},
		{name: "still sent", chargeStatus: budgetcharge.StatusSent},
		{name: "settled without usage", chargeStatus: budgetcharge.StatusSettled},
		{name: "missing release timestamp", missingReleaseTimestamp: true},
		{name: "earlier attempt released", earlierCharge: true},
		{name: "may have executed", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "previous_response_not_found", MayHaveExecuted: true}},
		{name: "gateway error", failure: &objects.RequestExecutionFailure{Source: "gateway", Code: "previous_response_not_found"}},
		{name: "other upstream failure", failure: &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "rate_limit_exceeded"}},
		{name: "no failure evidence", missingFailure: true},
		{name: "completed execution", executionStatus: requestexecution.StatusCompleted},
		{name: "completed request", requestStatus: request.StatusCompleted},
		{name: "canceled request", requestStatus: request.StatusCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqStatus := tc.requestStatus
			if reqStatus == "" {
				reqStatus = request.StatusFailed
			}
			exStatus := tc.executionStatus
			if exStatus == "" {
				exStatus = requestexecution.StatusFailed
			}
			failure := tc.failure
			if failure == nil {
				failure = &objects.RequestExecutionFailure{Source: "upstream_stream", Code: "previous_response_not_found"}
			}
			req := db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetChannelID(3).
				SetModelID("public-model").SetStatus(reqStatus).SetCorrelationID(tc.name).
				SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
			var earlier *ent.RequestExecution
			if tc.earlierCharge {
				earlier = receiptAttempt(t, ctx, db, req, 3, requestexecution.StatusFailed)
			}
			ex := receiptAttempt(t, ctx, db, req, 3, exStatus)
			if !tc.missingFailure {
				db.RequestExecution.UpdateOne(ex).SetFailure(failure).ExecX(ctx)
			}
			db.Request.UpdateOne(req).SetResultExecutionID(ex.ID).ExecX(ctx)
			if !tc.noCharge {
				status := tc.chargeStatus
				if status == "" {
					status = budgetcharge.StatusReleased
				}
				chargeExecutionID := ex.ID
				if earlier != nil {
					chargeExecutionID = earlier.ID
				}
				charge := db.BudgetCharge.Create().SetProjectID(1).SetRequestID(req.ID).SetKeyID(2).
					SetExecutionID(chargeExecutionID).SetKeyAccountID(1).SetEstimate(10).
					SetKeyVersions(map[budget.Period]int64{}).SetGroupVersions(map[budget.Period]int64{}).
					SetStatus(status).SetCheckAfter(time.Now())
				if !tc.missingReleaseTimestamp {
					charge.SetReservationReleasedAt(time.Now())
				}
				charge.SaveX(ctx)
			}
			receipt, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.confirmed, receipt.Confirmed)
			require.NotNil(t, receipt.ResultExecutionID)
			require.Equal(t, ex.ID, *receipt.ResultExecutionID)
			require.Equal(t, "none", receipt.UsageSource)
			require.Nil(t, receipt.Usage)
			if tc.confirmed {
				require.Equal(t, "failed", receipt.Status)
			} else {
				require.Equal(t, "in_progress", receipt.Status)
			}
		})
	}
}

func TestBillingReceiptDistinguishesRejectionFromUnknownOutcome(t *testing.T) {
	ctx, db, svc := setupBillingReceiptTestService(t)
	req := db.Request.Create().SetProjectID(1).SetAPIKeyID(2).SetChannelID(3).
		SetModelID("public-model").SetStatus(request.StatusFailed).SetCorrelationID("tx_failed").
		SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	ex := receiptAttempt(t, ctx, db, req, 3, requestexecution.StatusFailed)
	for _, tc := range []struct {
		code      int
		confirmed bool
	}{
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusRequestTimeout, false},
		{http.StatusConflict, false},
		{http.StatusGatewayTimeout, false},
		{http.StatusInternalServerError, false},
	} {
		db.RequestExecution.UpdateOne(ex).SetResponseStatusCode(tc.code).ExecX(ctx)
		receipt, err := svc.GetBillingReceiptByCorrelationID(ctx, 2, "tx_failed")
		require.NoError(t, err)
		require.Equal(t, tc.confirmed, receipt.Confirmed, "HTTP %d", tc.code)
		require.Nil(t, receipt.Usage)
	}
}
