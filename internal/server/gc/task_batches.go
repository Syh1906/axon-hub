package gc

import (
	"context"
	"fmt"
	"slices"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/cacheeffectivenesswindow"
	"github.com/looplj/axonhub/internal/ent/channelprobe"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/thread"
	"github.com/looplj/axonhub/internal/ent/trace"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/server/biz"
)

func (w *Worker) processTaskStage(ctx context.Context, task *CleanupTask) error {
	if task.CurrentStage >= len(task.Stages) {
		return nil
	}
	stage := task.Stages[task.CurrentStage]
	size := task.EffectiveBatchSize()
	var scanned, processed int
	var done bool
	var err error
	switch stage.ResourceType {
	case biz.CleanupResourceRequestBodies, biz.CleanupResourceResponseBodies, biz.CleanupResourceResponseChunks:
		scanned, processed, done, err = w.processBodyBatch(ctx, stage, size)
	case biz.CleanupResourceRequests:
		scanned, processed, done, err = w.processRequestBatch(ctx, stage, size)
	case biz.CleanupResourceUsageLogs:
		scanned, processed, done, err = w.processUsageBatch(ctx, stage, size)
	case biz.CleanupResourceCacheWindows:
		scanned, processed, done, err = w.processWindowBatch(ctx, stage, size)
	case biz.CleanupResourceUsageArchive:
		scanned, processed, done, err = w.processArchiveBatch(ctx, stage, size)
	case biz.CleanupResourceChannelProbes:
		scanned, processed, done, err = w.processProbeBatch(ctx, stage, size)
	default:
		return fmt.Errorf("unsupported cleanup resource %q", stage.ResourceType)
	}
	if err != nil {
		return err
	}
	stage.ScannedCount += scanned
	stage.ProcessedCount += processed
	if done {
		task.completeStage(stage)
	}
	return nil
}

func (w *Worker) processWindowBatch(ctx context.Context, stage *CleanupStage, size int) (int, int, bool, error) {
	rows, err := w.Ent.CacheEffectivenessWindow.Query().Where(cacheeffectivenesswindow.WindowEndLT(stage.CutoffTime)).
		Modify(func(s *sql.Selector) { afterCheckpoint(s, stage, cacheeffectivenesswindow.FieldWindowEnd) }).
		Order(ent.Asc(cacheeffectivenesswindow.FieldWindowEnd), ent.Asc(cacheeffectivenesswindow.FieldID)).
		Select(cacheeffectivenesswindow.FieldID, cacheeffectivenesswindow.FieldWindowEnd).Limit(size).All(ctx)
	if err != nil || len(rows) == 0 {
		return 0, 0, len(rows) == 0, err
	}
	last := rows[len(rows)-1]
	stage.CursorID, stage.CursorTime = last.ID, last.WindowEnd
	ids := make([]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	n, err := w.Ent.CacheEffectivenessWindow.Delete().Where(cacheeffectivenesswindow.IDIn(ids...)).Exec(ctx)
	return len(rows), n, false, err
}

func (w *Worker) processArchiveBatch(ctx context.Context, stage *CleanupStage, size int) (int, int, bool, error) {
	rows, err := w.Ent.UsageArchive.Query().Where(usagearchive.OccurredAtLT(stage.CutoffTime)).
		Modify(func(s *sql.Selector) { afterCheckpoint(s, stage, usagearchive.FieldOccurredAt) }).
		Order(ent.Asc(usagearchive.FieldOccurredAt), ent.Asc(usagearchive.FieldID)).
		Select(usagearchive.FieldID, usagearchive.FieldOccurredAt).Limit(size).All(ctx)
	if err != nil || len(rows) == 0 {
		return 0, 0, len(rows) == 0, err
	}
	last := rows[len(rows)-1]
	stage.CursorID, stage.CursorTime = last.ID, last.OccurredAt
	ids := make([]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	n, err := w.Ent.UsageArchive.Delete().Where(usagearchive.IDIn(ids...), protectReferencedArchive).Exec(ctx)
	return len(rows), n, false, err
}

func (w *Worker) processProbeBatch(ctx context.Context, stage *CleanupStage, size int) (int, int, bool, error) {
	q := w.Ent.ChannelProbe.Query().Where(channelprobe.TimestampLT(stage.CutoffTime.Unix()), channelprobe.IDGT(stage.CursorID))
	rows, err := q.Order(ent.Asc(channelprobe.FieldID)).Select(channelprobe.FieldID, channelprobe.FieldTimestamp).Limit(size).All(ctx)
	if err != nil || len(rows) == 0 {
		return 0, 0, len(rows) == 0, err
	}
	last := rows[len(rows)-1]
	stage.CursorID, stage.CursorTime = last.ID, time.Unix(last.Timestamp, 0).UTC()
	ids := make([]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	n, err := w.Ent.ChannelProbe.Delete().Where(channelprobe.IDIn(ids...)).Exec(ctx)
	return len(rows), n, false, err
}

func (w *Worker) requestPage(ctx context.Context, stage *CleanupStage, size int) ([]*ent.Request, error) {
	return w.Ent.Request.Query().Select(request.FieldID, request.FieldCreatedAt).
		Where(request.CreatedAtLT(stage.CutoffTime)).
		Modify(func(s *sql.Selector) { afterCheckpoint(s, stage, request.FieldCreatedAt) }).
		Order(ent.Asc(request.FieldCreatedAt), ent.Asc(request.FieldID)).Limit(size).All(ctx)
}

// The first query reads only a bounded page of IDs. Payload predicates are then
// evaluated for those IDs, never across the entire multi-GB JSON/TOAST table.
func (w *Worker) processBodyBatch(ctx context.Context, stage *CleanupStage, size int) (int, int, bool, error) {
	kind := bodyPayloadKind(stage.ResourceType)
	primaryID, err := w.primaryStorageID(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	cache := make(map[int]*ent.DataStorage)
	readSize := max(stage.ReadSize, size)
	if stage.Table == "" {
		stage.Table = request.Table
	}
	if stage.Table == request.Table {
		rows, err := w.requestPage(ctx, stage, readSize)
		if err != nil {
			return 0, 0, false, err
		}
		if len(rows) == 0 {
			stage.Table, stage.CursorID, stage.CursorTime, stage.ReadSize = requestexecution.Table, 0, time.Time{}, 0
			return 0, 0, false, nil
		}
		ids := make([]int, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		q := w.Ent.Request.Query().Select(request.FieldID, request.FieldProjectID, request.FieldDataStorageID).
			Where(request.IDIn(ids...)).Where(safeRequests()...).Modify(func(s *sql.Selector) {
			applyBodyPayloadPredicate(s, kind, primaryID, request.FieldRequestBody, request.FieldRequestHeaders, request.FieldResponseBody, request.FieldResponseHeaders, request.FieldResponseChunks, request.FieldDataStorageID)
		})
		if len(ids) > size {
			q.Order(ent.Asc(request.FieldCreatedAt), ent.Asc(request.FieldID))
		}
		matches, err := q.All(ctx)
		if err != nil {
			return 0, 0, false, err
		}
		if len(matches) > size {
			matches = matches[:size]
			rows = rows[:slices.Index(ids, matches[size-1].ID)+1]
		}
		ids = ids[:0]
		for _, row := range matches {
			if err := w.deleteRequestExternalPayload(ctx, row, kind, cache); err != nil {
				return 0, 0, false, err
			}
			ids = append(ids, row.ID)
		}
		if len(ids) > 0 {
			if err := w.clearRequestPayloadColumns(ctx, kind, ids); err != nil {
				return 0, 0, false, err
			}
		}
		last := rows[len(rows)-1]
		stage.advanceBodyPage(last.ID, last.CreatedAt, len(rows), len(ids), readSize)
		return len(rows), len(ids), false, nil
	}
	rows, err := w.Ent.RequestExecution.Query().Select(requestexecution.FieldID, requestexecution.FieldCreatedAt).
		Where(requestexecution.CreatedAtLT(stage.CutoffTime)).
		Modify(func(s *sql.Selector) { afterCheckpoint(s, stage, requestexecution.FieldCreatedAt) }).
		Order(ent.Asc(requestexecution.FieldCreatedAt), ent.Asc(requestexecution.FieldID)).Limit(readSize).All(ctx)
	if err != nil || len(rows) == 0 {
		return 0, 0, len(rows) == 0, err
	}
	ids := make([]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	q := w.Ent.RequestExecution.Query().Select(requestexecution.FieldID, requestexecution.FieldProjectID, requestexecution.FieldRequestID, requestexecution.FieldDataStorageID).
		Where(requestexecution.IDIn(ids...)).Where(safeExecutions()...).Modify(func(s *sql.Selector) {
		applyBodyPayloadPredicate(s, kind, primaryID, requestexecution.FieldRequestBody, requestexecution.FieldRequestHeaders, requestexecution.FieldResponseBody, requestexecution.FieldResponseHeaders, requestexecution.FieldResponseChunks, requestexecution.FieldDataStorageID)
	})
	if len(ids) > size {
		q.Order(ent.Asc(requestexecution.FieldCreatedAt), ent.Asc(requestexecution.FieldID))
	}
	matches, err := q.All(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	if len(matches) > size {
		matches = matches[:size]
		rows = rows[:slices.Index(ids, matches[size-1].ID)+1]
	}
	ids = ids[:0]
	for _, row := range matches {
		if err := w.deleteExecutionExternalPayload(ctx, row, kind, cache); err != nil {
			return 0, 0, false, err
		}
		ids = append(ids, row.ID)
	}
	if len(ids) > 0 {
		if err := w.clearExecutionPayloadColumns(ctx, kind, ids); err != nil {
			return 0, 0, false, err
		}
	}
	last := rows[len(rows)-1]
	stage.advanceBodyPage(last.ID, last.CreatedAt, len(rows), len(ids), readSize)
	return len(rows), len(ids), false, nil
}

// 只有整页无需写入时才扩大下一页的读取范围，最多读取 500 条。
// 重新遇到正文时仍按写入上限截断，并从最后一条已处理记录继续。
func (s *CleanupStage) advanceBodyPage(id int, at time.Time, scanned, processed, readSize int) {
	s.CursorID, s.CursorTime, s.ReadSize = id, at, 0
	if processed == 0 && scanned == readSize {
		s.ReadSize = min(readSize*2, 500)
	}
}

func (w *Worker) processUsageBatch(ctx context.Context, stage *CleanupStage, size int) (int, int, bool, error) {
	page, err := w.Ent.UsageLog.Query().Where(usagelog.CreatedAtLT(stage.CutoffTime)).
		Modify(func(s *sql.Selector) { afterCheckpoint(s, stage, usagelog.FieldCreatedAt) }).
		Order(ent.Asc(usagelog.FieldCreatedAt), ent.Asc(usagelog.FieldID)).Limit(size).
		Select(usagelog.FieldID, usagelog.FieldCreatedAt).All(ctx)
	if err != nil || len(page) == 0 {
		return 0, 0, len(page) == 0, err
	}
	last := page[len(page)-1]
	candidates := make([]int, len(page))
	for i, row := range page {
		candidates[i] = row.ID
	}
	rows, err := w.Ent.UsageLog.Query().Where(usagelog.IDIn(candidates...)).Where(safeUsageLogs()...).Select(biz.ArchivedUsageFields...).All(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	if len(rows) == 0 {
		stage.CursorID, stage.CursorTime = last.ID, last.CreatedAt
		return len(page), 0, false, nil
	}
	ids, requestIDs := make([]int, len(rows)), make([]int, len(rows))
	for i, row := range rows {
		ids[i], requestIDs[i] = row.ID, row.RequestID
	}
	ready, err := biz.ArchiveRequestStatisticsBatch(ctx, w.Ent, requestIDs, size)
	if err != nil || !ready {
		return 0, 0, false, err
	}
	if err := biz.ArchiveUsageStatistics(ctx, w.Ent, rows); err != nil {
		return 0, 0, false, err
	}
	n, err := w.Ent.UsageLog.Delete().Where(usagelog.IDIn(ids...)).Exec(ctx)
	stage.CursorID, stage.CursorTime = last.ID, last.CreatedAt
	return len(page), n, false, err
}

func (w *Worker) processRequestBatch(ctx context.Context, stage *CleanupStage, size int) (int, int, bool, error) {
	switch stage.Table {
	case trace.Table:
		q := w.Ent.Trace.Query().Where(trace.CreatedAtLT(stage.CutoffTime), trace.IDGT(stage.CursorID))
		if stage.FromTime != nil {
			q.Where(trace.CreatedAtGTE(*stage.FromTime))
		}
		rows, err := q.Order(ent.Asc(trace.FieldID)).Limit(size).Select(trace.FieldID, trace.FieldCreatedAt).All(ctx)
		if err != nil {
			return 0, 0, false, err
		}
		if len(rows) == 0 {
			stage.Table, stage.CursorID, stage.CursorTime = thread.Table, 0, time.Time{}
			return 0, 0, false, nil
		}
		ids := make([]int, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		last := rows[len(rows)-1]
		stage.CursorID, stage.CursorTime = last.ID, last.CreatedAt
		n, err := w.Ent.Trace.Delete().Where(trace.IDIn(ids...), trace.StatusNEQ(trace.StatusRetained),
			trace.Not(trace.HasRequests()), trace.Not(trace.HasThreadWith(thread.StatusEQ(thread.StatusRetained)))).Exec(ctx)
		return len(ids), n, false, err
	case thread.Table:
		q := w.Ent.Thread.Query().Where(thread.CreatedAtLT(stage.CutoffTime), thread.IDGT(stage.CursorID))
		if stage.FromTime != nil {
			q.Where(thread.CreatedAtGTE(*stage.FromTime))
		}
		rows, err := q.Order(ent.Asc(thread.FieldID)).Limit(size).Select(thread.FieldID, thread.FieldCreatedAt).All(ctx)
		if err != nil || len(rows) == 0 {
			return 0, 0, len(rows) == 0, err
		}
		ids := make([]int, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		last := rows[len(rows)-1]
		stage.CursorID, stage.CursorTime = last.ID, last.CreatedAt
		n, err := w.Ent.Thread.Delete().Where(thread.IDIn(ids...), thread.StatusNEQ(thread.StatusRetained), thread.Not(thread.HasTraces())).Exec(ctx)
		return len(ids), n, false, err
	}

	page, err := w.requestPage(ctx, stage, size)
	if err != nil {
		return 0, 0, false, err
	}
	if len(page) == 0 {
		stage.Table, stage.CursorID, stage.CursorTime = trace.Table, 0, time.Time{}
		return 0, 0, false, nil
	}
	ids := make([]int, len(page))
	for i, row := range page {
		ids[i] = row.ID
	}
	rows, err := w.Ent.Request.Query().Where(request.IDIn(ids...)).Where(safeRequests()...).
		Select(request.FieldID, request.FieldProjectID, request.FieldDataStorageID).All(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	ids = ids[:0]
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	last := page[len(page)-1]
	if len(rows) == 0 {
		stage.CursorID, stage.CursorTime = last.ID, last.CreatedAt
		return len(page), 0, false, nil
	}
	ready, err := biz.ArchiveRequestStatisticsBatch(ctx, w.Ent, ids, size)
	if err != nil || !ready {
		return 0, 0, false, err
	}
	// 一个请求可能有多次尝试。执行记录单独限量，删完前保持请求游标不变，下一批重新检查保护条件。
	executions, err := w.Ent.RequestExecution.Query().Where(requestexecution.RequestIDIn(ids...)).
		Modify(func(s *sql.Selector) {
			r := sql.Table(request.Table).As("gc_parent")
			s.Where(sql.Exists(sql.Dialect(s.Dialect()).Select(r.C("id")).From(r).Where(sql.And(
				sql.ColumnsEQ(r.C("id"), s.C("request_id")), sql.ColumnsEQ(r.C("project_id"), s.C("project_id"))))))
		}).
		Select(requestexecution.FieldID, requestexecution.FieldRequestID, requestexecution.FieldProjectID, requestexecution.FieldDataStorageID).Limit(size).All(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	cache := make(map[int]*ent.DataStorage)
	if len(executions) > 0 {
		executionIDs := make([]int, len(executions))
		for i, execution := range executions {
			if err := w.deleteExecutionObjects(ctx, execution, cache); err != nil {
				return 0, 0, false, err
			}
			executionIDs[i] = execution.ID
		}
		n, err := w.Ent.RequestExecution.Delete().Where(requestexecution.IDIn(executionIDs...)).Exec(ctx)
		return len(executions), n, false, err
	}
	for _, row := range rows {
		if err := w.deleteRequestObjects(ctx, row, cache); err != nil {
			return 0, 0, false, err
		}
	}
	n, err := w.Ent.Request.Delete().Where(request.IDIn(ids...)).Exec(ctx)
	stage.CursorID, stage.CursorTime = last.ID, last.CreatedAt
	return len(page), n, false, err
}

func (w *Worker) deleteExecutionObjects(ctx context.Context, row *ent.RequestExecution, cache map[int]*ent.DataStorage) error {
	for _, kind := range []bodyPayloadKind{bodyPayloadRequest, bodyPayloadResponse, bodyPayloadChunks} {
		if err := w.deleteExecutionExternalPayload(ctx, row, kind, cache); err != nil {
			return err
		}
	}
	return w.deleteEmptyDirectories(ctx, row.DataStorageID, cache, biz.GenerateExecutionRequestDirKey(row.ProjectID, row.RequestID, row.ID))
}

func (w *Worker) deleteRequestObjects(ctx context.Context, row *ent.Request, cache map[int]*ent.DataStorage) error {
	for _, kind := range []bodyPayloadKind{bodyPayloadRequest, bodyPayloadResponse, bodyPayloadChunks} {
		if err := w.deleteRequestExternalPayload(ctx, row, kind, cache); err != nil {
			return err
		}
	}
	return w.deleteEmptyDirectories(ctx, row.DataStorageID, cache, biz.GenerateRequestExecutionsDirKey(row.ProjectID, row.ID), biz.GenerateRequestDirKey(row.ProjectID, row.ID))
}

func (w *Worker) deleteEmptyDirectories(ctx context.Context, storageID int, cache map[int]*ent.DataStorage, keys ...string) error {
	if storageID == 0 {
		return nil
	}
	storage, err := w.getDataStorageCached(ctx, storageID, cache)
	if err != nil {
		return err
	}
	if storage.Primary || !hasRealDirectories(storage.Type) {
		return nil
	}
	for _, key := range keys {
		if err := w.deletePayloadData(ctx, storage, key); err != nil {
			return err
		}
	}
	return nil
}
