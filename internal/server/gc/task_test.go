package gc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"

	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/trace"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/stretchr/testify/require"
)

func claimTestTask(t *testing.T, w *Worker, ctx context.Context, task *CleanupTask) *CleanupTask {
	t.Helper()
	task, raw, err := w.readTask(ctx, w.Ent)
	require.NoError(t, err)
	task.Owner = "test-owner"
	task.Status = TaskRunning
	task.LeaseUntil = time.Now().Add(time.Minute)
	ok, err := w.writeTask(ctx, w.Ent, raw, task)
	require.NoError(t, err)
	require.True(t, ok)
	return task
}

func TestCleanupTaskDeduplicatesAndResumesAcrossWorkers(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	policy, err := w.SystemService.StoragePolicy(ctx)
	require.NoError(t, err)
	policy.Maintenance = biz.DefaultMaintenanceSettings()
	policy.Maintenance.BatchSize = 1
	require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
	for range 3 {
		createBodyTestRequest(t, ctx, client, proj.ID, time.Now().AddDate(0, 0, -10), objects.JSONRawMessage(`{"prompt":"old"}`), objects.JSONRawMessage(`{}`))
	}
	input := TriggerGcCleanupInput{RequestBodiesCleanupDays: 7, SubmissionKey: "submit-once"}
	first, err := w.StartCleanup(ctx, input, false)
	require.NoError(t, err)
	other := &Worker{Ent: client, SystemService: w.SystemService, DataStorageService: w.DataStorageService}
	duplicate, err := other.StartCleanup(ctx, TriggerGcCleanupInput{UsageLogsCleanupDays: 60}, true)
	require.NoError(t, err)
	require.Equal(t, first.ID, duplicate.ID)
	task := claimTestTask(t, w, ctx, first)
	task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
	require.NoError(t, err)
	require.Equal(t, 1, task.Stages[0].ProcessedCount)
	paused, err := other.SetCleanupPaused(ctx, task.ID, true)
	require.NoError(t, err)
	require.True(t, paused.PauseRequested)
	task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
	require.NoError(t, err)
	require.Equal(t, TaskPaused, task.Status)
	task, err = other.SetCleanupPaused(ctx, task.ID, false)
	require.NoError(t, err)
	task = claimTestTask(t, other, ctx, task)
	for range 8 {
		if task.Status == TaskCompleted {
			break
		}
		task, err = other.runTaskBatch(ctx, task.ID, task.Owner)
		require.NoError(t, err)
	}
	require.Equal(t, TaskCompleted, task.Status)
	require.Equal(t, 3, task.Stages[0].ProcessedCount)
	replayed, err := w.StartCleanup(ctx, input, false)
	require.NoError(t, err)
	require.Equal(t, first.ID, replayed.ID)
	require.Equal(t, TaskCompleted, replayed.Status)
	stale, err := w.runTaskBatch(ctx, first.ID, "old-owner")
	require.NoError(t, err)
	require.Nil(t, stale)
}

func TestCleanupTaskProtectsActiveAndUnsettledRequests(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	old := time.Now().AddDate(0, 0, -100)
	active := createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage(`{"keep":"active"}`), objects.JSONRawMessage(`{}`))
	client.Request.UpdateOneID(active.ID).SetStatus(request.StatusProcessing).SaveX(ctx)
	unsettled := createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage(`{"keep":"unsettled"}`), objects.JSONRawMessage(`{}`))
	client.BudgetCharge.Create().SetProjectID(proj.ID).SetRequestID(unsettled.ID).SetExecutionID(900).SetKeyID(1).SetKeyAccountID(1).SetEstimate(1).
		SetKeyVersions(map[budget.Period]int64{}).SetGroupVersions(map[budget.Period]int64{}).SetStatus(budgetcharge.StatusUnknown).SetCheckAfter(old).SaveX(ctx)
	safe := createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage(`{"remove":true}`), objects.JSONRawMessage(`{}`))
	task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}, false)
	require.NoError(t, err)
	task = claimTestTask(t, w, ctx, task)
	for range 5 {
		if task.Status == TaskCompleted {
			break
		}
		task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
		require.NoError(t, err)
	}
	require.Equal(t, TaskCompleted, task.Status)
	require.Equal(t, 1, task.Stages[0].ProcessedCount)
	require.JSONEq(t, `{"keep":"active"}`, string(client.Request.GetX(ctx, active.ID).RequestBody))
	require.JSONEq(t, `{"keep":"unsettled"}`, string(client.Request.GetX(ctx, unsettled.ID).RequestBody))
	require.JSONEq(t, `{}`, string(client.Request.GetX(ctx, safe.ID).RequestBody))
}

func TestCleanupTaskBatchFailureKeepsCheckpointAndRows(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	row := createBodyTestRequest(t, ctx, client, proj.ID, time.Now().AddDate(0, 0, -10), objects.JSONRawMessage(`{"keep":true}`), objects.JSONRawMessage(`{}`))
	task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}, false)
	require.NoError(t, err)
	task = claimTestTask(t, w, ctx, task)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = w.runTaskBatch(canceled, task.ID, task.Owner)
	require.Error(t, err)
	saved, err := w.CleanupStatus(ctx)
	require.NoError(t, err)
	require.Zero(t, saved.Stages[0].ProcessedCount)
	require.JSONEq(t, `{"keep":true}`, string(client.Request.GetX(ctx, row.ID).RequestBody))
}

func TestCleanupTasksKeepUsageSelectableAfterRequestDeletion(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	old := time.Now().AddDate(0, 0, -400)
	req := createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage(`{}`), objects.JSONRawMessage(`{}`))
	client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(proj.ID).SetModelID("test").SetCreatedAt(old).SetTotalCost(2).SaveX(ctx)
	run := func(input TriggerGcCleanupInput) {
		task, err := w.StartCleanup(ctx, input, false)
		require.NoError(t, err)
		task = claimTestTask(t, w, ctx, task)
		for range 12 {
			if task.Status == TaskCompleted {
				break
			}
			task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
			require.NoError(t, err)
		}
		require.Equal(t, TaskCompleted, task.Status)
	}
	run(TriggerGcCleanupInput{RequestsCleanupDays: 60})
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Equal(t, 1, client.UsageLog.Query().Where(usagelog.RequestIDEQ(req.ID)).CountX(ctx))
	run(TriggerGcCleanupInput{UsageArchiveCleanupDays: 365})
	require.Equal(t, 1, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindRequest)).CountX(ctx))
	run(TriggerGcCleanupInput{UsageLogsCleanupDays: 60})
	require.Zero(t, client.UsageLog.Query().CountX(ctx))
	require.Equal(t, 1, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindUsage)).CountX(ctx))
	run(TriggerGcCleanupInput{UsageArchiveCleanupDays: 365})
	require.Zero(t, client.UsageArchive.Query().CountX(ctx))
}

func TestCleanupTasksKeepExecutionStatisticsWhileRequestRetained(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	ctx = contexts.WithUser(ctx, &ent.User{ID: 1, IsOwner: true})
	old := time.Now().UTC().AddDate(0, 0, -400)
	ch := client.Channel.Create().SetType("openai").SetName("retained-statistics").
		SetSupportedModels([]string{"gpt-4"}).SetDefaultTestModel("gpt-4").SetCredentials(objects.ChannelCredentials{}).SaveX(ctx)
	req := createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage(`{}`), objects.JSONRawMessage(`{}`))
	client.Request.UpdateOne(req).SetChannelID(ch.ID).ExecX(ctx)
	for _, status := range []string{"failed", "completed"} {
		create := client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(proj.ID).
			SetCreatedAt(old).SetModelID("gpt-4").SetRequestBody([]byte(`{}`)).SetStatus("completed").SetChannelID(ch.ID).SetStream(true).
			SetMetricsLatencyMs(1200).SetMetricsFirstByteLatencyMs(200).SetMetricsFirstTokenLatencyMs(700)
		if status == "failed" {
			create.SetStatus("failed").SetResponseStatusCode(500)
		}
		create.SaveX(ctx)
	}
	client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(proj.ID).SetChannelID(ch.ID).
		SetModelID("gpt-4").SetCreatedAt(old).SetCompletionTokens(100).SetTotalTokens(100).SetTotalCost(2).SaveX(ctx)
	statistics := func() biz.ConsumptionMetrics {
		service := biz.NewConsumptionService(client, w.SystemService, xcache.Config{}, biz.ConsumptionConfig{})
		result, err := service.Leaderboard(ctx, biz.ConsumptionFilter{
			Dimension: biz.ConsumptionDimensionChannel, Metric: biz.ConsumptionMetricCost, Period: biz.ConsumptionPeriodAll,
		})
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		return result.Entries[0].Metrics
	}
	before := statistics()
	require.Equal(t, 0.5, *before.SuccessRate)
	require.Equal(t, 100.0, *before.AvgTokensPerSecond)
	policy, err := w.SystemService.StoragePolicy(ctx)
	require.NoError(t, err)
	policy.Maintenance = biz.DefaultMaintenanceSettings()
	policy.Maintenance.BatchSize = 1
	require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
	run := func(input TriggerGcCleanupInput) {
		task, err := w.StartCleanup(ctx, input, false)
		require.NoError(t, err)
		task = claimTestTask(t, w, ctx, task)
		if input.UsageLogsCleanupDays > 0 {
			task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
			require.NoError(t, err)
			require.Equal(t, 1, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindExecution)).CountX(ctx))
			require.Equal(t, before, statistics(), "partial execution archives must not duplicate live metrics")
		}
		for range 12 {
			if task.Status == TaskCompleted {
				break
			}
			task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
			require.NoError(t, err)
		}
		require.Equal(t, TaskCompleted, task.Status)
	}
	run(TriggerGcCleanupInput{UsageLogsCleanupDays: 60})
	require.Zero(t, client.UsageLog.Query().CountX(ctx))
	run(TriggerGcCleanupInput{UsageArchiveCleanupDays: 365})
	require.Equal(t, 1, client.Request.Query().CountX(ctx))
	require.Equal(t, 2, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindExecution)).CountX(ctx))
	require.Equal(t, 1, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindUsage)).CountX(ctx), "retained requests keep all numeric billing facts")
	require.Equal(t, before, statistics(), "retained requests must not lose archived speed evidence after usage cleanup")
	run(TriggerGcCleanupInput{RequestsCleanupDays: 60})
	run(TriggerGcCleanupInput{UsageArchiveCleanupDays: 365})
	require.Zero(t, client.UsageArchive.Query().CountX(ctx), "expired execution facts become removable once their sources are gone")
}

func TestCleanupTaskExpiredOwnerResumesFromCommittedCheckpoint(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	policy, err := w.SystemService.StoragePolicy(ctx)
	require.NoError(t, err)
	policy.Maintenance.BatchSize = 1
	policy.Maintenance.BatchIntervalMs = 100
	require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
	for range 3 {
		createBodyTestRequest(t, ctx, client, proj.ID, time.Now().AddDate(0, 0, -10), objects.JSONRawMessage(`{"fixture":true}`), objects.JSONRawMessage(`{}`))
	}
	task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}, false)
	require.NoError(t, err)
	task = claimTestTask(t, w, ctx, task)
	task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
	require.NoError(t, err)
	require.Equal(t, 1, task.Stages[0].ProcessedCount)
	raw := encodedTask(task)
	task.LeaseUntil = time.Now().Add(-time.Second)
	ok, err := w.writeTask(ctx, client, raw, task)
	require.NoError(t, err)
	require.True(t, ok)
	restarted := &Worker{Ent: client, SystemService: w.SystemService, DataStorageService: w.DataStorageService}
	restarted.runAvailableCleanup(ctx)
	saved, err := restarted.CleanupStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, TaskCompleted, saved.Status)
	require.Equal(t, 3, saved.Stages[0].ProcessedCount)
	stale, err := w.runTaskBatch(ctx, task.ID, task.Owner)
	require.NoError(t, err)
	require.Nil(t, stale)
}

func TestCleanupTaskPostgresLockWaitYieldsAndResumes(t *testing.T) {
	for _, test := range []struct {
		name, code string
		status     CleanupTaskStatus
		reason     string
	}{
		{"lock timeout", "55P03", TaskWaiting, "database_busy"},
		{"constraint violation", "23503", TaskFailed, "batch_failed"},
		{"operator cancellation", "57014", TaskFailed, "batch_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w, ctx, client, proj := setupBodyCleanupWorker(t)
			row := createBodyTestRequest(t, ctx, client, proj.ID, time.Now().AddDate(0, 0, -10), objects.JSONRawMessage(`{"keep":true}`), objects.JSONRawMessage(`{}`))
			task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}, false)
			require.NoError(t, err)
			blocked := true
			client.Request.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
				return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
					if blocked {
						return nil, fmt.Errorf("cleanup query: %w", &pgconn.PgError{Code: test.code})
					}
					return next.Query(ctx, q)
				})
			}))
			w.runAvailableCleanup(ctx)
			blocked = false
			saved, err := w.CleanupStatus(ctx)
			require.NoError(t, err)
			require.Equal(t, task.ID, saved.ID)
			require.Equal(t, test.status, saved.Status)
			require.Equal(t, test.reason, saved.WaitReason)
			require.Empty(t, saved.Owner)
			require.Zero(t, saved.ConsecutiveTimeouts)
			require.Zero(t, saved.Stages[0].ProcessedCount)
			require.JSONEq(t, `{"keep":true}`, string(client.Request.GetX(ctx, row.ID).RequestBody))
			if test.status == TaskWaiting {
				require.Empty(t, saved.Error)
				require.True(t, saved.NextRunAt.After(time.Now()))
				raw := encodedTask(saved)
				saved.NextRunAt = time.Time{}
				ok, err := w.writeTask(ctx, client, raw, saved)
				require.NoError(t, err)
				require.True(t, ok)
				w.runAvailableCleanup(ctx)
				completed, err := w.CleanupStatus(ctx)
				require.NoError(t, err)
				require.Equal(t, task.ID, completed.ID)
				require.Equal(t, TaskCompleted, completed.Status)
				require.Equal(t, 1, completed.Stages[0].ProcessedCount)
			} else {
				require.Equal(t, "batch_failed", saved.Error)
				w.runAvailableCleanup(ctx)
				saved, err = w.CleanupStatus(ctx)
				require.NoError(t, err)
				require.Equal(t, TaskFailed, saved.Status)
			}
		})
	}
}

func TestCleanupPausesAfterRepeatedDatabaseContention(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	row := createBodyTestRequest(t, ctx, client, proj.ID, time.Now().AddDate(0, 0, -10), objects.JSONRawMessage(`{"keep":true}`), nil)
	task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}, true)
	require.NoError(t, err)
	for i := range 60 {
		task = claimTestTask(t, w, ctx, task)
		w.finishSlice(task, TaskWaiting, "database_busy")
		task, err = w.CleanupStatus(ctx)
		require.NoError(t, err)
		require.Zero(t, task.ConsecutiveTimeouts)
		require.Equal(t, task.Settings.BatchSize, task.EffectiveBatchSize())
		if i < 59 {
			require.Equal(t, TaskWaiting, task.Status)
			require.Equal(t, "database_busy", task.WaitReason)
		}
	}
	require.Equal(t, TaskPaused, task.Status)
	require.Equal(t, "no_progress", task.WaitReason)
	require.True(t, task.NextRunAt.IsZero())
	require.Zero(t, task.Stages[0].CursorID)
	require.JSONEq(t, `{"keep":true}`, string(client.Request.GetX(ctx, row.ID).RequestBody))
	task, err = w.SetCleanupPaused(ctx, task.ID, false)
	require.NoError(t, err)
	task = claimTestTask(t, w, ctx, task)
	w.finishSlice(task, TaskWaiting, "database_busy")
	task, err = w.CleanupStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, TaskWaiting, task.Status)
	task = claimTestTask(t, w, ctx, task)
	task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
	require.NoError(t, err)
	require.Zero(t, task.StalledAttempts)
	require.Equal(t, 1, task.Stages[0].ProcessedCount)
}

func TestCleanupBoundsExecutionArchivesBeforeDeletingDetails(t *testing.T) {
	for _, input := range []TriggerGcCleanupInput{{RequestsCleanupDays: 60}, {UsageLogsCleanupDays: 60}} {
		t.Run(fmt.Sprintf("requests=%d/usage=%d", input.RequestsCleanupDays, input.UsageLogsCleanupDays), func(t *testing.T) {
			w, ctx, client, proj := setupBodyCleanupWorker(t)
			policy, err := w.SystemService.StoragePolicy(ctx)
			require.NoError(t, err)
			policy.Maintenance = biz.DefaultMaintenanceSettings()
			policy.Maintenance.BatchSize = 2
			require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
			old := time.Now().UTC().AddDate(0, 0, -100)
			row := createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage("{}"), nil)
			client.UsageLog.Create().SetProjectID(proj.ID).SetRequestID(row.ID).SetModelID("test").SetCreatedAt(old).SaveX(ctx)
			for range 5 {
				createBodyTestExecution(t, ctx, client, row, old, objects.JSONRawMessage("{}"), nil)
			}
			task, err := w.StartCleanup(ctx, input, true)
			require.NoError(t, err)
			task = claimTestTask(t, w, ctx, task)
			for _, want := range []int{2, 4, 5} {
				task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
				require.NoError(t, err)
				require.Equal(t, want, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindExecution)).CountX(ctx))
				if want < 5 {
					require.Zero(t, task.Stages[0].CursorID)
					require.Zero(t, task.Stages[0].ProcessedCount)
					require.Equal(t, 5, client.RequestExecution.Query().CountX(ctx))
					require.Equal(t, 1, client.UsageLog.Query().CountX(ctx))
					require.Equal(t, 1, client.Request.Query().CountX(ctx))
				}
			}
			require.Equal(t, 1, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindRequest)).CountX(ctx))
			if input.UsageLogsCleanupDays > 0 {
				require.Zero(t, client.UsageLog.Query().CountX(ctx))
			} else {
				require.Equal(t, 3, client.RequestExecution.Query().CountX(ctx))
			}
		})
	}
}

func TestCleanupTimeoutBackoffAndResume(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	policy, err := w.SystemService.StoragePolicy(ctx)
	require.NoError(t, err)
	policy.Maintenance = biz.DefaultMaintenanceSettings()
	policy.Maintenance.BatchSize = 25
	require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
	old := time.Now().AddDate(0, 0, -10)
	for range 35 {
		createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage(`{"old":true}`), nil)
	}
	task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}, true)
	require.NoError(t, err)
	task = claimTestTask(t, w, ctx, task)
	task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
	require.NoError(t, err)
	require.Equal(t, 25, task.Stages[0].ProcessedCount)
	require.NotNil(t, task.LastSuccessAt)
	w.finishSlice(task, TaskWaiting, "time_budget")
	blocked := true
	client.Request.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			value, err := next.Mutate(ctx, m)
			if blocked && err == nil {
				return nil, fmt.Errorf("after payload update: %w", context.DeadlineExceeded)
			}
			return value, err
		})
	})
	for i, size := range []int{12, 6, 3, 1, 1, 1} {
		saved, raw, err := w.readTask(ctx, client)
		require.NoError(t, err)
		saved.NextRunAt = time.Time{}
		ok, err := w.writeTask(ctx, client, raw, saved)
		require.NoError(t, err)
		require.True(t, ok)
		w.runAvailableCleanup(ctx)
		saved, err = w.CleanupStatus(ctx)
		require.NoError(t, err)
		require.Equal(t, size, saved.EffectiveBatchSize())
		require.Equal(t, i+1, saved.ConsecutiveTimeouts)
		require.Equal(t, task.LastSuccessAt, saved.LastSuccessAt)
		require.Equal(t, task.Stages[0], saved.Stages[0])
		require.Empty(t, saved.History)
		if i < 5 {
			require.Equal(t, TaskWaiting, saved.Status)
			require.Equal(t, "batch_timeout", saved.WaitReason)
			require.True(t, saved.NextRunAt.After(time.Now()))
		}
	}
	blocked = false
	nextRow := client.Request.Query().Where(request.IDGT(task.Stages[0].CursorID)).Order(ent.Asc(request.FieldID)).FirstX(ctx)
	require.JSONEq(t, `{"old":true}`, string(nextRow.RequestBody))
	w.runAvailableCleanup(ctx)
	paused, err := w.StartCleanup(ctx, TriggerGcCleanupInput{UsageLogsCleanupDays: 1}, true)
	require.NoError(t, err)
	require.Equal(t, task.ID, paused.ID)
	require.Equal(t, TaskPaused, paused.Status)
	require.Equal(t, "timeout_limit", paused.WaitReason)
	require.True(t, paused.NextRunAt.IsZero())
	policy.Maintenance.BatchSize, policy.Maintenance.BatchIntervalMs = 50, 250
	require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
	resumed, err := w.SetCleanupPaused(ctx, task.ID, false)
	require.NoError(t, err)
	require.Empty(t, resumed.WaitReason)
	require.Zero(t, resumed.ConsecutiveTimeouts)
	require.Equal(t, 50, resumed.Settings.BatchSize)
	require.Equal(t, 1, resumed.EffectiveBatchSize())
	resumed = claimTestTask(t, w, ctx, resumed)
	for i := 1; i <= 8; i++ {
		resumed, err = w.runTaskBatch(ctx, resumed.ID, resumed.Owner)
		require.NoError(t, err)
		require.Equal(t, 25+i, resumed.Stages[0].ProcessedCount)
	}
	require.Equal(t, 2, resumed.EffectiveBatchSize())
	require.True(t, resumed.LastSuccessAt.After(*task.LastSuccessAt))
}

func TestCleanupProtectedPageAdvancesAndRechecks(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	policy, err := w.SystemService.StoragePolicy(ctx)
	require.NoError(t, err)
	policy.Maintenance = biz.DefaultMaintenanceSettings()
	policy.Maintenance.BatchSize = 1
	require.NoError(t, w.SystemService.SetStoragePolicy(ctx, policy))
	old := time.Now().UTC().AddDate(0, 0, -10)
	body := objects.JSONRawMessage(`{"old":true}`)
	first := createBodyTestRequest(t, ctx, client, proj.ID, old, body, nil)
	blocked := createBodyTestExecution(t, ctx, client, first, old, body, nil)
	client.RequestExecution.UpdateOne(blocked).SetStatus(requestexecution.StatusProcessing).ExecX(ctx)
	traceRow := client.Trace.Create().SetProjectID(proj.ID).SetTraceID("protected").SetStatus(trace.StatusRetained).SaveX(ctx)
	second := client.Request.Create().SetProjectID(proj.ID).SetCreatedAt(old).SetTraceID(traceRow.ID).
		SetModelID("gpt-4").SetFormat("openai/chat_completions").SetSource(request.SourceAPI).
		SetStatus(request.StatusCompleted).SetRequestBody(body).SaveX(ctx)
	retained := createBodyTestExecution(t, ctx, client, second, old, body, nil)
	third := createBodyTestRequest(t, ctx, client, proj.ID, old, body, nil)
	safe := createBodyTestExecution(t, ctx, client, third, old, body, nil)
	input := TriggerGcCleanupInput{RequestBodiesCleanupDays: 7}
	run := func(automatic bool) *CleanupTask {
		task, err := w.StartCleanup(ctx, input, automatic)
		require.NoError(t, err)
		task = claimTestTask(t, w, ctx, task)
		for range 20 {
			if task.Status == TaskCompleted {
				return task
			}
			task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
			require.NoError(t, err)
		}
		t.Fatal("cleanup failed to advance")
		return nil
	}
	initial := run(true)
	require.Equal(t, 6, initial.Stages[0].ScannedCount)
	require.Equal(t, 2, initial.Stages[0].ProcessedCount)
	require.JSONEq(t, string(body), string(client.Request.GetX(ctx, first.ID).RequestBody))
	require.JSONEq(t, string(body), string(client.RequestExecution.GetX(ctx, retained.ID).RequestBody))
	require.JSONEq(t, `{}`, string(client.RequestExecution.GetX(ctx, safe.ID).RequestBody))
	client.RequestExecution.UpdateOne(blocked).SetStatus(requestexecution.StatusCompleted).ExecX(ctx)
	// 上一轮的截止时间是开区间，恰好落在边界的记录必须由本轮接手。
	boundary := initial.Stages[0].CutoffTime
	newlyExpired := createBodyTestRequest(t, ctx, client, proj.ID, boundary, body, nil)
	incremental := run(true)
	require.Len(t, incremental.Stages, 1)
	require.Equal(t, &boundary, incremental.Stages[0].FromTime)
	require.Equal(t, 1, incremental.Stages[0].ScannedCount)
	require.JSONEq(t, `{}`, string(client.Request.GetX(ctx, newlyExpired.ID).RequestBody))
	require.JSONEq(t, string(body), string(client.Request.GetX(ctx, first.ID).RequestBody))
	raw := encodedTask(incremental)
	h := incremental.History[biz.CleanupResourceRequestBodies]
	h.LastFullScan = time.Now().AddDate(0, 0, -8)
	incremental.History[biz.CleanupResourceRequestBodies] = h
	ok, err := w.writeTask(ctx, client, raw, incremental)
	require.NoError(t, err)
	require.True(t, ok)
	rechecked := run(true)
	require.Len(t, rechecked.Stages, 2)
	require.True(t, rechecked.Stages[1].Recheck)
	require.Equal(t, 2, rechecked.Stages[1].ProcessedCount)
	require.Equal(t, rechecked.Stages[0].CutoffTime, rechecked.History[biz.CleanupResourceRequestBodies].Through)
	require.JSONEq(t, `{}`, string(client.Request.GetX(ctx, first.ID).RequestBody))
	require.JSONEq(t, `{}`, string(client.RequestExecution.GetX(ctx, blocked.ID).RequestBody))
	require.JSONEq(t, string(body), string(client.Request.GetX(ctx, second.ID).RequestBody))
	manual := run(false)
	require.Nil(t, manual.Stages[0].FromTime)
	require.Equal(t, 7, manual.Stages[0].ScannedCount)
}

func TestCleanupMixedRequestPageArchivesBeforeDeletion(t *testing.T) {
	w, ctx, client, proj := setupBodyCleanupWorker(t)
	old := time.Now().UTC().AddDate(0, 0, -100)
	kept := client.Thread.Create().SetProjectID(proj.ID).SetThreadID("keep").SetStatus("retained").SetCreatedAt(old).SaveX(ctx)
	tr := client.Trace.Create().SetProjectID(proj.ID).SetTraceID("keep").SetThreadID(kept.ID).SetCreatedAt(old).SaveX(ctx)
	empty := client.Thread.Create().SetProjectID(proj.ID).SetThreadID("empty").SetCreatedAt(old).SaveX(ctx)
	client.Trace.Create().SetProjectID(proj.ID).SetTraceID("empty").SetThreadID(empty.ID).SetCreatedAt(old).SaveX(ctx)
	protected := client.Request.Create().SetProjectID(proj.ID).SetCreatedAt(old).SetTraceID(tr.ID).SetModelID("test").
		SetFormat("openai/chat_completions").SetSource(request.SourceAPI).SetStatus(request.StatusCompleted).SetRequestBody([]byte("{}")).SaveX(ctx)
	for _, row := range []*ent.Request{protected,
		createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage("{}"), nil),
		createBodyTestRequest(t, ctx, client, proj.ID, old, objects.JSONRawMessage("{}"), nil)} {
		client.UsageLog.Create().SetProjectID(proj.ID).SetRequestID(row.ID).SetModelID("test").SetCreatedAt(old).SaveX(ctx)
		for range 3 {
			createBodyTestExecution(t, ctx, client, row, old, objects.JSONRawMessage("{}"), nil)
		}
	}
	task, err := w.StartCleanup(ctx, TriggerGcCleanupInput{RequestsCleanupDays: 60, UsageLogsCleanupDays: 60}, true)
	require.NoError(t, err)
	task = claimTestTask(t, w, ctx, task)
	raw := encodedTask(task)
	task.Settings.BatchSize = 2
	ok, err := w.writeTask(ctx, client, raw, task)
	require.NoError(t, err)
	require.True(t, ok)
	for range 25 {
		if task.Status == TaskCompleted {
			break
		}
		index := task.CurrentStage
		prev := task.Stages[index]
		task, err = w.runTaskBatch(ctx, task.ID, task.Owner)
		require.NoError(t, err)
		require.LessOrEqual(t, task.Stages[index].ProcessedCount-prev.ProcessedCount, 2)
	}
	require.Equal(t, TaskCompleted, task.Status)
	require.Equal(t, protected.ID, client.Request.Query().OnlyX(ctx).ID)
	require.Equal(t, protected.ID, client.UsageLog.Query().OnlyX(ctx).RequestID)
	require.Equal(t, 3, client.RequestExecution.Query().Where(requestexecution.RequestIDEQ(protected.ID)).CountX(ctx))
	require.Equal(t, kept.ID, client.Thread.Query().OnlyX(ctx).ID)
	require.Equal(t, tr.ID, client.Trace.Query().OnlyX(ctx).ID)
	require.Equal(t, 2, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindRequest)).CountX(ctx))
	require.Equal(t, 6, client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindExecution)).CountX(ctx))
}

func TestCleanupReviewHonorsCurrentRetention(t *testing.T) {
	now := time.Now().UTC()
	input := TriggerGcCleanupInput{RequestBodiesCleanupDays: 30, ResponseBodiesCleanupDays: 7, ChannelProbesCleanupDays: 3}
	task := CleanupTask{CreatedAt: now, Automatic: true, History: map[string]CleanupHistory{
		biz.CleanupResourceRequestBodies:  {Through: now.AddDate(0, 0, -10), LastFullScan: now.AddDate(0, 0, -10)},
		biz.CleanupResourceResponseBodies: {Through: now.AddDate(0, 0, -20), LastFullScan: now.AddDate(0, 0, -8)},
		biz.CleanupResourceChannelProbes:  {Through: now.AddDate(0, 0, -30), LastFullScan: now.AddDate(0, 0, -30)},
	}}
	task.planStages(input.days())
	require.Len(t, task.Stages, 4)
	require.Equal(t, now.AddDate(0, 0, -30), *task.Stages[0].FromTime)
	require.Equal(t, now.AddDate(0, 0, -20), *task.Stages[1].FromTime)
	require.Nil(t, task.Stages[2].FromTime)
	review := task.Stages[3]
	require.True(t, review.Recheck)
	require.Equal(t, biz.CleanupResourceRequestBodies, review.ResourceType)
	require.Equal(t, now.AddDate(0, 0, -30), review.CutoffTime)
	for _, stage := range task.Stages {
		task.completeStage(stage)
	}
	next := CleanupTask{Automatic: true, CreatedAt: now.AddDate(0, 0, 1), History: task.History}
	next.planStages(input.days())
	require.Len(t, next.Stages, 4)
	require.Equal(t, biz.CleanupResourceResponseBodies, next.Stages[3].ResourceType)
}
