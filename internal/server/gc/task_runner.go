package gc

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/looplj/axonhub/internal/ent"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/log"
)

const (
	cleanupLease = 30 * time.Second
	timeoutLimit = 6
	// 数据库繁忙时保留约半小时的自动恢复窗口，避免短时高峰导致人工介入。
	stalledLimit   = 60
	recoveryWindow = 8
)

func (w *Worker) registerLifecycle(lc fx.Lifecycle) {
	var cancel context.CancelFunc
	done := make(chan struct{})
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			var ctx context.Context
			ctx, cancel = context.WithCancel(cleanupSystemContext())
			go func() {
				defer close(done)
				defer func() {
					if r := recover(); r != nil {
						log.Error(ctx, "Cleanup runner panicked", log.Any("panic", r))
					}
				}()
				ticker := time.NewTicker(2 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
					case <-w.wake:
					}
					w.runAvailableCleanup(ctx)
				}
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			cancel()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
}

func (w *Worker) wakeCleanup() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) runAvailableCleanup(ctx context.Context) {
	if !w.runMu.TryLock() {
		return
	}
	defer w.runMu.Unlock()
	claimCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	task, raw, err := w.readTask(claimCtx, w.Ent)
	if err != nil || task == nil {
		cancel()
		if err != nil {
			log.Warn(ctx, "Read cleanup checkpoint failed", log.Cause(err))
		}
		return
	}
	now := time.Now().UTC()
	if !task.active() || task.Status == TaskPaused || task.NextRunAt.After(now) || (task.Owner != "" && task.LeaseUntil.After(now)) {
		cancel()
		return
	}
	if task.PauseRequested {
		task.Status, task.Owner = TaskPaused, ""
		_, err = w.writeTask(claimCtx, w.Ent, raw, task)
		cancel()
		return
	}
	task.Owner, task.Status, task.WaitReason = uuid.NewString(), TaskRunning, ""
	task.NextRunAt = time.Time{}
	task.LeaseUntil, task.UpdatedAt = now.Add(cleanupLease), now
	ok, err := w.writeTask(claimCtx, w.Ent, raw, task)
	cancel()
	if err != nil || !ok {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Error(ctx, "Cleanup task panicked", log.Any("panic", r))
			w.finishSlice(task, TaskFailed, "internal_error")
		}
	}()
	deadline := now.Add(time.Duration(task.Settings.MaxRunSeconds) * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			w.finishSlice(task, TaskWaiting, "service_stopping")
			return
		}
		if w.databaseBusy(task.Settings.BusyConnectionsPercent) {
			w.finishSlice(task, TaskWaiting, "database_busy")
			return
		}
		batchCtx, batchCancel := context.WithTimeout(ctx, time.Duration(task.Settings.BatchTimeoutSeconds)*time.Second)
		next, err := w.runTaskBatch(batchCtx, task.ID, task.Owner)
		batchErr := batchCtx.Err()
		batchCancel()
		if err != nil {
			log.Warn(ctx, "Cleanup batch rolled back", log.String("task_id", task.ID), log.Cause(err))
			status, reason := batchFailure(err, batchErr, ctx.Err())
			w.finishSlice(task, status, reason)
			return
		}
		if next == nil || next.Status != TaskRunning {
			return
		}
		// 仅跳过空表或空阶段的等待。只归档执行统计的批次也要按配置让出资源。
		before, after := task.Stages[task.CurrentStage], next.Stages[task.CurrentStage]
		empty := before.ScannedCount == after.ScannedCount && (after.Completed || before.Table != after.Table)
		task = next
		if empty {
			continue
		}
		timer := time.NewTimer(time.Duration(task.Settings.BatchIntervalMs) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			w.finishSlice(task, TaskWaiting, "service_stopping")
			return
		case <-timer.C:
		}
	}
	w.finishSlice(task, TaskWaiting, "time_budget")
}

func batchFailure(err, batchErr, serviceErr error) (CleanupTaskStatus, string) {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		if pg.Code == "55P03" {
			return TaskWaiting, "database_busy"
		}
		if pg.Code != "57014" {
			return TaskFailed, "batch_failed"
		}
	}
	switch {
	case serviceErr != nil:
		return TaskWaiting, "service_stopping"
	case errors.Is(batchErr, context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded),
		pg != nil && strings.Contains(pg.Message, "statement timeout"):
		return TaskWaiting, "batch_timeout"
	default:
		return TaskFailed, "batch_failed"
	}
}

func (t *CleanupTask) batchSucceeded(now time.Time) {
	t.LastSuccessAt, t.UpdatedAt = &now, now
	t.ConsecutiveTimeouts, t.StalledAttempts = 0, 0
	if t.ReducedBatchSize > 0 {
		t.RecoveryBatches++
		if t.RecoveryBatches >= recoveryWindow {
			t.RecoveryBatches = 0
			t.ReducedBatchSize *= 2
			if t.ReducedBatchSize >= t.Settings.BatchSize {
				t.ReducedBatchSize = 0
			}
		}
	}
}

func (w *Worker) runTaskBatch(ctx context.Context, id, owner string) (*CleanupTask, error) {
	tx, err := w.Ent.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	client := tx.Client()
	ctx = ent.NewContext(ctx, client)
	// PostgreSQL lock waits must give way quickly; other drivers are bounded by
	// the per-batch context. No table rewrite/VACUUM runs on this online path.
	if w.Ent.Driver().Dialect() == dialect.Postgres {
		if err := client.Driver().Exec(ctx, "SET LOCAL lock_timeout = '250ms'", []any{}, nil); err != nil {
			return nil, err
		}
	}
	// 支持行锁时读取即锁定任务，避免每批将同一份进度写入两次。
	lock := w.Ent.Driver().Dialect() == dialect.Postgres || w.Ent.Driver().Dialect() == dialect.MySQL
	task, raw, err := readCleanupTask(ctx, client, lock)
	if err != nil {
		return nil, err
	}
	if task == nil || task.ID != id || task.Owner != owner || task.Status != TaskRunning {
		return nil, nil
	}
	task.UpdatedAt, task.LeaseUntil = time.Now().UTC(), time.Now().UTC().Add(cleanupLease)
	if task.PauseRequested {
		task.Status, task.Owner = TaskPaused, ""
	}
	if !lock && task.Status == TaskRunning {
		// SQLite 在修改资源前通过条件写入取得写锁。
		ok, err := w.writeTask(ctx, client, raw, task)
		if err != nil || !ok {
			return nil, err
		}
		raw = encodedTask(task)
	}
	if task.Status == TaskRunning {
		dataCleanup := w.DataStorageService.NewDataCleanup(ctx)
		defer dataCleanup.Close()
		batchWorker := &Worker{Ent: client, SystemService: w.SystemService, DataStorageService: w.DataStorageService, Config: w.Config, dataCleanup: dataCleanup}
		if err := batchWorker.processTaskStage(ctx, task); err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		task.batchSucceeded(now)
		if task.CurrentStage >= len(task.Stages) {
			task.Status, task.Owner, task.FinishedAt = TaskCompleted, "", &now
		}
	}
	ok, err := w.writeTask(ctx, client, raw, task)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("cleanup checkpoint ownership changed")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return task, nil
}

func (w *Worker) finishSlice(owned *CleanupTask, status CleanupTaskStatus, reason string) {
	ctx, cancel := context.WithTimeout(cleanupSystemContext(), 3*time.Second)
	defer cancel()
	for attempt := 0; attempt < 3; attempt++ {
		task, raw, err := w.readTask(ctx, w.Ent)
		if err != nil {
			log.Warn(ctx, "Read cleanup checkpoint before releasing lease failed", log.String("task_id", owned.ID), log.Cause(err))
			return
		}
		if task == nil || task.ID != owned.ID || task.Owner != owned.Owner {
			return
		}
		task.Owner, task.Status, task.UpdatedAt, task.WaitReason = "", status, time.Now().UTC(), reason
		if status == TaskFailed {
			task.Error = reason
		} else if reason == "batch_timeout" || reason == "database_busy" {
			task.recordStall(reason)
		}
		if task.PauseRequested && task.Status == TaskWaiting {
			task.Status, task.WaitReason = TaskPaused, ""
		}
		task.NextRunAt = time.Time{}
		if task.Status == TaskWaiting {
			task.NextRunAt = task.UpdatedAt.Add(30 * time.Second)
		}
		ok, err := w.writeTask(ctx, w.Ent, raw, task)
		if err != nil {
			log.Warn(ctx, "Save cleanup status failed", log.String("task_id", task.ID), log.Cause(err))
			return
		}
		if ok {
			return
		}
	}
	log.Warn(ctx, "Cleanup status changed during lease release", log.String("task_id", owned.ID))
}

func (t *CleanupTask) recordStall(reason string) {
	t.StalledAttempts++
	if reason == "batch_timeout" {
		t.ConsecutiveTimeouts++
		t.ReducedBatchSize = max(1, t.EffectiveBatchSize()/2)
		t.RecoveryBatches = 0
		if t.CurrentStage < len(t.Stages) {
			t.Stages[t.CurrentStage].ReadSize = 0
		}
	}
	switch {
	case t.ConsecutiveTimeouts >= timeoutLimit:
		t.Status, t.WaitReason = TaskPaused, "timeout_limit"
	case t.StalledAttempts >= stalledLimit:
		t.Status, t.WaitReason = TaskPaused, "no_progress"
	}
}

func (w *Worker) databaseBusy(threshold int) bool {
	var stats stdsql.DBStats
	if driver, ok := w.Ent.Driver().(*entsql.Driver); ok {
		stats = driver.DB().Stats()
	}
	if driver, ok := w.Ent.Driver().(interface{ PrimaryStats() stdsql.DBStats }); ok {
		stats = driver.PrimaryStats()
	}
	return stats.MaxOpenConnections > 0 && stats.InUse*100 >= stats.MaxOpenConnections*threshold
}
